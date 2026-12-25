package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

var (
	ErrPluginNoConfig  = errors.New("plugin has no config schema")
	ErrPluginNoStore   = errors.New("plugin store is not configured")
	ErrPluginNoSecrets = errors.New("plugin secret box is not configured")
)

// ConfigView is the admin-safe shape: secret values are always masked.
type ConfigView struct {
	Schema  json.RawMessage `json:"schema"`
	Values  map[string]any  `json:"values"`
	Secrets map[string]bool `json:"secrets,omitempty"`
}

func decodePublicConfig(data []byte) (map[string]any, error) {
	raw := map[string]any{}
	if len(data) == 0 {
		return raw, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if raw == nil || dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("config: expected one JSON object")
	}
	return raw, nil
}

// Preserve the full public values for rollback. Carry only keys still
// declared by the incoming schema into its validation.
func (m *Manager) upgradeConfig(ctx context.Context, info Info) (backup, incoming []byte, err error) {
	m.mu.RLock()
	cur := m.instances[info.Name]
	m.mu.RUnlock()
	if cur == nil || cur.configSchema == nil {
		return nil, nil, nil
	}
	values := cur.publicValues()
	// A failed startup may leave only defaults in memory. Use the
	// durable public values, including any later admin correction.
	if st := m.platformStore(); cur.loadFailed && st != nil {
		raw, _, err := st.GetPluginConfig(ctx, info.Name)
		if err != nil {
			return nil, nil, err
		}
		values, err = decodePublicConfig(raw)
		if err != nil {
			return nil, nil, err
		}
		cur.configSchema.stripSecrets(values)
	}
	backup, err = json.Marshal(values)
	if err != nil || info.Config == nil {
		return backup, nil, err
	}
	schema, err := parseConfigSchema(info.Config.Schema)
	if err != nil {
		return nil, nil, err
	}
	keepDeclared(values, schema.ByName)
	incoming, err = json.Marshal(values)
	return backup, incoming, err
}

func keepDeclared(values map[string]any, fields map[string]*ConfigField) {
	for name, value := range values {
		f := fields[name]
		if f == nil {
			delete(values, name)
		} else if obj, ok := value.(map[string]any); ok && f.Type == "object" {
			keepDeclared(obj, f.ByName)
		}
	}
}

func (m *Manager) loadConfig(ctx context.Context, name string, info Info, snapshot []byte) (*ConfigSchema, *configState, error) {
	if info.Config == nil {
		return nil, newConfigState(nil), nil
	}
	schema, err := parseConfigSchema(info.Config.Schema)
	if err != nil {
		return nil, nil, err
	}
	raw := map[string]any{}
	legacy := make(map[string]bool)
	if st := m.platformStore(); st != nil {
		data := snapshot
		if data == nil {
			data, _, err = st.GetPluginConfig(ctx, name)
			if err != nil {
				return schema, newConfigState(nil), err
			}
		}
		raw, err = decodePublicConfig(data)
		if err != nil {
			return schema, newConfigState(nil), err
		}
		for _, f := range schema.secrets {
			obj := f.parent(raw, false)
			previous, present := obj[f.name]
			delete(obj, f.name)
			ct, nonce, _, ok, err := st.GetPluginSecret(ctx, name, f.key)
			if err != nil {
				return schema, newConfigState(nil), err
			}
			if !ok {
				// Older hosts stored nested secrets in public JSON. Promote
				// them atomically with the sanitized metadata, never from a
				// rollback receipt and never over an existing ciphertext.
				if snapshot == nil && len(f.parents) > 0 && present && previous != "" && previous != nil {
					obj[f.name] = previous
					legacy[f.key] = true
				}
				continue
			}
			if m.cfg.SecretBox == nil {
				return schema, newConfigState(nil), ErrPluginNoSecrets
			}
			plain, err := m.cfg.SecretBox.OpenString(ct, nonce)
			if err != nil {
				return schema, newConfigState(nil), fmt.Errorf("secret %s: %w", f.key, err)
			}
			if obj := f.parent(raw, true); obj != nil {
				obj[f.name] = plain
			}
		}
	}
	values, err := schema.Normalize(raw)
	if err != nil {
		// An unrelated invalid public setting must not erase the valid
		// secrets needed by the repair form. Never expose arbitrary raw
		// configuration (it may contain unknown fields).
		cfg := newConfigState(nil)
		for _, f := range schema.secrets {
			if v, ok := f.parent(raw, false)[f.name].(string); ok {
				f.parent(cfg.values, true)[f.name] = v
			}
		}
		cfg.importSecrets = legacy
		return schema, cfg, err
	}
	cfg := newConfigState(values)
	cfg.importSecrets = legacy
	return schema, cfg, nil
}

