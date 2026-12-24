package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"
)

// The ZIP hash is the administrator's consent and SQL identity. TreeSHA
// binds it to the actual extracted bytes (including bundle.json), independent
// of compression, timestamps and a possible enclosing directory in the ZIP.
type bundleOrigin struct {
	Name, Version, Source, Trust, Signer, Checksum string
	TreeSHA                                        string
	Blocked                                        bool // preserve a damaged tree during repair, never execute it
}

func treeSHA(dir string) (string, error) {
	h := sha256.New()
	var total int64
	files := 0
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		files++
		if !d.Type().IsRegular() || files > maxZipEntries {
			return ErrDigestMismatch
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		content := sha256.New()
		n, err := io.Copy(content, io.LimitReader(f, maxZipEntryBytes+1))
		if err != nil {
			return err
		}
		total += n
		if n > maxZipEntryBytes || total > maxZipTotalBytes {
			return ErrDigestMismatch
		}
		fmt.Fprintf(h, "%s\x00%x\n", filepath.ToSlash(rel), content.Sum(nil))
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (o bundleOrigin) verify(name, version, dir string) error {
	if o.Blocked || o.Version != version {
		return ErrDigestMismatch
	}
	return o.checkTree(name, dir)
}

func (o bundleOrigin) checkTree(name, dir string) error {
	if o.Name != name || o.TreeSHA == "" {
		return ErrDigestMismatch
	}
	hash, err := treeSHA(dir)
	if err != nil {
		return err
	}
	if hash != o.TreeSHA {
		return ErrDigestMismatch
	}
	return nil
}

func (o bundleOrigin) matches(p PluginMetaRecord) bool {
	return p.Name == o.Name && p.Version == o.Version && p.Source == o.Source && p.Checksum == o.Checksum && p.Trust == o.Trust && p.Signer == o.Signer
}

func (m *Manager) swapPath(kind, name string) string {
	return filepath.Join(m.stateDir(), kind, name+".json")
}

func readRecord(path string, record any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, record)
}

// Persist a complete record before renaming any plugin directory. The
// directory sync makes the rename durable on systems that support it.
func writeRecord(path string, record any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".record-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(record)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	if goruntime.GOOS != "windows" {
		d, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer d.Close()
		return d.Sync()
	}
	return nil
}

func (m *Manager) managedOrigin(name string, meta PluginMetaRecord) (bundleOrigin, error) {
	var o bundleOrigin
	if err := readRecord(m.swapPath("origins", name), &o); err != nil || !o.matches(meta) {
		return bundleOrigin{}, ErrDigestMismatch
	}
	return o, nil
}

// Previous is nil for a first installation. Rollback moves the outgoing
// version into quarantine instead of overwriting the incoming backup.
type swapIntent struct {
	Incoming bundleOrigin
	Previous *bundleOrigin
	Rollback bool
	ID       string
}

func (m *Manager) outgoingPath(j swapIntent) string {
	if j.Rollback {
		return filepath.Join(m.stateDir(), "quarantine", "trash", j.ID)
	}
	return filepath.Join(m.stateDir(), "rollback", j.Incoming.Name)
}

func (m *Manager) finishSwap(j swapIntent) error {
	name := j.Incoming.Name
	if err := writeRecord(m.swapPath("origins", name), j.Incoming); err != nil {
		return err
	}
	if j.Rollback {
		_ = os.Remove(m.swapPath("rollback", name))
	}
	return os.Remove(m.swapPath("pending", name))
}

