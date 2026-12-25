package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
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
	cfg := newConfigState(nil)
	raw, legacy, err := m.readConfig(ctx, name, schema, snapshot)
	if err != nil {
		// A partially read configuration cannot distinguish an absent
		// secret from one that has yet to be read. Keep the form read-only.
		cfg.readErr = err
		return schema, cfg, err
	}
	cfg.importSecrets = legacy
	values, err := schema.Normalize(raw)
	if err != nil {
		// An unrelated invalid public setting must not erase the valid
		// secrets needed by the repair form. Never expose arbitrary raw
		// configuration (it may contain unknown fields).
		for _, f := range schema.secrets {
			if v, ok := f.parent(raw, false)[f.name].(string); ok {
				f.parent(cfg.values, true)[f.name] = v
			}
		}
		return schema, cfg, err
	}
	cfg.values = values
	return schema, cfg, nil
}

// Read every secret before returning a writable snapshot. Only the SQL
// configuration may supply a legacy plaintext. A rollback receipt or an
// upgrade projection can never override or create a secret.
func (m *Manager) readConfig(ctx context.Context, name string, schema *ConfigSchema, snapshot []byte) (map[string]any, map[string]string, error) {
	st := m.platformStore()
	if st == nil {
		return map[string]any{}, nil, nil
	}
	data := snapshot
	if data == nil {
		var err error
		data, _, err = st.GetPluginConfig(ctx, name)
		if err != nil {
			return nil, nil, err
		}
	}
	raw, err := decodePublicConfig(data)
	if err != nil {
		return nil, nil, err
	}
	legacy := make(map[string]string)
	for _, f := range schema.secrets {
		obj := f.parent(raw, false)
		previous := obj[f.name]
		delete(obj, f.name)
		ct, nonce, _, ok, err := st.GetPluginSecret(ctx, name, f.key)
		if err != nil {
			return nil, nil, err
		}
		if !ok && (snapshot != nil || previous == nil || previous == "") {
			continue
		}
		if m.cfg.SecretBox == nil {
			return nil, nil, ErrPluginNoSecrets
		}
		if !ok {
			s, valid := previous.(string)
			if !valid {
				return nil, nil, &ConfigError{Path: f.name, Message: "invalid legacy secret"}
			}
			obj[f.name] = s
			legacy[f.key] = s
			continue
		}
		plain, err := m.cfg.SecretBox.OpenString(ct, nonce)
		if err != nil {
			return nil, nil, fmt.Errorf("secret %s: %w", f.key, err)
		}
		if obj := f.parent(raw, true); obj != nil {
			obj[f.name] = plain
		}
	}
	return raw, legacy, nil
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
	if inst.config.readErr != nil {
		return nil, inst.config.readErr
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
		prior, stored := f.parent(old, false)[f.name]
		if (present || stored) && m.cfg.SecretBox == nil {
			return nil, ErrPluginNoSecrets
		}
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
		if stored {
			if parent := f.parent(input, true); parent != nil {
				parent[f.name] = prior
			}
		}
	}
	normalized, err := schema.Normalize(input)
	if err != nil {
		return nil, err
	}
	// An empty string is an explicit deletion. Omitted or masked fields
	// only need writing if they are still awaiting migration from JSON.
	changes := make(map[string]string)
	for _, f := range schema.secrets {
		if f.parent(values, false)[f.name] == "" {
			changes[f.key] = ""
		} else if v, ok := f.parent(normalized, false)[f.name].(string); ok {
			if _, pending := inst.config.importSecrets[f.key]; pending || f.parent(old, false)[f.name] != v {
				changes[f.key] = v
			}
		}
	}
	if err := m.saveConfig(ctx, name, schema, normalized, changes); err != nil {
		return nil, err
	}
	inst.config.importSecrets = nil
	inst.config.replace(normalized)
	m.audit(ctx, "plugin_config_update", map[string]any{"plugin": name, "keys": slices.Sorted(maps.Keys(values))})
	return m.PluginConfig(name)
}

