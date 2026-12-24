package plugin

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestAssetRootBoundaries(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "ui", "nested")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "页面.html"), []byte("ok"), 0644); err != nil {
		t.Fatal(err)
	}
	m := &Manager{instances: map[string]*instance{"demo": {enabled: true, info: Info{Manifest: Manifest{UI: &UISpec{Assets: "ui/"}}, Dir: root}}}}
	h := m.AssetHandler(nil)
	check := func(p string, status int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/plugin-assets/demo/"+p, nil))
		if w.Code != status {
			t.Fatalf("%s: got %d want %d", p, w.Code, status)
		}
	}
	check("nested/页面.html", 200)
	for _, p := range []string{"nested", "nested/%2e%2e/nested/页面.html", "%2E%2E/nested/页面.html", "nested%5C页面.html", "nested/页面.html:stream", "nested/%00"} {
		check(p, 404)
	}
	if err := os.Symlink(root, filepath.Join(root, "ui", "link")); err == nil {
		check("link/ui/nested/页面.html", 404)
	} else {
		t.Logf("symlink unavailable on this host: %T", err)
	}
}
