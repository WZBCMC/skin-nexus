package plugin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

var (
	ErrInstallBlocked  = errors.New("plugin install blocked by plan")
	ErrConsentRequired = errors.New("plugin install requires capability consent")
	ErrNoRollback      = errors.New("no rollback version available")
	// ErrUnverifiedPlugin means the bundle is unsigned, signed by an unknown
	// key, or has an invalid signature. Local uploads may retry with
	// AcceptUnverified; the market path never does.
	ErrUnverifiedPlugin = errors.New("plugin bundle is not signed by a trusted key")
	ErrDigestMismatch   = errors.New("plugin bundle changed since inspection")
)

// InstallOptions carries the caller's trust decision.
type InstallOptions struct {
	Consent          bool
	Source           string // market | upload | manual
	AcceptUnverified bool
	ExpectedZipSHA   string // optional: binds confirmation to inspected bytes
}

type DataPurger interface {
	DeletePluginData(ctx context.Context, plugin string) error
}

type InstallResult struct {
	Plan       *InstallPlan      `json:"plan,omitempty"`
	State      string            `json:"state"`
	Source     string            `json:"source,omitempty"`
	Inspection *BundleInspection `json:"inspection,omitempty"`
}

func (m *Manager) stateDir() string {
	if m.cfg.StateDir != "" {
		return m.cfg.StateDir
	}
	return filepath.Join(m.pluginDir(), ".state")
}

func (m *Manager) ensureInstallDirs() error {
	for _, d := range []string{"staging", "rollback", "quarantine", "cache"} {
		if err := os.MkdirAll(filepath.Join(m.stateDir(), d), 0o755); err != nil {
			return err
		}
	}
	return nil
}

func txID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// InstallBytes writes bytes to a temporary file and installs it. Market
// downloads already verified the transport SHA-256; InspectBundle re-checks
// the signature here.
func (m *Manager) InstallBytes(ctx context.Context, data []byte, opts InstallOptions) (*InstallResult, error) {
	if err := m.ensureInstallDirs(); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Join(m.stateDir(), "staging"), "bundle-*.zip")
	if err != nil {
		return nil, err
	}
	path := tmp.Name()
	defer os.Remove(path)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	return m.InstallBundle(ctx, path, opts)
}

