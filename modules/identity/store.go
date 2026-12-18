package identity

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hollis-labs/libs/core/store"
	"github.com/hollis-labs/libs/core/store/migrate"
	libauth "github.com/hollis-labs/libs/security/auth"
)

// The tables are prefixed identity_ and created by numbered migrations
// (migrations/<dialect>/NNNN_*.sql, goose format, through libs core/store
// migrate) under their own version table, so they never mix with the app's own
// migrations. Times are Unix seconds and flags are integers, which both SQLite
// and Postgres store the same way. 0001 is the schema as it was created before
// versioning (CREATE TABLE IF NOT EXISTS), so a database made by an older
// release upgrades in place.
//
//go:embed migrations
var migrationFiles embed.FS

// Migrations is the identity module's schema source (checked for dialect parity
// in tests). Its version table is identity_schema.
var Migrations = migrate.Source{FS: migrationFiles, Root: "migrations", Table: "identity_schema"}

// Errors the HTTP layer maps to responses.
var (
	ErrNotFound     = errors.New("identity: not found")
	ErrConflict     = errors.New("identity: already exists")
	ErrSetupClosed  = errors.New("identity: setup is closed")
	ErrInvalidLogin = errors.New("identity: invalid username or password")
)

type db struct {
	st *store.Store
}

func (d db) q(query string) string { return d.st.Dialect().Rebind(query) }

func (d db) migrate(ctx context.Context) error {
	err := migrate.UpStore(ctx, d.st, Migrations)
	if err != nil {
		// Two processes starting on one new SQLite file race to migrate it and the
		// loser sees a busy or already-applied error; by now the winner is done.
		time.Sleep(200 * time.Millisecond)
		err = migrate.UpStore(ctx, d.st, Migrations)
	}
	if err != nil {
		return fmt.Errorf("identity: schema: %w", err)
	}
	return nil
}

// User is an account.
type User struct {
	ID          string   `json:"id"`
	Username    string   `json:"username"`
	DisplayName string   `json:"display_name"`
	Email       string   `json:"email,omitempty"`
	Scopes      []string `json:"scopes"`
	Role        string   `json:"role,omitempty"` // in the default space; not a column of identity_users
	Disabled    bool     `json:"disabled"`
	// TOTP says two-step sign-in is on; filled in the users listing only.
	TOTP      bool      `json:"totp,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	passwordHash      string
	passwordChangedAt time.Time
}

// Session is one signed-in browser or client.
type Session struct {
	ID         string    `json:"id"`
	UserAgent  string    `json:"user_agent,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
	Current    bool      `json:"current,omitempty"`
	// Method is how it was signed in: password, passkey or setup.
	Method string `json:"method,omitempty"`
}

// Sign-in methods recorded on a session.
const (
	MethodPassword = "password"
	MethodPasskey  = "passkey"
	MethodSetup    = "setup"
)

// Credential is a long-lived API key held by a person's tool or another app.
type Credential struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Scopes     []string  `json:"scopes"`
	Audiences  []string  `json:"audiences,omitempty"`
	CreatedBy  string    `json:"created_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at,omitzero"`
	LastUsedAt time.Time `json:"last_used_at,omitzero"`
	// Replaces is the key this one succeeded by rotation; ReplacedBy is its own successor,
	// set when it was rotated (its ExpiresAt is then the end of the overlap, or unchanged
	// for an overlap of 0).
	Replaces   string `json:"replaces,omitempty"`
	ReplacedBy string `json:"replaced_by,omitempty"`
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromUnix(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(n, 0).UTC()
}

func fields(s string) []string { return strings.Fields(s) }

func newID(prefix string) string { return prefix + randomString(12) }

// randomString is n random bytes, base64url without padding.
func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("identity: no randomness: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Every stored secret (session, API key, pairing code, invite, setup and recovery link,
// recovery code) is kept as libauth.HashKey of the secret: the hex SHA-256, the same
// form libs' static API-key verifier (and Cerberus Outpost's credential file) stores.
// A fast hash is right because the secret is high-entropy random bytes, not a password.

// ---- users ----

const userCols = "id, username, display_name, email, password_hash, scopes, disabled, created_at, updated_at, password_changed_at"

func scanUser(row interface{ Scan(...any) error }) (User, error) {
	var u User
	var scopes string
	var disabled int
	var created, updated, pwChanged int64
	if err := row.Scan(&u.ID, &u.Username, &u.DisplayName, &u.Email, &u.passwordHash, &scopes, &disabled, &created, &updated, &pwChanged); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, ErrNotFound
		}
		return User{}, err
	}
	u.Scopes, u.Disabled = fields(scopes), disabled != 0
	u.CreatedAt, u.UpdatedAt, u.passwordChangedAt = fromUnix(created), fromUnix(updated), fromUnix(pwChanged)
	return u, nil
}

