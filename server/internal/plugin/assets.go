package plugin

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxAssetBytes = 8 << 20

// maxInjectBytes bounds rewriting an HTML document. Plugin pages are small; the
// ceiling exists so a giant file cannot be buffered because someone asked for a
// theme, and beyond it the file is served untouched (the bridge still themes it
// late, which is what happened before this existed).
const maxInjectBytes = 1 << 20

// ThemeHead returns the markup the host wants inside a plugin document's
// <head> — normally the active theme's <link>. nil, or an empty result, means
// "no theme": the plugin's own defaults are then the site's appearance and the
// file must not be touched.
type ThemeHead func(ctx context.Context) string

// pluginThemeMap maps the site's theme tokens onto the plugin contract's
// variables. It lands after the plugin's own `:root` block, which is the whole
// point: at equal specificity the later declaration wins, so the first paint is
// themed instead of waiting for the `ready` → `init` round trip. The fallbacks
// are the contract's defaults and are pinned against the host's own copy by
// TestPluginThemeMapMatchesTheHostBridge.
const pluginThemeMap = `<style id="skin-plugin-theme">:root{` +
	`--plugin-bg:var(--bg,#101825);` +
	`--plugin-panel:var(--panel,#16202e);` +
	`--plugin-border:var(--border,rgba(169,138,95,.24));` +
	`--plugin-text:var(--text,#e9edf1);` +
	`--plugin-muted:var(--muted,#a8b4c3);` +
	`--plugin-accent:var(--accent,#b0453a);` +
	`--plugin-link:var(--jade,#67b7a0);` +
	`--plugin-danger:var(--danger,#d9564c);` +
	`--plugin-ok:var(--ok,#6fbf7d);` +
	`}</style>` + "\n"

// injectHead puts frag at the end of the document's head. Last `</head>` is the
// anchor on purpose: a plugin may carry its own <style> blocks, and after them
// is the only place the theme reliably wins.
func injectHead(doc, frag string) (string, bool) {
	lower := strings.ToLower(doc)
	if i := strings.LastIndex(lower, "</head>"); i > 0 {
		return doc[:i] + frag + doc[i:], true
	}
	if i := strings.Index(lower, "<head"); i >= 0 {
		if j := strings.Index(doc[i:], ">"); j > 0 {
			at := i + j + 1
			return doc[:at] + "\n" + frag + doc[at:], true
		}
	}
	return doc, false
}

// AssetHandler serves /plugin-assets/<name>/<path> for enabled plugins with a
// declared ui.assets root. It rejects traversal, symlinks, directories, and
// oversized files; only regular files inside the declared root are reachable.
// HTML documents additionally receive the active theme in <head> (see ThemeHead).
func (m *Manager) AssetHandler(theme ThemeHead) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/plugin-assets/")
		name, rel, _ := strings.Cut(rest, "/")
		if name == "" || rel == "" {
			http.NotFound(w, r)
			return
		}
		m.mu.RLock()
		inst, ok := m.instances[name]
		enabled := ok && inst.enabled && inst.info.UI != nil && inst.info.UI.Assets != ""
		var root, assets string
		if enabled {
			root = inst.info.Dir
			assets = inst.info.UI.Assets
		}
		m.mu.RUnlock()
		if !enabled {
			http.NotFound(w, r)
			return
		}
		// Validate the decoded URL before any path normalization can erase "..".
		// Keep the filesystem anchored to handles. EvalSymlinks walks unrelated
		// ancestors (including Windows reparse points) and leaves a check/open race.
		assets = strings.TrimSuffix(assets, "/")
		if !fs.ValidPath(rel) || !fs.ValidPath(assets) || assets == "." ||
			strings.ContainsAny(rel, "\\:") || strings.ContainsAny(assets, "\\:") ||
			strings.ContainsFunc(rel, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			http.NotFound(w, r)
			return
		}
		dir, err := os.OpenRoot(root)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer dir.Close()
		base, err := dir.OpenRoot(filepath.FromSlash(assets))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer base.Close()
		nameOnDisk := filepath.FromSlash(rel)
		lst, err := base.Lstat(nameOnDisk)
		if err != nil || !lst.Mode().IsRegular() || lst.Size() > maxAssetBytes {
			http.NotFound(w, r)
			return
		}
		f, err := base.Open(nameOnDisk)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || !os.SameFile(lst, st) || !st.Mode().IsRegular() || st.Size() > maxAssetBytes {
			http.NotFound(w, r)
			return
		}
		ctype := mime.TypeByExtension(filepath.Ext(nameOnDisk))
		if ctype == "" {
			ctype = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// Plugin UI pages are HTML on the site origin. Inside the panel they sit in
		// a sandboxed iframe; reached directly they would run with the viewer's
		// cookies, so the same flags travel with the response.
		isHTML := strings.HasPrefix(ctype, "text/html")
		if isHTML {
			w.Header().Set("Sandbox", "allow-scripts allow-forms")
		}
		// Plugin assets are mutable (a plugin upgrade replaces the directory)
		// and are not content-hashed; always revalidate instead of a 1h stale
		// window. Iframe URLs also carry ?v=<plugin version>. Revalidating is
		// also what makes a theme switch take effect on the next load.
		w.Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
		if frag, ok := themeFragment(theme, r, st.Size(), isHTML); ok {
			data, err := io.ReadAll(io.LimitReader(f, maxInjectBytes+1))
			if err == nil && len(data) <= maxInjectBytes {
				if out, done := injectHead(string(data), frag); done {
					// The active theme can change without touching the HTML file.
					w.Header().Set("ETag", fmt.Sprintf(`W/"%x"`, sha256.Sum256([]byte(out))))
					http.ServeContent(w, r, "", time.Time{}, strings.NewReader(out))
					return
				}
			}
			// Unreadable or head-less: fall through and serve what is on disk.
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				http.Error(w, "asset unreadable", http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("ETag", fmt.Sprintf(`W/"%x-%x"`, st.ModTime().UnixNano(), st.Size()))
		http.ServeContent(w, r, filepath.Base(nameOnDisk), st.ModTime(), io.NewSectionReader(f, 0, st.Size()))
	})
}

// themeFragment decides whether this response gets the head injection. Keeping
// the four conditions in one place is what makes "no rewrite" auditable: not a
// document, no injector wired, no theme active, or too big to buffer.
func themeFragment(theme ThemeHead, r *http.Request, size int64, isHTML bool) (string, bool) {
	if theme == nil || !isHTML || size > maxInjectBytes {
		return "", false
	}
	head := strings.TrimSpace(theme(r.Context()))
	if head == "" {
		return "", false
	}
	return head + pluginThemeMap, true
}
