package store

import "context"

type InstallTxRecord struct {
	ID          string
	Plugin      string
	Kind        string
	FromVersion string
	ToVersion   string
	Source      string
	State       string
	Error       string
	ActorUID    int64
}

func (m *Mysql) CreateInstallTx(ctx context.Context, tx InstallTxRecord) error {
	_, err := m.db.ExecContext(ctx,
		`INSERT INTO plugin_install_tx (id, plugin, kind, from_version, to_version, source, state, error, actor_uid)
		 VALUES (?,?,?,?,?,?,?,?,?)`,
		tx.ID, tx.Plugin, tx.Kind, nullableStr(tx.FromVersion), nullableStr(tx.ToVersion),
		tx.Source, tx.State, nullableStr(tx.Error), tx.ActorUID)
	return err
}

func (m *Mysql) UpdateInstallTx(ctx context.Context, id, state, errText string) error {
	res, err := m.db.Statements(ctx).ExecContext(ctx,
		`UPDATE plugin_install_tx SET state=?, error=?, updated_at=? WHERE id=?`,
		state, nullableStr(errText), m.now().UTC(), id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// A locking read on a fresh transaction waits for an in-flight COMMIT to
// settle even when the client lost the original connection.
func (m *Mysql) InstallTxState(ctx context.Context, id string) (string, error) {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var state string
	err = tx.QueryRowContext(ctx, "SELECT state FROM plugin_install_tx WHERE id=?"+tx.Engine().LockSQL(), id).Scan(&state)
	return state, err
}
