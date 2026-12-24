package plugin

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"skin-nexus/server/internal/dbx"
	"skin-nexus/server/internal/dialect"
	"skin-nexus/server/internal/jobs"
	"skin-nexus/server/internal/migrate"
)

type disconnectStore struct {
	*memPlatformStore
	disconnect    context.CancelFunc
	rejectVersion string
}

func (st *disconnectStore) SetOption(ctx context.Context, k, v string) error {
	if err := st.memPlatformStore.SetOption(ctx, k, v); err != nil {
		return err
	}
	if st.disconnect != nil {
		st.disconnect()
	}
	return nil
}

func (st *disconnectStore) UpsertPluginMeta(ctx context.Context, meta PluginMetaRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if meta.Version == st.rejectVersion {
		return errors.New("metadata write failed")
	}
	return st.memPlatformStore.UpsertPluginMeta(ctx, meta)
}

func TestCommittedOptionReconcilesJobsOnDisconnectAndRestart(t *testing.T) {
	root := putPlugin(t, "probe", probeManifest, probeScript)
	q := jobStore(t)
	st := &disconnectStore{memPlatformStore: newMemPlatformStore()}
	cfg := RuntimeConfig{Dir: root, Store: st, Jobs: q}
	ctx := t.Context()
	if err := q.Create(ctx, jobs.Job{ID: "task", Plugin: "probe", Handler: "watch", OwnerUID: 1, State: "queued", Payload: []byte("{}"), RunAfter: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		j, err := q.Get(ctx, "task")
		if err != nil || j.State != want {
			t.Fatalf("state=%s want %s: %v", j.State, want, err)
		}
	}
	start := func() *Manager {
		m := NewHost(cfg)
		t.Cleanup(func() { m.Close() })
		if err := m.Load(root); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := start()
	check("paused")
	for _, op := range []struct {
		change func(context.Context, string) error
		want   string
	}{
		{m.Enable, "queued"}, {m.Disable, "paused"}, {m.Enable, "queued"},
	} {
		request, cancel := context.WithCancel(ctx)
		st.disconnect = cancel
		err := op.change(request, "probe")
		if err != nil || request.Err() == nil {
			t.Fatal("cancel after option commit", err)
		}
		cancel()
		check(op.want)
	}
	// Simulate a failed DB sync after an already committed change.
	if err := q.PausePlugin(ctx, "probe"); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(ctx, "probe"); err != nil {
		t.Fatal(err)
	}
	check("queued")
	m.Close()
	if err := q.PausePlugin(ctx, "probe"); err != nil {
		t.Fatal(err)
	}
	check("paused")
	start()
	check("queued")
}

func TestResumeFailureSurfacesAndEnableRetries(t *testing.T) {
	ctx := t.Context()
	db, err := dbx.Open(ctx, "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrate.ApplySQLDirTracked(db.Underlying(), filepath.Join("..", "..", "migrations"), dialect.SQLite); err != nil {
		t.Fatal(err)
	}
	root := putPlugin(t, "probe", probeManifest, probeScript)
	q := jobs.New(db)
	m := NewHost(RuntimeConfig{Dir: root, Jobs: q, State: newMemState()})
	defer m.Close()
	if err := m.Load(root); err != nil {
		t.Fatal(err)
	}
	if err := q.Create(ctx, jobs.Job{ID: "retry", Plugin: "probe", Handler: "watch", OwnerUID: 1, State: "paused", Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_resume BEFORE UPDATE ON host_jobs WHEN NEW.state = 'queued'
		BEGIN SELECT RAISE(ABORT, 'resume failed'); END`); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(ctx, "probe"); err == nil || !strings.Contains(err.Error(), "resume failed") || !m.statusOf("probe").Enabled {
		t.Fatal("lost synchronization error", err)
	}
	if _, err := db.ExecContext(ctx, "DROP TRIGGER reject_resume"); err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(ctx, "probe"); err != nil {
		t.Fatal(err)
	}
	if j, err := q.Get(ctx, "retry"); err != nil || j.State != "queued" {
		t.Fatal(j.State, err)
	}
}

type blockingJobAccount struct {
	fakeAccount
	started chan struct{}
}

func (a *blockingJobAccount) ListPlayers(ctx context.Context, uid int64) ([]PlayerView, error) {
	close(a.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestShutdownInterruptsClaimedStepAtGraceExpiry(t *testing.T) {
	manifest := strings.Replace(probeManifest, `"schedule:jobs"`, `"schedule:jobs","players:read"`, 1)
	manifest = strings.Replace(manifest, "2000", "30000", 1)
	root := putPlugin(t, "probe", manifest, `skin.jobs.register("watch",function(){skin.players.list();while(true){}});`)
	q := jobStore(t)
	m := newJobHost(t, root, q)
	a := &blockingJobAccount{started: make(chan struct{})}
	m.SetAccountService(a)
	if err := q.Create(t.Context(), jobs.Job{ID: "active", Plugin: "probe", Handler: "watch", OwnerUID: 1, State: "queued", Payload: []byte("{}"), MaxAttempts: 1}); err != nil {
		t.Fatal(err)
	}
	m.workers.Go(func() { m.runOneJob("test") })
	select {
	case <-a.started:
	case <-time.After(3 * time.Second):
		t.Fatal("step did not call account service")
	}
	grace, expire := context.WithCancel(t.Context())
	defer expire()
	stopped := make(chan error, 1)
	go func() { stopped <- m.Shutdown(grace) }()
	<-m.ctx.Done()
	expire()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("claimed step ignored shutdown")
	}
}

func TestRollbackRestoresProvenanceAcrossRestart(t *testing.T) {
	m, ring, priv, root := newInstallHost(t)
	st := &disconnectStore{memPlatformStore: newMemPlatformStore()}
	m.cfg.Store = st
	ctx := t.Context()
	dir := t.TempDir()
	first, err := m.InstallBundle(ctx, makeUnsignedBundle(t, dir, "demo", "1.0.0"), InstallOptions{Source: "upload", AcceptUnverified: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	check := func(host *Manager, version, src, trust, signer, digest string) {
		t.Helper()
		got := host.statusOf("demo")
		rec, ok, err := st.GetPluginMeta(ctx, "demo")
		if got == nil || !got.Enabled || got.Version != version || got.Source != src || got.Trust != trust || got.Signer != signer || got.Digest != digest || digest == "" || host.PluginSigner("demo") != signer ||
			err != nil || !ok || rec.Version != version || rec.Source != src || rec.Trust != trust || rec.Signer != signer || rec.Checksum != digest {
			t.Fatalf("incorrect origin: %+v, stored %+v (%v)", got, rec, err)
		}
	}
	// Drop the request as soon as the candidate starts, before its meta write.
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	m.cfg.Audit = func(_ context.Context, action string, _ map[string]any) {
		if action == "plugin_loaded" {
			cancel()
		}
	}
	second, err := m.InstallBundle(request, makeSignedBundle(t, dir, "demo", "2.0.0", ring, priv, "test"), InstallOptions{Source: "market"})
	if err != nil || request.Err() == nil {
		t.Fatal("upgrade", err)
	}
	check(m, "2.0.0", "market", TrustVerified, "test", second.Inspection.ZipSHA)
	restart := func() {
		cfg := m.cfg
		m.Close()
		m = NewHost(cfg)
		t.Cleanup(func() { m.Close() })
		if err := m.Load(root); err != nil {
			t.Fatal(err)
		}
	}
	restart()
	st.rejectVersion = "1.0.0"
	if err := m.Rollback(ctx, "demo"); err == nil || !strings.Contains(err.Error(), "metadata write failed") {
		t.Fatal(err)
	}
	check(m, "2.0.0", "market", TrustVerified, "test", second.Inspection.ZipSHA)
	st.rejectVersion = ""
	request, cancel = context.WithCancel(ctx)
	defer cancel()
	if err := m.Rollback(request, "demo"); err != nil || request.Err() == nil {
		t.Fatal("rollback", err)
	}
	check(m, "1.0.0", "upload", TrustUnsigned, "", first.Inspection.ZipSHA)
	restart()
	check(m, "1.0.0", "upload", TrustUnsigned, "", first.Inspection.ZipSHA)
}

type stalledConfigStore struct {
	*memPlatformStore
	read, release chan struct{}
}

func (s *stalledConfigStore) GetPluginConfig(ctx context.Context, name string) ([]byte, bool, error) {
	raw, ok, err := s.memPlatformStore.GetPluginConfig(ctx, name)
	if s.read != nil {
		close(s.read)
		<-s.release
	}
	return raw, ok, err
}

func TestSaveWaitsForReloadAndUpdatesPublishedConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := putPlugin(t, "cfg", strings.Replace(configPluginManifest, `"required": ["token"],`, "", 1), "skin.log('loaded')")
		st := &stalledConfigStore{memPlatformStore: newMemPlatformStore()}
		m := NewHost(RuntimeConfig{Dir: root, Store: st})
		defer m.Close()
		if err := m.Load(root); err != nil {
			t.Fatal(err)
		}
		if err := m.Enable(t.Context(), "cfg"); err != nil {
			t.Fatal(err)
		}
		st.read, st.release = make(chan struct{}), make(chan struct{})
		reloaded, saved := make(chan error, 1), make(chan error, 1)
		go func() { reloaded <- m.Reload(t.Context(), "cfg") }()
		<-st.read
		go func() {
			_, err := m.SavePluginConfig(t.Context(), "cfg", map[string]any{"name": "latest"})
			saved <- err
		}()
		synctest.Wait()
		if len(saved) != 0 {
			t.Error("save bypassed reload")
		}
		close(st.release)
		if err := <-reloaded; err != nil {
			t.Fatal(err)
		}
		if err := <-saved; err != nil {
			t.Fatal(err)
		}
		st.read = nil
		for range 2 {
			view, err := m.PluginConfig("cfg")
			if err != nil || view.Values["name"] != "latest" {
				t.Fatalf("lost saved config: %+v, %v", view, err)
			}
			if err := m.Reload(t.Context(), "cfg"); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestShutdownCancelsDetachedPluginWorkAndJoins(t *testing.T) {
	m := NewHost(RuntimeConfig{})
	finish, err := m.beginChange(t.Context(), "probe")
	if err != nil {
		t.Fatal(err)
	}
	parent, cancel := context.WithCancel(t.Context())
	cancel()
	work, release := m.workContext(parent, 30*time.Second)
	defer release()
	if work.Err() != nil {
		t.Fatal("request cancelled committed work")
	}
	grace, expire := context.WithCancel(t.Context())
	defer expire()
	done := make(chan error, 1)
	go func() { done <- m.Shutdown(grace) }()
	<-m.ctx.Done()
	if work.Err() != nil {
		t.Fatal("premature cancellation")
	}
	expire()
	select {
	case <-work.Done():
	case <-time.After(time.Second):
		t.Fatal("missed shutdown deadline")
	}
	if len(done) != 0 {
		t.Fatal("did not join activation")
	}
	finish()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
