package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"skin-nexus/server/internal/adminapi"
	"skin-nexus/server/internal/migrate"
	"skin-nexus/server/internal/plugin"
	"skin-nexus/server/internal/siteurl"
	"skin-nexus/server/internal/store"
)

func TestInviteReviewPlugin(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open("sqlite", ":memory:", nil)
	check(err)
	defer db.Close()
	check(migrate.ApplySQLDirTracked(db.DB(), filepath.Join("..", "..", "migrations"), db.Engine()))
	defer siteurl.Set(siteurl.Get())
	siteurl.Set("https://skin.test")
	uid, err := db.CreateUser(ctx, "admin@example.test", "Reviewer", "hash", 3, "")
	check(err)
	check(db.SetUserPermission(ctx, uid, 1))
	check(db.CreateSession(ctx, "session", uid, time.Now().Add(time.Hour)))
	const name = "invite-applications"
	root := t.TempDir()
	dir := filepath.Join(root, name)
	check(os.Mkdir(dir, 0700))
	check(os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(`{"name":"invite-applications","version":"1.0.0","hookApi":2,"entrypoint":"index.js","permissions":["http:routes:admin","invite-applications:review"],"routes":[{"method":"GET","path":"/applications","tier":"admin"},{"method":"GET","path":"/applications/{ref}","tier":"admin"},{"method":"POST","path":"/applications/{ref}/decision","tier":"admin","csrf":true}]}`), 0600))
	check(os.WriteFile(filepath.Join(dir, "index.js"), []byte(`skin.route("GET", "/applications", "invite-applications");
skin.route("GET", "/applications/{ref}", "invite-applications");
skin.route("POST", "/applications/{ref}/decision", "invite-applications");
`), 0600))
	m := plugin.NewHost(plugin.RuntimeConfig{Dir: root, HostVersion: "0.8.0", SessionResolver: pluginSessionResolver{st: db}, SessionCookie: "skin_session", InviteReviews: adminapi.InviteReviews(db)})
	defer m.Close()
	check(m.Load(root))
	check(m.Enable(ctx, name))
	mux := http.NewServeMux()
	mux.Handle("/api/plugins/", m.Handler())
	mux.Handle("/api/admin/v1/", adminapi.New(db, nil).Handler())
	const base = "/api/plugins/invite-applications/applications"
	call := func(path, body string, session, csrf bool, want int) {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, "https://skin.test"+path, strings.NewReader(body))
		r.Header.Set("Origin", "https://skin.test")
		r.Header.Set("Content-Type", "application/json")
		if session {
			r.AddCookie(&http.Cookie{Name: "skin_session", Value: "session"})
		}
		r.AddCookie(&http.Cookie{Name: "skin_csrf", Value: "match"})
		if csrf {
			r.Header.Set("X-CSRF-Token", "match")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s status %d want %d", method, w.Code, want)
		}
	}
	call(base, "", false, false, 401)
	check(db.SetUserPermission(ctx, uid, 0))
	call(base, "", true, false, 403)
	check(db.SetUserPermission(ctx, uid, 1))
	call(base+"?status=pending&page=1", "", true, false, 200)
	exec := func(query string) { t.Helper(); _, err := db.DB().Exec(query); check(err) }
	for i, reason := range []string{"", "拒", strings.Repeat("界", 300)} {
		action, decision := "invite_application_reject", "rejected"
		if i == 0 {
			action, decision = "invite_application_approve", "approved"
		}
		key := string(rune('a' + i))
		ref, err := db.SubmitApplication(ctx, "web", key, "payload", store.ApplicationInput{DisplayName: "Guest", Email: "guest@example.test", Reason: "build", ReceiptHash: strings.Repeat(key, 64)})
		check(err)
		call(base+"/"+ref, "", true, false, 200)
		path := base + "/" + ref + "/decision"
		body := `{"decision":"` + decision + `","publicReason":"` + reason + `"}`
		call(path, body, true, false, 403)
		for _, bad := range []string{`{"decision":"rejected","publicReason":" "}`, `{"decision":"rejected","publicReason":"` + strings.Repeat("界", 301) + `"}`, `{"decision":"approved","reviewer":999}`, `{"decision":"other"}`} {
			call(path, bad, true, true, 400)
		}
		exec("CREATE TRIGGER fail_review BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'fail'); END")
		call(path, body, true, true, 503)
		exec("DROP TRIGGER fail_review")
		a, err := db.Application(ctx, ref)
		check(err)
		if a.Status != "pending" {
			t.Fatal("audit failure committed decision")
		}
		call(path, body, true, true, 200)
		call(path, body, true, true, 409)
		var actor int64
		check(db.DB().QueryRow("SELECT actor_uid FROM audit_log WHERE action=? AND detail LIKE ?", action, "%"+ref+"%").Scan(&actor))
		if actor != uid {
			t.Fatal("wrong reviewer")
		}
	}
	check(m.Disable(ctx, name))
	call(base, "", true, false, 404)
	call("/api/admin/v1/invite-applications", "", true, false, 200)
	exec("UPDATE invite_applications SET expires_at=1")
	check(db.SweepInviteApplications(ctx))
	var count int
	check(db.DB().QueryRow("SELECT COUNT(*) FROM invite_applications WHERE scrubbed_at>0 AND email=''").Scan(&count))
	if count != 3 {
		t.Fatal("expiry cleanup failed")
	}
}
