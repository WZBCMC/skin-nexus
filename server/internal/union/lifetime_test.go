package union

import (
	"context"
	"crypto/rsa"
	"skin-nexus/server/internal/outbound"
	"testing"
	"time"
)

type pendingPeer struct{ started chan struct{} }

func (p pendingPeer) Fetch(ctx context.Context, _ string) (outbound.FetchResult, error) {
	close(p.started)
	<-ctx.Done()
	return outbound.FetchResult{}, ctx.Err()
}

func TestStopMemberSweepAndJanitor(t *testing.T) {
	p := pendingPeer{make(chan struct{})}
	m := NewMemberNames(p, nil, MemberNamesOptions{SweepTimeout: time.Minute})
	m.Fill([]ServerEntry{{BSRoot: "https://peer.example"}})
	select {
	case <-p.started:
	case <-time.After(time.Second):
		t.Fatal("sweep did not start")
	}
	stopped := make(chan struct{})
	go func() { m.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("blocked on peer")
	}
	m.Fill([]ServerEntry{{BSRoot: "https://other.example"}})
	if !m.idle() {
		t.Fatal("new sweep after shutdown")
	}
	key := genRSA(t, 2048)
	v := newTestVerifier(t, &key.PublicKey, nil)
	ctx, cancel := context.WithCancel(t.Context())
	v.StartJanitor(ctx.Done(), time.Hour)
	cancel()
	v.WaitJanitor()
}

func TestRotationPersistenceCanReadStatus(t *testing.T) {
	hub := newKeyHub(t, []*rsa.PrivateKey{genRSA(t, 2048)})
	s := newTestSigner(t, hub.URL, nil)
	s.OnKeyPersist = func(string, string) error { _ = s.RotationSuspended(); return nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := s.StartRotation(ctx, 12*time.Minute); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.ForceRotation(ctx); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("status read blocked by persistence")
	}
	cancel()
	s.WaitRotation()
	if s.loopRunning {
		t.Fatal("loop still running")
	}
}