// The change owner serializes this with SavePluginConfig. Preserve the
// durable public fields even if validation failed before VM startup.
func (m *Manager) flushLegacyConfig(ctx context.Context, name string) error {
	m.mu.RLock()
	inst := m.instances[name]
	m.mu.RUnlock()
	if inst == nil || inst.configSchema == nil {
		// The live tree or its receipt can fail before loadConfig runs.
		// In that case the stored manifest is the only available schema.
		st := m.platformStore()
		if st == nil {
			return nil
		}
		meta, ok, err := st.GetPluginMeta(ctx, name)
		if err != nil || !ok {
			return err
		}
		return m.flushStoredConfig(ctx, name, meta, nil)
	}
	if inst.config.readErr != nil {
		return inst.config.readErr
	}
	if len(inst.config.importSecrets) == 0 {
		return nil
	}
	if err := m.importLegacyConfig(ctx, name, inst.configSchema); err != nil {
		return err
	}
	inst.config.importSecrets = nil
	return nil
}

// A manual change can remove an entire group (or the whole config block)
// before the legacy fields are loaded. Protect the previous schema first.
func (m *Manager) flushStoredConfig(ctx context.Context, name string, meta PluginMetaRecord, incoming *ConfigSpec) error {
	if len(meta.Manifest) == 0 || len(meta.Config) == 0 {
		return nil
	}
	var stored Manifest
	if err := json.Unmarshal(meta.Manifest, &stored); err != nil {
		return err
	}
	if stored.Config == nil {
		return nil
	}
	if incoming != nil && bytes.Equal(stored.Config.Schema, incoming.Schema) {
		return nil
	}
	schema, err := parseConfigSchema(stored.Config.Schema)
	if err != nil {
		return err
	}
	if len(schema.secrets) == 0 {
		return nil
	}
	raw, err := decodePublicConfig(meta.Config)
	if err != nil {
		return err
	}
	var retained map[string]bool
	if incoming != nil {
		next, err := parseConfigSchema(incoming.Schema)
		if err != nil {
			return err
		}
		retained = next.SecretFields()
	}
	for _, f := range schema.secrets {
		if _, exists := f.parent(raw, false)[f.name]; exists && !retained[f.key] {
			return m.importLegacyConfig(ctx, name, schema)
		}
	}
	return nil
}

func (m *Manager) importLegacyConfig(ctx context.Context, name string, schema *ConfigSchema) error {
	values, legacy, err := m.readConfig(ctx, name, schema, nil)
	if err != nil {
		return err
	}
	return m.saveConfig(ctx, name, schema, values, legacy)
}

func (m *Manager) saveConfig(ctx context.Context, name string, schema *ConfigSchema, normalized map[string]any, changes map[string]string) error {
	public := cloneJSON(normalized).(map[string]any)
	schema.stripSecrets(public)
	raw, err := json.Marshal(public)
	if err != nil {
		return err
	}
	return m.withActivation(ctx, func(ctx context.Context) error {
		if err := m.writeSecrets(ctx, name, changes); err != nil {
			return err
		}
		return m.platformStore().SetPluginConfig(ctx, name, raw)
	})
}

func (m *Manager) writeSecrets(ctx context.Context, name string, changes map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(changes)) {
		if m.cfg.SecretBox == nil {
			return ErrPluginNoSecrets
		}
		s := changes[key]
		if s == "" {
			if err := m.platformStore().DeletePluginSecret(ctx, name, key); err != nil {
				return err
			}
			continue
		}
		ct, nonce, err := m.cfg.SecretBox.SealString(s)
		if err != nil {
			return err
		}
		if err := m.platformStore().SetPluginSecret(ctx, name, key, ct, nonce, m.cfg.SecretBox.KeyVersion()); err != nil {
			return err
		}
	}
	return nil
}