func (d db) userCount(ctx context.Context) (int, error) {
	var n int
	err := d.st.QueryRowContext(ctx, `SELECT COUNT(*) FROM identity_users`).Scan(&n)
	return n, err
}

func (d db) credentialCount(ctx context.Context) (int, error) {
	var n int
	err := d.st.QueryRowContext(ctx, `SELECT COUNT(*) FROM identity_credentials`).Scan(&n)
	return n, err
}

// createFirstUser makes the owner, once: it fails with ErrSetupClosed when any
// user exists, atomically with the insert.
func (d db) createFirstUser(ctx context.Context, u User) error {
	return d.st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM identity_users`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrSetupClosed
		}
		if err := d.insertUser(ctx, tx, u); err != nil {
			return err
		}
		return d.setRole(ctx, tx, u.ID, RoleOwner, u.CreatedAt)
	})
}

// createUser adds an account with a role in the default space ("" for none).
func (d db) createUser(ctx context.Context, u User, role string) error {
	return d.st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		if err := d.insertUser(ctx, tx, u); err != nil {
			return err
		}
		if role == "" {
			return nil
		}
		return d.setRole(ctx, tx, u.ID, role, u.CreatedAt)
	})
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (d db) insertUser(ctx context.Context, tx execer, u User) error {
	_, err := tx.ExecContext(ctx, d.q(`INSERT INTO identity_users (`+userCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)`),
		u.ID, u.Username, u.DisplayName, u.Email, u.passwordHash, strings.Join(u.Scopes, " "), 0,
		unix(u.CreatedAt), unix(u.UpdatedAt), unix(u.passwordChangedAt))
	if err != nil && isUnique(err) {
		return ErrConflict
	}
	return err
}

func isUnique(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "unique") || strings.Contains(m, "duplicate")
}

func (d db) userByID(ctx context.Context, id string) (User, error) {
	return scanUser(d.st.QueryRowContext(ctx, d.q(`SELECT `+userCols+` FROM identity_users WHERE id = ?`), id))
}

func (d db) userByUsername(ctx context.Context, username string) (User, error) {
	return scanUser(d.st.QueryRowContext(ctx, d.q(`SELECT `+userCols+` FROM identity_users WHERE username = ?`), username))
}