func (m *Manager) recoverSwaps(ctx context.Context) error {
	entries, err := os.ReadDir(filepath.Join(m.stateDir(), "pending"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		if !nameRe.MatchString(name) {
			return ErrDigestMismatch
		}
		done, err := m.beginChange(ctx, name)
		if err != nil {
			return err
		}
		err = m.recoverSwap(ctx, name)
		done()
		if err != nil {
			return fmt.Errorf("recover plugin %s: %w", name, err)
		}
	}
	return nil
}

// SQL is the commit point. Until then restore the previous tree, even for
// a same-version replacement. Recovery is idempotent across both renames.
func (m *Manager) recoverSwap(ctx context.Context, name string) error {
	pending := m.swapPath("pending", name)
	var j swapIntent
	if err := readRecord(pending, &j); err != nil {
		return err
	}
	if id, err := hex.DecodeString(j.ID); err != nil || len(id) != 16 || j.Incoming.Name != name {
		return ErrDigestMismatch
	}
	target := filepath.Join(m.pluginDir(), name)
	old := m.outgoingPath(j)
	if j.Previous != nil {
		if _, err := os.Stat(old); os.IsNotExist(err) {
			// Before the first rename, or already restored. An identical ZIP
			// may match the SQL row even before a repair has started.
			if err := j.Previous.checkTree(name, target); err != nil {
				return err
			}
			return os.Remove(pending)
		} else if err != nil {
			return err
		}
	}
	committed := false
	if st := m.platformStore(); st != nil {
		meta, ok, err := st.GetPluginMeta(ctx, name)
		if err != nil {
			return err
		}
		committed = ok && j.Incoming.matches(meta)
	} else {
		var current bundleOrigin
		committed = readRecord(m.swapPath("origins", name), &current) == nil && current == j.Incoming
	}
	// Reinstalling identical bytes can match the existing SQL row before
	// either rename. A missing live tree between moves is never a commit.
	if _, err := os.Stat(target); os.IsNotExist(err) && j.Previous != nil {
		committed = false
	}
	if committed {
		if err := j.Incoming.verify(name, j.Incoming.Version, target); err != nil {
			return err
		}
		return m.finishSwap(j)
	}
	if j.Previous != nil {
		if err := j.Previous.checkTree(name, old); err != nil {
			return err
		}
	}
	if _, err := os.Stat(target); err == nil {
		dest := filepath.Join(m.stateDir(), "quarantine", j.ID)
		if j.Rollback {
			if err := j.Incoming.verify(name, j.Incoming.Version, target); err != nil {
				return err
			}
			dest = filepath.Join(m.stateDir(), "rollback", name)
		}
		if err := os.Rename(target, dest); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if j.Previous != nil {
		if err := os.Rename(old, target); err != nil {
			return err
		}
	}
	return os.Remove(pending)
}

func (m *Manager) swap(ctx context.Context, source string, incoming bundleOrigin, enabled, rollback bool) error {
	name := incoming.Name
	release, err := m.reserveInstance(name)
	if err != nil {
		return err
	}
	defer release()
	target := filepath.Join(m.pluginDir(), name)
	pending := m.swapPath("pending", name)
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		return errors.New("plugin swap pending recovery")
	}
	j := swapIntent{Incoming: incoming, Rollback: rollback, ID: txID()}
	old := m.outgoingPath(j)
	if err := os.MkdirAll(filepath.Dir(old), 0700); err != nil {
		return err
	}
	if _, err := os.Stat(target); err == nil {
		previous, err := m.currentOrigin(ctx, name)
		if err != nil {
			return err
		}
		j.Previous = &previous
		if !rollback {
			if err := os.RemoveAll(old); err != nil {
				return err
			}
			if err := writeRecord(old+".json", previous); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writeRecord(pending, j); err != nil {
		return err
	}
	if j.Previous != nil {
		if err := os.Rename(target, old); err != nil {
			return errors.Join(err, os.Remove(pending))
		}
	}
	if err := os.Rename(source, target); err != nil {
		if j.Previous != nil {
			if restore := os.Rename(old, target); restore != nil {
				return errors.Join(err, restore)
			}
		}
		return errors.Join(err, os.Remove(pending))
	}
	m.stopRuntime(name)
	load := func(origin bundleOrigin, restore bool) error {
		work, cancel := m.workContext(ctx, 30*time.Second)
		defer cancel()
		inst, err := m.loadOne(work, name, enabled, &origin)
		if err != nil {
			return err
		}
		// Restoring uses the intact previous SQL row, even if all writes fail.
		if !restore {
			if err := m.syncState(work, inst, false); err != nil {
				closeRuntimes(inst.rt, inst.jobRt)
				return err
			}
		}
		m.replaceInstance(name, inst)
		return nil
	}
	if err := load(incoming, false); err != nil {
		failure := fmt.Errorf("plugin activation failed: %w", err)
		if err := os.Rename(target, source); err != nil {
			return errors.Join(failure, err)
		}
		if j.Previous == nil {
			m.removeInstance(name)
		} else {
			if err := os.Rename(old, target); err != nil {
				return errors.Join(failure, err)
			}
			failure = errors.Join(failure, load(*j.Previous, true))
		}
		return errors.Join(failure, os.Remove(pending))
	}
	return m.finishSwap(j)
}
