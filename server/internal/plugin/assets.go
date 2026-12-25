package plugin

import (
	"bytes"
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
	"sync"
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
		data, st := m.readAsset(r.Context(), name, rel)
		if st == nil {
			http.NotFound(w, r)
			return
		}
		ctype := mime.TypeByExtension(filepath.Ext(rel))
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
			if out, done := injectHead(string(data), frag); done {
				w.Header().Set("ETag", fmt.Sprintf(`W/"%x"`, sha256.Sum256([]byte(out))))
				http.ServeContent(w, r, "", time.Time{}, strings.NewReader(out))
				return
			}
		}
		w.Header().Set("ETag", fmt.Sprintf(`W/"%x-%x"`, st.ModTime().UnixNano(), st.Size()))
		http.ServeContent(w, r, filepath.Base(rel), st.ModTime(), bytes.NewReader(data))
	})
}

// Admission and beginChange share the registry lock. A writer waits only
// for bounded disk reads of its own generation. All Windows handles close
// before it renames the directory, independent of client and theme latency.
func (m *Manager) readAsset(ctx context.Context, name, rel string) ([]byte, fs.FileInfo) {
	var root, assets string
	for {
		m.mu.Lock()
		if change := m.changing[name]; change != nil {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, nil
			case <-change:
				continue
			}
		}
		inst := m.instances[name]
		if inst == nil || !inst.enabled || inst.info.UI == nil || inst.info.UI.Assets == "" {
			m.mu.Unlock()
			return nil, nil
		}
		root, assets = inst.info.Dir, inst.info.UI.Assets
		if m.assetReaders == nil {
			m.assetReaders = make(map[string]*sync.WaitGroup)
		}
		readers := m.assetReaders[name]
		if readers == nil {
			readers = new(sync.WaitGroup)
			m.assetReaders[name] = readers
		}
		readers.Add(1)
		m.mu.Unlock()
		defer readers.Done()
		break
	}
	// Validate the decoded URL before any path normalization can erase "..".
	// Keep the filesystem anchored to handles. EvalSymlinks walks unrelated
	// ancestors (including Windows reparse points) and leaves a check/open race.
	assets = strings.TrimSuffix(assets, "/")
	if !fs.ValidPath(rel) || !fs.ValidPath(assets) || assets == "." ||
		strings.ContainsAny(rel, "\\:") || strings.ContainsAny(assets, "\\:") ||
		strings.ContainsFunc(rel, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return nil, nil
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil
	}
	defer dir.Close()
	base, err := dir.OpenRoot(filepath.FromSlash(assets))
	if err != nil {
		return nil, nil
	}
	defer base.Close()
	nameOnDisk := filepath.FromSlash(rel)
	lst, err := base.Lstat(nameOnDisk)
	if err != nil || !lst.Mode().IsRegular() || lst.Size() > maxAssetBytes {
		return nil, nil
	}
	f, err := base.Open(nameOnDisk)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(lst, st) || !st.Mode().IsRegular() || st.Size() > maxAssetBytes {
		return nil, nil
	}

	data := make([]byte, st.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, nil
	}
	return data, st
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
