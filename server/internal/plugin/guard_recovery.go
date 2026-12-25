package plugin

import (
	"encoding/json"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"time"
)

// This is host-owned metadata, never accepted from plugin.json. A non-nil
// empty set means registration completed without any fail-closed guards.
// Older hosts persisted permissions but not the outcomes of JS registration.
type storedManifest struct {
	Manifest
	GuardPolicies map[string]bool `json:"guardPolicies"`
}

// Unrelated malformed fields (e.g. routes) must not hide declarations.
type guardDeclaration struct {
	Name          string          `json:"name"`
	Permissions   []string        `json:"permissions"`
	GuardPolicies map[string]bool `json:"guardPolicies"`
}

func (m *Manager) currentPolicies(name string) map[string]bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if inst := m.instances[name]; inst != nil {
		return inst.guardPolicies
	}
	return nil
}

// Called under beginChange, before publishing a failed instance. Never hold
// the dispatch lock across SQL or filesystem I/O. SQL may already describe
// the incoming version while a pending journal still protects its predecessor.
func (m *Manager) failurePolicies(name string, next *instance) map[string]bool {
	if !nameRe.MatchString(name) {
		return nil
	}
	ctx, cancel := m.workContext(m.ctx, 5*time.Second)
	defer cancel()
	previous := m.currentPolicies(name)
	enabled, err := m.readEnabledOption(ctx, name)
	if err != nil {
		slog.Warn("plugin: cannot confirm guard enablement", "plugin", name, "error", err)
	} else if !enabled && previous == nil {
		return nil
	}

	var deny map[string]bool
	include := func(policy map[string]bool) {
		if policy == nil {
			return
		}
		if deny == nil {
			deny = make(map[string]bool)
		}
		for kind, closed := range policy {
			if knownGuards[kind] && closed {
				deny[kind] = true
			}
		}
	}
	include(previous)
	// A candidate that failed after JS registration cannot revoke a
	// previous policy, even when it registered no guards.
	if len(next.guardPolicies) > 0 {
		include(next.guardPolicies)
	}
	declared := next.info.hasPermission(PermAuthGuards)
	if st := m.platformStore(); st != nil {
		meta, ok, err := st.GetPluginMeta(ctx, name)
		if err != nil {
			slog.Warn("plugin: cannot read guard metadata", "plugin", name, "error", err)
		} else if ok && len(meta.Manifest) != 0 {
			var stored guardDeclaration
			if err := json.Unmarshal(meta.Manifest, &stored); err == nil && stored.Name == name {
				include(stored.GuardPolicies)
				declared = declared || slices.Contains(stored.Permissions, PermAuthGuards)
			}
		}
	}
	if j, err := m.pendingIntent(name); err == nil {
		include(j.PreviousGuards)
	}
	if deny != nil {
		return deny
	}

	// No exact policy survived. Never run code to reconstruct one or let
	// disk contents specify an allow override. A previous rollback point
	// is relevant only when no newer registration snapshot is available.
	declares := func(dir string) bool {
		var raw struct {
			Name        string
			Permissions []string
		}
		return readManifest(dir, &raw) == nil && raw.Name == name && slices.Contains(raw.Permissions, PermAuthGuards)
	}
	// A rollback receipt may belong to an older, less restrictive
	// version. It cannot narrow an unknown current registration.
	declared = declared || declares(filepath.Join(m.pluginDir(), name))
	if !declared {
		for _, dir := range []string{
			filepath.Join(m.stateDir(), "pending", name, "tree"),
			filepath.Join(m.stateDir(), "rollback", name),
		} {
			var backup rollbackReceipt
			if err := readRecord(dir+".json", &backup); err == nil && backup.Name == name && !backup.Blocked && backup.GuardPolicies != nil {
				include(backup.GuardPolicies)
				return deny
			}
			if declares(dir) {
				declared = true
				break
			}
		}
	}
	if declared {
		slog.Warn("plugin: guard registrations unavailable, denying all guard kinds", "plugin", name)
		return maps.Clone(knownGuards)
	}
	return nil
}