// InstallBundle inspects trust, stages the bundle, and atomically swaps it into
// the live plugin directory. New installs stay disabled; upgrades keep their
// previous enabled state.
func (m *Manager) InstallBundle(ctx context.Context, zipPath string, opts InstallOptions) (result *InstallResult, retErr error) {
	if err := m.ensureInstallDirs(); err != nil {
		return nil, err
	}
	insp, err := m.InspectBundle(zipPath)
	if err != nil {
		return nil, err
	}
	if opts.ExpectedZipSHA != "" && opts.ExpectedZipSHA != insp.ZipSHA {
		return &InstallResult{Inspection: insp, State: "stale", Source: opts.Source}, ErrDigestMismatch
	}
	if insp.Status != TrustVerified && !opts.AcceptUnverified {
		return &InstallResult{Inspection: insp, State: "unverified", Source: opts.Source}, ErrUnverifiedPlugin
	}
	finish, err := m.beginChange(ctx, insp.Name)
	if err != nil {
		return nil, err
	}
	defer finish()
	source := opts.Source
	if source == "" {
		source = "manual"
	}
	txid := txID()
	if txStore := m.installTxStore(); txStore != nil {
		kind, from := "install", ""
		if cur := m.statusOf(insp.Name); cur != nil {
			kind, from = "upgrade", cur.Version
		}
		_ = txStore.CreateInstallTx(ctx, InstallTxRecord{
			ID: txid, Plugin: insp.Name, Kind: kind, FromVersion: from, ToVersion: insp.Version,
			Source: source, State: "verifying", ActorUID: ActorFromContext(ctx),
		})
		defer func() {
			state := "failed"
			if result != nil && result.State != "" {
				state = result.State
			}
			msg := ""
			if retErr != nil {
				msg = retErr.Error()
			}
			commit, cancel := m.workContext(ctx, 5*time.Second)
			defer cancel()
			_ = txStore.UpdateInstallTx(commit, txid, state, msg)
		}()
	}
	tx := txID()
	stage := filepath.Join(m.stateDir(), "staging", tx)
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	if err := extractZip(zipPath, stage); err != nil {
		return nil, err
	}
	root, err := findPluginRoot(stage)
	if err != nil {
		return nil, err
	}
	info, err := loadManifest(root, insp.Name)
	if err != nil {
		return nil, err
	}
	if info.Version != insp.Version {
		return nil, fmt.Errorf("bundle version %s != manifest version %s", insp.Version, info.Version)
	}
	if m.cfg.HostVersion != "" {
		if err := info.CheckMinServer(m.cfg.HostVersion); err != nil {
			return &InstallResult{Plan: &InstallPlan{Name: insp.Name, Version: insp.Version, CanInstall: false, Missing: []string{err.Error()}}, State: "blocked", Source: source, Inspection: insp}, ErrInstallBlocked
		}
	}
	plan, err := m.PlanInstall(PlanInput{
		Name: info.Name, Version: info.Version, Permissions: info.Permissions,
		Requires: info.Requires, Conflicts: info.Conflicts,
	})
	if err != nil {
		return nil, err
	}
	if !plan.CanInstall {
		return &InstallResult{Plan: plan, State: "blocked", Source: source, Inspection: insp}, ErrInstallBlocked
	}
	if len(plan.AddedPermissions) > 0 && !opts.Consent {
		return &InstallResult{Plan: plan, State: "consent", Source: source, Inspection: insp}, ErrConsentRequired
	}
	wasEnabled := m.enabledBeforeSwap(ctx, info.Name)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target := filepath.Join(m.pluginDir(), info.Name)
	backup := filepath.Join(m.stateDir(), "rollback", info.Name)
	previous, err := m.currentOrigin(ctx, info.Name)
	if err != nil {
		return nil, err
	}
	hadTarget := false
	if _, err := os.Stat(target); err == nil {
		if err := os.RemoveAll(backup); err != nil {
			return nil, err
		}
		// A sibling, outside both the package and its public assets. Write
		// before moving the directory so a backup never precedes its origin.
		data, err := json.Marshal(previous)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(backup+".json", data, 0600); err != nil {
			return nil, err
		}
		if err := os.Rename(target, backup); err != nil {
			return nil, fmt.Errorf("move old plugin aside: %w", err)
		}
		hadTarget = true
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err := os.Rename(root, target); err != nil {
		if hadTarget {
			err = errors.Join(err, os.Rename(backup, target))
		}
		return nil, fmt.Errorf("activate plugin: %w", err)
	}
	if !hadTarget {
		backup = ""
	}
	incoming := bundleOrigin{Name: info.Name, Version: info.Version, Source: source, Trust: insp.Status, Signer: insp.KeyID, Checksum: insp.ZipSHA}
	if err := m.activateSwap(ctx, info.Name, root, target, backup, wasEnabled, incoming, previous); err != nil {
		return nil, err
	}
	st := m.statusOf(info.Name)
	action := "plugin_install"
	if wasEnabled {
		action = "plugin_upgrade"
	}
	m.audit(ctx, action, map[string]any{
		"plugin": info.Name, "version": info.Version, "source": source,
		"trust": insp.Status, "signer": insp.KeyID, "digest": insp.ZipSHA,
	})
	return &InstallResult{Plan: plan, State: st.State, Source: source, Inspection: insp}, nil
}

func (m *Manager) enabledBeforeSwap(ctx context.Context, name string) bool {
	m.mu.RLock()
	inst := m.instances[name]
	running := inst != nil && inst.enabled
	m.mu.RUnlock()
	return running || m.enabledOption(ctx, name)
}

func (m *Manager) statusOf(name string) *Status {
	m.mu.RLock()
	inst := m.instances[name]
	if inst == nil {
		m.mu.RUnlock()
		return nil
	}
	st, rt := inst.status(), inst.rt
	m.mu.RUnlock()
	st.addRuntime(rt)
	return &st
}

// Only the host writes rollback metadata. Never accept provenance supplied
// inside an uploaded package. Old backups lack a record and carry no trust.
type bundleOrigin struct {
	Name, Version, Source, Trust, Signer, Checksum string
}

func (m *Manager) currentOrigin(ctx context.Context, name string) (bundleOrigin, error) {
	m.mu.RLock()
	inst := m.instances[name]
	if inst != nil {
		defer m.mu.RUnlock()
		return bundleOrigin{name, inst.info.Version, inst.source, inst.trust, inst.signer, inst.checksum}, nil
	}
	m.mu.RUnlock()
	if st := m.platformStore(); st != nil {
		meta, ok, err := st.GetPluginMeta(ctx, name)
		if err != nil {
			return bundleOrigin{}, err
		}
		if ok {
			return bundleOrigin{name, meta.Version, meta.Source, meta.Trust, meta.Signer, meta.Checksum}, nil
		}
	}
	return bundleOrigin{Name: name, Source: "manual"}, nil
}

// Once the directory has moved, finish activation or restore the previous
// copy even if the HTTP request disconnects. The caller still owns the
// per-plugin change, so Close waits for both VMs and any recovery load.
func (m *Manager) activateSwap(ctx context.Context, name, source, target, backup string, wasEnabled bool, incoming, previous bundleOrigin) error {
	m.stopRuntime(name)
	load := func(origin bundleOrigin, restoring bool) error {
		loadCtx, cancel := m.workContext(ctx, 30*time.Second)
		defer cancel()
		inst, err := m.loadOne(loadCtx, name, wasEnabled)
		if err != nil {
			return err
		}
		if origin.Name != name || origin.Version != "" && origin.Version != inst.info.Version {
			closeRuntimes(inst.rt, inst.jobRt)
			return errors.New("plugin origin does not match backup")
		}
		inst.source, inst.trust, inst.signer, inst.checksum = origin.Source, origin.Trust, origin.Signer, origin.Checksum
		// One upsert binds version and provenance before dispatch can use
		// the new signer. On a write failure, restore the previous service
		// even when the database still refuses writes.
		saveErr := m.syncState(loadCtx, inst)
		if saveErr != nil && !restoring {
			closeRuntimes(inst.rt, inst.jobRt)
			return saveErr
		}
		if err := m.replaceInstance(name, inst); err != nil {
			return errors.Join(err, saveErr)
		}
		return saveErr
	}
	if err := load(incoming, false); err != nil {
		activationErr := fmt.Errorf("plugin activation failed: %w", err)
		// Return a failed candidate to staging (cleaned by InstallBundle)
		// or its rollback slot (an operator can retry after fixing config).
		if err := os.Rename(target, source); err != nil {
			return errors.Join(activationErr, err)
		}
		if backup == "" {
			m.removeInstance(name)
			return activationErr
		}
		if err := os.Rename(backup, target); err != nil {
			return errors.Join(activationErr, err)
		}
		return errors.Join(activationErr, load(previous, true))
	}
	return nil
}

// Rollback restores the previous version saved by the last upgrade.
func (m *Manager) Rollback(ctx context.Context, name string) error {
	if !nameRe.MatchString(name) {
		return ErrNoRollback
	}
	finish, err := m.beginChange(ctx, name)
	if err != nil {
		return err
	}
	defer finish()
	backup := filepath.Join(m.stateDir(), "rollback", name)
	if _, err := os.Stat(backup); err != nil {
		return ErrNoRollback
	}
	origin := bundleOrigin{Name: name, Source: "manual"}
	if data, err := os.ReadFile(backup + ".json"); err == nil {
		if err := json.Unmarshal(data, &origin); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	previous, err := m.currentOrigin(ctx, name)
	if err != nil {
		return err
	}
	wasEnabled := m.enabledBeforeSwap(ctx, name)
	if err := ctx.Err(); err != nil {
		return err
	}
	target := filepath.Join(m.pluginDir(), name)
	trash := filepath.Join(m.stateDir(), "quarantine", "trash", txID())
	if err := os.MkdirAll(filepath.Dir(trash), 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(target); err == nil {
		if err := os.Rename(target, trash); err != nil {
			return err
		}
	} else if os.IsNotExist(err) {
		trash = ""
	} else {
		return err
	}
	if err := os.Rename(backup, target); err != nil {
		if trash != "" {
			return errors.Join(err, os.Rename(trash, target))
		}
		return err
	}
	if err := m.activateSwap(ctx, name, backup, target, trash, wasEnabled, origin, previous); err != nil {
		return err
	}
	_ = os.Remove(backup + ".json")
	m.audit(ctx, "plugin_rollback", map[string]any{"plugin": name})
	return nil
}

// Uninstall removes the live plugin directory. Data is kept unless purge.
func (m *Manager) Uninstall(ctx context.Context, name string, purge bool) error {
	finish, err := m.beginChange(ctx, name)
	if err != nil {
		return err
	}
	defer finish()
	if err := m.disable(ctx, name); err != nil {
		return err
	}
	target := filepath.Join(m.pluginDir(), name)
	trash := filepath.Join(m.stateDir(), "quarantine", "trash", txID())
	if err := os.MkdirAll(filepath.Dir(trash), 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(target); err == nil {
		if err := os.Rename(target, trash); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	m.removeInstance(name)
	if purge {
		if p, ok := m.platformStore().(DataPurger); ok {
			if err := p.DeletePluginData(ctx, name); err != nil {
				return err
			}
		}
	}
	m.audit(ctx, "plugin_uninstall", map[string]any{"plugin": name, "purge": purge})
	return nil
}

func (m *Manager) stopRuntime(name string) {
	m.mu.Lock()
	inst, ok := m.instances[name]
	if !ok {
		m.mu.Unlock()
		return
	}
	rt, jobRt := inst.rt, inst.jobRt
	inst.rt, inst.jobRt = nil, nil
	inst.enabled = false
	inst.state = "disabled"
	inst.health = "disabled"
	inst.updatedAt = time.Now()
	m.refreshHostInfoLocked()
	m.mu.Unlock()
	closeRuntimes(rt, jobRt)
}

func (m *Manager) removeInstance(name string) {
	m.mu.Lock()
	var rt, jobRt *runtime
	if inst, ok := m.instances[name]; ok {
		rt, jobRt = inst.rt, inst.jobRt
		inst.rt, inst.jobRt = nil, nil
		delete(m.instances, name)
	}
	out := m.order[:0]
	for _, n := range m.order {
		if n != name {
			out = append(out, n)
		}
	}
	m.order = out
	m.refreshHostInfoLocked()
	m.mu.Unlock()
	closeRuntimes(rt, jobRt)
}

// CleanupOldState prunes rollback copies older than the retention window.
func (m *Manager) CleanupOldState(maxAge time.Duration) {
	root := filepath.Join(m.stateDir(), "rollback")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cut := time.Now().Add(-maxAge)
	for _, e := range entries {
		info, err := e.Info()
		if err == nil && info.ModTime().Before(cut) {
			_ = os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
}