func (d db) listUsers(ctx context.Context) ([]User, error) {
	rows, err := d.st.QueryContext(ctx, `SELECT `+userCols+` FROM identity_users ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (d db) updateUser(ctx context.Context, id string, set map[string]any) error {
	if len(set) == 0 {
		return nil
	}
	var cols []string
	var args []any
	for _, c := range []string{"display_name", "email", "scopes", "disabled", "password_hash", "password_changed_at"} {
		if v, ok := set[c]; ok {
			cols = append(cols, c+" = ?")
			args = append(args, v)
		}
	}
	cols = append(cols, "updated_at = ?")
	args = append(args, time.Now().Unix(), id)
	res, err := d.st.ExecContext(ctx, d.q(`UPDATE identity_users SET `+strings.Join(cols, ", ")+` WHERE id = ?`), args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- sessions ----

func (d db) createSession(ctx context.Context, s Session, userID, secret string) error {
	method := s.Method
	if method == "" {
		method = MethodPassword
	}
	_, err := d.st.ExecContext(ctx, d.q(`INSERT INTO identity_sessions (id, user_id, token_hash, created_at, expires_at, last_seen_at, user_agent, method) VALUES (?,?,?,?,?,?,?,?)`),
		s.ID, userID, libauth.HashKey(secret), unix(s.CreatedAt), unix(s.ExpiresAt), unix(s.LastSeenAt), s.UserAgent, method)
	return err
}

// sessionMethod is how a session was signed in ("" when unknown).
func (d db) sessionMethod(ctx context.Context, id string) string {
	var m string
	_ = d.st.QueryRowContext(ctx, d.q(`SELECT method FROM identity_sessions WHERE id = ?`), id).Scan(&m)
	return m
}

// sessionByToken returns the live session and its user for a session secret.
func (d db) sessionByToken(ctx context.Context, secret string, now time.Time) (Session, User, error) {
	var s Session
	var userID string
	var created, expires, seen, revoked int64
	err := d.st.QueryRowContext(ctx, d.q(`SELECT id, user_id, created_at, expires_at, last_seen_at, user_agent, revoked_at FROM identity_sessions WHERE token_hash = ?`), libauth.HashKey(secret)).
		Scan(&s.ID, &userID, &created, &expires, &seen, &s.UserAgent, &revoked)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, User{}, ErrNotFound
		}
		return Session{}, User{}, err
	}
	s.CreatedAt, s.ExpiresAt, s.LastSeenAt = fromUnix(created), fromUnix(expires), fromUnix(seen)
	if revoked != 0 || !now.Before(s.ExpiresAt) {
		return Session{}, User{}, ErrNotFound
	}
	u, err := d.userByID(ctx, userID)
	if err != nil {
		return Session{}, User{}, err
	}
	if u.Disabled {
		return Session{}, User{}, ErrNotFound
	}
	return s, u, nil
}

func (d db) touchSession(ctx context.Context, id string, now time.Time) {
	_, _ = d.st.ExecContext(ctx, d.q(`UPDATE identity_sessions SET last_seen_at = ? WHERE id = ? AND last_seen_at < ?`), now.Unix(), id, now.Unix()-60)
}

func (d db) listSessions(ctx context.Context, userID string, now time.Time) ([]Session, error) {
	rows, err := d.st.QueryContext(ctx, d.q(`SELECT id, created_at, expires_at, last_seen_at, user_agent FROM identity_sessions WHERE user_id = ? AND revoked_at = 0 AND expires_at > ? ORDER BY created_at DESC`), userID, now.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Session
	for rows.Next() {
		var s Session
		var c, e, l int64
		if err := rows.Scan(&s.ID, &c, &e, &l, &s.UserAgent); err != nil {
			return nil, err
		}
		s.CreatedAt, s.ExpiresAt, s.LastSeenAt = fromUnix(c), fromUnix(e), fromUnix(l)
		out = append(out, s)
	}
	return out, rows.Err()
}

// revokeSession revokes one session of userID (any user's when userID is "").
func (d db) revokeSession(ctx context.Context, id, userID string, now time.Time) error {
	q, args := `UPDATE identity_sessions SET revoked_at = ? WHERE id = ? AND revoked_at = 0`, []any{now.Unix(), id}
	if userID != "" {
		q += ` AND user_id = ?`
		args = append(args, userID)
	}
	res, err := d.st.ExecContext(ctx, d.q(q), args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// revokeSessionsExcept revokes every session of the user but keep ("" keeps none).
func (d db) revokeSessionsExcept(ctx context.Context, userID, keep string, now time.Time) error {
	_, err := d.st.ExecContext(ctx, d.q(`UPDATE identity_sessions SET revoked_at = ? WHERE user_id = ? AND revoked_at = 0 AND id <> ?`), now.Unix(), userID, keep)
	return err
}

// ---- credentials ----

func (d db) createCredential(ctx context.Context, c Credential, secret string) error {
	return d.insertCredential(ctx, d.st, c, libauth.HashKey(secret))
}

// insertCredential stores c with the hash of its secret (libauth.HashKey).
func (d db) insertCredential(ctx context.Context, tx execer, c Credential, hash string) error {
	_, err := tx.ExecContext(ctx, d.q(`INSERT INTO identity_credentials (id, name, token_hash, scopes, audiences, created_by, created_at, expires_at, replaces) VALUES (?,?,?,?,?,?,?,?,?)`),
		c.ID, c.Name, hash, strings.Join(c.Scopes, " "), strings.Join(c.Audiences, " "), c.CreatedBy, unix(c.CreatedAt), unix(c.ExpiresAt), c.Replaces)
	return err
}

func scanCredential(row interface{ Scan(...any) error }) (Credential, int64, error) {
	var c Credential
	var scopes, aud string
	var created, expires, revoked, used int64
	if err := row.Scan(&c.ID, &c.Name, &scopes, &aud, &c.CreatedBy, &created, &expires, &revoked, &used, &c.Replaces, &c.ReplacedBy); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Credential{}, 0, ErrNotFound
		}
		return Credential{}, 0, err
	}
	c.Scopes, c.Audiences = fields(scopes), fields(aud)
	c.CreatedAt, c.ExpiresAt, c.LastUsedAt = fromUnix(created), fromUnix(expires), fromUnix(used)
	return c, revoked, nil
}

const credCols = "id, name, scopes, audiences, created_by, created_at, expires_at, revoked_at, last_used_at, replaces, replaced_by"

func (d db) credentialByToken(ctx context.Context, secret string, now time.Time) (Credential, error) {
	c, revoked, err := scanCredential(d.st.QueryRowContext(ctx, d.q(`SELECT `+credCols+` FROM identity_credentials WHERE token_hash = ?`), libauth.HashKey(secret)))
	if err != nil {
		return Credential{}, err
	}
	if revoked != 0 || (!c.ExpiresAt.IsZero() && !now.Before(c.ExpiresAt)) {
		return Credential{}, ErrNotFound
	}
	_, _ = d.st.ExecContext(ctx, d.q(`UPDATE identity_credentials SET last_used_at = ? WHERE id = ? AND last_used_at < ?`), now.Unix(), c.ID, now.Unix()-60)
	return c, nil
}

func (d db) listCredentials(ctx context.Context) ([]Credential, error) {
	rows, err := d.st.QueryContext(ctx, `SELECT `+credCols+` FROM identity_credentials WHERE revoked_at = 0 ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Credential
	for rows.Next() {
		c, _, err := scanCredential(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// revokeCredential revokes the key and returns it as it was, with changed false when it was
// already revoked (nothing to do) and ErrNotFound when there is no such key.
func (d db) revokeCredential(ctx context.Context, id string, now time.Time) (Credential, bool, error) {
	res, err := d.st.ExecContext(ctx, d.q(`UPDATE identity_credentials SET revoked_at = ? WHERE id = ? AND revoked_at = 0`), now.Unix(), id)
	if err != nil {
		return Credential{}, false, err
	}
	n, _ := res.RowsAffected()
	c, _, err := scanCredential(d.st.QueryRowContext(ctx, d.q(`SELECT `+credCols+` FROM identity_credentials WHERE id = ?`), id))
	if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return Credential{}, false, ErrNotFound
	}
	return c, n > 0, err
}

// credentialByID is the key with id, revoked or not (revokedAt 0 when live).
func (d db) credentialByID(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, id string) (Credential, int64, error) {
	return scanCredential(q.QueryRowContext(ctx, d.q(`SELECT `+credCols+` FROM identity_credentials WHERE id = ?`), id))
}

// keyLive reports whether the key with id may still be used at now: found is false when
// there is no such row; live is false when it is revoked or past its expiry (which, for a
// rotated key, is the end of its overlap). One primary-key lookup.
func (d db) keyLive(ctx context.Context, id string, now time.Time) (found, live bool, err error) {
	var expires, revoked int64
	err = d.st.QueryRowContext(ctx, d.q(`SELECT expires_at, revoked_at FROM identity_credentials WHERE id = ?`), id).Scan(&expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, revoked == 0 && (expires == 0 || now.Unix() < expires), nil
}

// ErrKeyNotLive is returned when rotating a key that is revoked, expired or already rotated.
var ErrKeyNotLive = errors.New("identity: the key is revoked, expired or already rotated")

// rotateCredential, in one transaction, checks that the key with id is live and not yet
// rotated, stores the successor mint returns (with Replaces set to id), and marks the
// predecessor replaced, ending it at until (zero keeps its expiry). It returns the
// predecessor as it now is, the successor and the successor's secret.
func (d db) rotateCredential(ctx context.Context, id string, now, until time.Time, mint func(Credential) (Credential, string)) (Credential, Credential, string, error) {
	var pred, succ Credential
	var key string
	err := d.st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		p, revoked, err := d.credentialByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if revoked != 0 || p.ReplacedBy != "" || (!p.ExpiresAt.IsZero() && !now.Before(p.ExpiresAt)) {
			return ErrKeyNotLive
		}
		c, secret := mint(p)
		c.Replaces = p.ID
		if err := d.insertCredential(ctx, tx, c, libauth.HashKey(secret)); err != nil {
			return err
		}
		end := p.ExpiresAt
		if !until.IsZero() && (end.IsZero() || until.Before(end)) {
			end = until
		}
		res, err := tx.ExecContext(ctx, d.q(`UPDATE identity_credentials SET replaced_by = ?, expires_at = ? WHERE id = ? AND revoked_at = 0 AND replaced_by = ''`), c.ID, unix(end), p.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrKeyNotLive
		}
		p.ReplacedBy, p.ExpiresAt = c.ID, end
		pred, succ, key = p, c, secret
		return nil
	})
	return pred, succ, key, err
}

// retireRotated marks revoked the rotated keys whose overlap ended by now (revoked_at is
// the end of the overlap) and returns them as they were, so each is reported once.
func (d db) retireRotated(ctx context.Context, now time.Time) ([]Credential, error) {
	rows, err := d.st.QueryContext(ctx, d.q(`SELECT `+credCols+` FROM identity_credentials WHERE replaced_by <> '' AND revoked_at = 0 AND expires_at <> 0 AND expires_at <= ?`), now.Unix())
	if err != nil {
		return nil, err
	}
	var due []Credential
	for rows.Next() {
		c, _, err := scanCredential(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		due = append(due, c)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var out []Credential
	for _, c := range due {
		res, err := d.st.ExecContext(ctx, d.q(`UPDATE identity_credentials SET revoked_at = ? WHERE id = ? AND revoked_at = 0`), unix(c.ExpiresAt), c.ID)
		if err != nil {
			return out, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			out = append(out, c)
		}
	}
	return out, nil
}

// importCredential stores c under an existing hash unless a key with c.ID exists
// (created false: nothing changed).
func (d db) importCredential(ctx context.Context, c Credential, hash string) (created bool, err error) {
	err = d.st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, d.q(`SELECT COUNT(*) FROM identity_credentials WHERE id = ?`), c.ID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		if err := d.insertCredential(ctx, tx, c, hash); err != nil {
			if isUnique(err) {
				return ErrConflict
			}
			return err
		}
		created = true
		return nil
	})
	return created, err
}

// ---- pairing ----

type pairingCode struct {
	ID        string
	Name      string
	Scopes    []string
	Audiences []string
	KeyTTL    time.Duration
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time
}

func (d db) createPairingCode(ctx context.Context, p pairingCode, secret string) error {
	_, err := d.st.ExecContext(ctx, d.q(`INSERT INTO identity_pairing_codes (id, code_hash, name, scopes, audiences, key_ttl_seconds, created_by, created_at, expires_at) VALUES (?,?,?,?,?,?,?,?,?)`),
		p.ID, libauth.HashKey(secret), p.Name, strings.Join(p.Scopes, " "), strings.Join(p.Audiences, " "), int64(p.KeyTTL/time.Second), p.CreatedBy, unix(p.CreatedAt), unix(p.ExpiresAt))
	return err
}

// redeemPairingCode spends a code once and, in the same transaction, creates
// the credential it grants.
func (d db) redeemPairingCode(ctx context.Context, secret string, expected []string, now time.Time, mint func(pairingCode) (Credential, string)) (Credential, string, error) {
	var out Credential
	var key string
	err := d.st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var p pairingCode
		var scopes, aud string
		var ttl, created, expires, used int64
		err := tx.QueryRowContext(ctx, d.q(`SELECT id, name, scopes, audiences, key_ttl_seconds, created_by, created_at, expires_at, used_at FROM identity_pairing_codes WHERE code_hash = ?`), libauth.HashKey(secret)).
			Scan(&p.ID, &p.Name, &scopes, &aud, &ttl, &p.CreatedBy, &created, &expires, &used)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if used != 0 || !now.Before(fromUnix(expires)) {
			return ErrNotFound
		}
		p.Scopes, p.Audiences, p.KeyTTL = fields(scopes), fields(aud), time.Duration(ttl)*time.Second
		// A consumer can decline an unexpected key without consuming its
		// one-time code. Never use the requested scopes as a source of grants.
		if expected != nil {
			got, want := slices.Clone(p.Scopes), slices.Clone(expected)
			slices.Sort(got)
			slices.Sort(want)
			if len(want) == 0 || !slices.Equal(got, want) || len(slices.Compact(want)) != len(expected) {
				return ErrNotFound
			}
		}
		res, err := tx.ExecContext(ctx, d.q(`UPDATE identity_pairing_codes SET used_at = ? WHERE id = ? AND used_at = 0`), now.Unix(), p.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		c, secretKey := mint(p)
		if err := d.insertCredential(ctx, tx, c, libauth.HashKey(secretKey)); err != nil {
			return err
		}
		out, key = c, secretKey
		return nil
	})
	return out, key, err
}
