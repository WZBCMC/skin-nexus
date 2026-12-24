package union

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestInboundLargeSignedRemap(t *testing.T) {
	batch := make(map[string]string, 16000)
	for i := range 16000 {
		batch[fmt.Sprintf("%032x", i)] = fmt.Sprintf("%032x", i+16000)
	}
	body, err := json.Marshal(map[string]any{"remapped_uuid": batch})
	if err != nil || len(body) <= 1<<20 {
		t.Fatal(len(body), err)
	}
	var applied map[string]string
	f := newInboundFixture(t, func(_ *Config, h *Hooks) { h.OnRemapUUID = func(m map[string]string) error { applied = m; return nil } }, nil)
	rec := f.call(t, http.MethodPost, "/api/union/member/remapuuid", string(body))
	if rec.Code != 200 || rec.Body.Len() != 0 || !maps.Equal(batch, applied) {
		t.Fatalf("batch %d bytes, %d applied, HTTP %d", len(body), len(applied), rec.Code)
	}
}

func TestFetchGenerationOrdersInboundAndRotation(t *testing.T) {
	old, newer := genRSA(t, 2048), genRSA(t, 2048)
	oldPEM, newPEM := privPEM(t, old), privPEM(t, newer)
	for _, first := range []string{"inbound", "poll"} {
		t.Run(first, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			finish := sync.OnceFunc(func() { close(release) })
			defer finish()
			var pulls atomic.Int32
			f := newInboundFixture(t, nil, func(w http.ResponseWriter, _ hubCall) {
				if pulls.Add(1) == 1 {
					close(entered)
					<-release
					jsonRespond(w, 200, map[string]string{"privateKey": oldPEM, "privateKeyVersion": "old"})
					return
				}
				jsonRespond(w, 200, map[string]string{"privateKey": newPEM, "privateKeyVersion": "new"})
			})
			var persisted, version string
			var writes int
			f.signer.OnKeyPersist = func(p, v string) error { persisted, version = p, v; writes++; return nil }
			req := signedRequest(t, f.hubKey, http.MethodPost, "/api/union/member/updateprivatekey", "", time.Now(), "refresh")
			push := func() error {
				rec := httptest.NewRecorder()
				f.api.Handler().ServeHTTP(rec, req)
				if rec.Code != 200 {
					return fmt.Errorf("HTTP %d", rec.Code)
				}
				return nil
			}
			poll := func() error { _, err := f.signer.ForceRotation(t.Context()); return err }
			slow, fast := push, poll
			if first == "poll" {
				slow, fast = fast, slow
			}
			done := make(chan error, 1)
			go func() { done <- slow() }()
			select {
			case <-entered:
			case err := <-done:
				t.Fatal("no fetch", err)
			case <-time.After(5 * time.Second):
				t.Fatal("no fetch")
			}
			if err := fast(); err != nil {
				t.Fatal(err)
			}
			finish()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			self := f.callUnsigned(t, http.MethodGet, "/api/union/member", "")
			var advertised selfDescription
			if err := json.Unmarshal(self.Body.Bytes(), &advertised); err != nil {
				t.Fatal(err)
			}
			if advertised.PrivateKeyVersion != "new" || f.signer.PrivateKeyVersion() != "new" || f.signer.PublicKeyPEM() != pubPEM(t, &newer.PublicKey) || persisted != newPEM || version != "new" || writes != 1 {
				t.Fatalf("stale publication: member=%s signer=%s durable=%s writes=%d", advertised.PrivateKeyVersion, f.signer.PrivateKeyVersion(), version, writes)
			}
		})
	}
}
