// Package connections manages an app's outbound service connections.
package connections

import (
	"context"
	"embed"
	"encoding/json"
	"errors"

	"github.com/hollis-labs/libs/core/store"
	"github.com/hollis-labs/libs/core/store/migrate"
)

//go:embed migrations
var migrations embed.FS

var errTargetChanged = errors.New("connections: target changed")

// A target stores a secret reference only. The rotating credential belongs to
// the secrets backend and is never serialized into the target record.
type target struct {
	Name, ManifestURL, Audience   string
	Scopes                        []string
	Status, ParentRef, GrantID    string
	LastMint, ExpiresAt, Revision int64
}

type targetStore struct{ db *store.Store }

func openTargets(ctx context.Context, db *store.Store) (targetStore, error) {
	err := migrate.UpStore(ctx, db, migrate.Source{FS: migrations, Root: "migrations", Table: "connections_schema"})
	return targetStore{db}, err
}

// save inserts at revision zero, otherwise replaces exactly the version read.
// This prevents a stale enrollment or mint from overwriting a disconnect.
func (s targetStore) save(ctx context.Context, t target) error {
	if t.Name == "" || t.ManifestURL == "" || t.Audience == "" || t.Status == "" {
		return errors.New("connections: incomplete target")
	}
	scopes, err := json.Marshal(t.Scopes)
	if err != nil {
		return err
	}
	fields := []any{t.ManifestURL, t.Audience, string(scopes), t.Status, t.ParentRef, t.GrantID, t.LastMint, t.ExpiresAt, t.Name}
	query := `INSERT INTO connections_targets (manifest_url,audience,scopes,status,parent_ref,grant_id,last_mint,expires_at,name,revision) VALUES (?,?,?,?,?,?,?,?,?,1) ON CONFLICT(name) DO NOTHING`
	if t.Revision != 0 {
		query = `UPDATE connections_targets SET manifest_url=?, audience=?, scopes=?, status=?, parent_ref=?, grant_id=?, last_mint=?, expires_at=?, revision=revision+1 WHERE name=? AND revision=?`
		fields = append(fields, t.Revision)
	}
	res, err := s.db.ExecContext(ctx, s.db.Dialect().Rebind(query), fields...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errTargetChanged
	}
	return nil
}

func (s targetStore) list(ctx context.Context) ([]target, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, manifest_url, audience, scopes, status, parent_ref, grant_id, last_mint, expires_at, revision FROM connections_targets ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []target{}
	for rows.Next() {
		var t target
		var scopes string
		if err := rows.Scan(&t.Name, &t.ManifestURL, &t.Audience, &scopes, &t.Status, &t.ParentRef, &t.GrantID, &t.LastMint, &t.ExpiresAt, &t.Revision); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(scopes), &t.Scopes); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