// PluginConfig returns the schema and masked values for the admin form.
func (m *Manager) PluginConfig(name string) (*ConfigView, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	inst, ok := m.instances[name]
	if !ok {
		return nil, ErrPluginNotFound
	}
	if inst.configSchema == nil {
		return nil, ErrPluginNoConfig
	}
	values := map[string]any{}
	if inst.config != nil {
		values = inst.config.all()
	}
	if len(values) == 0 {
		values = inst.configSchema.Defaults()
	}
	return &ConfigView{
		Schema:  inst.configSchema.Raw,
		Values:  inst.configSchema.MaskSecrets(values),
		Secrets: inst.configSchema.SecretFields(),
	}, nil
}

// SavePluginConfig validates, persists and applies a config update. A masked
// secret ("********") preserves the stored value, which lets the admin form
// round-trip without ever sending the plaintext back to the browser.
func (m *Manager) SavePluginConfig(ctx context.Context, name string, values map[string]any) (*ConfigView, error) {
	finish, err := m.beginChange(ctx, name)
	if err != nil {
		return nil, err
	}
	defer finish()
	m.mu.RLock()
	inst, ok := m.instances[name]
	if !ok {
		m.mu.RUnlock()
		return nil, ErrPluginNotFound
	}
	schema := inst.configSchema
	m.mu.RUnlock()
	if schema == nil {
		return nil, ErrPluginNoConfig
	}
	old := inst.config.all()
	st := m.platformStore()
	if st == nil {
		return nil, ErrPluginNoStore
	}
	input := cloneJSON(values).(map[string]any)
	for _, f := range schema.secrets {
		obj := f.parent(input, false)
		v, present := obj[f.name]
		if present && v != secretMask {
			if v == nil {
				return nil, &ConfigError{Path: f.name, Message: "must not be null"}
			}
			if v == "" {
				delete(obj, f.name)
			}
			continue
		}
		delete(obj, f.name)
		if prior, ok := f.parent(old, false)[f.name]; ok {
			if parent := f.parent(input, true); parent != nil {
				parent[f.name] = prior
			}
		}
	}
	normalized, err := schema.Normalize(input)
	if err != nil {
		return nil, err
	}
	if err := m.saveConfig(ctx, inst, values, normalized, old); err != nil {
		return nil, err
	}
	inst.config.replace(normalized)
	m.audit(ctx, "plugin_config_update", map[string]any{"plugin": name, "keys": sortedKeys(values)})
	return m.PluginConfig(name)
}

// The change owner serializes this with SavePluginConfig. Preserve the
// durable public fields even if validation failed before VM startup.
func (m *Manager) flushLegacyConfig(ctx context.Context, name string) error {
	m.mu.RLock()
	inst := m.instances[name]
	m.mu.RUnlock()
	if inst == nil || inst.config == nil || len(inst.config.importSecrets) == 0 {
		return nil
	}
	raw, _, err := m.platformStore().GetPluginConfig(ctx, name)
	if err != nil {
		return err
	}
	values, err := decodePublicConfig(raw)
	if err != nil {
		return err
	}
	old := inst.config.all()
	inst.configSchema.stripSecrets(values)
	for _, f := range inst.configSchema.secrets {
		if inst.config.importSecrets[f.key] {
			v, ok := f.parent(old, false)[f.name].(string)
			parent := f.parent(values, true)
			if !ok || parent == nil {
				return &ConfigError{Path: f.name, Message: "invalid legacy secret"}
			}
			parent[f.name] = v
		}
	}
	return m.saveConfig(ctx, inst, nil, values, old)
}

func (m *Manager) saveConfig(ctx context.Context, inst *instance, input, normalized, old map[string]any) error {
	name, schema, st := inst.info.Name, inst.configSchema, m.platformStore()
	public := cloneJSON(normalized).(map[string]any)
	schema.stripSecrets(public)
	raw, err := json.Marshal(public)
	if err != nil {
		return err
	}
	if err := m.withActivation(ctx, func(ctx context.Context) error {
		for _, f := range schema.secrets {
			if f.parent(input, false)[f.name] == "" {
				if err := st.DeletePluginSecret(ctx, name, f.key); err != nil {
					return err
				}
			}
		}
		if err := m.writeSecrets(ctx, inst, normalized, old); err != nil {
			return err
		}
		return st.SetPluginConfig(ctx, name, raw)
	}); err != nil {
		return err
	}
	inst.config.importSecrets = nil
	return nil
}

func (m *Manager) writeSecrets(ctx context.Context, inst *instance, values, old map[string]any) error {
	for _, f := range inst.configSchema.secrets {
		s, ok := f.parent(values, false)[f.name].(string)
		if !ok || (!inst.config.importSecrets[f.key] && f.parent(old, false)[f.name] == s) {
			continue
		}
		if m.cfg.SecretBox == nil {
			return ErrPluginNoSecrets
		}
		ct, nonce, err := m.cfg.SecretBox.SealString(s)
		if err != nil {
			return err
		}
		if err := m.platformStore().SetPluginSecret(ctx, inst.info.Name, f.key, ct, nonce, m.cfg.SecretBox.KeyVersion()); err != nil {
			return err
		}
	}
	return nil
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// stable audit output; sort.Strings is not worth another import here.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
