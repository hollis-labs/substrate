package identity

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	libauth "github.com/hollis-labs/libs/security/auth"
)

// Importing hashed keys: the rows of a libs static API-key list (Cerberus Outpost's
// credentials file is one: a JSON array of libauth.APIKey) become API keys here under the
// same hash, so nobody is reissued anything. The holder of an Outpost token T sends
// "key_"+T to this app; Verify strips the prefix and looks up libauth.HashKey(T), which is
// the Hash the file already holds.

// importIDRe is what an imported key id may look like: it becomes the key's id, its
// principal "key:<id>" and a path segment of DELETE /api/identity/keys/{id}.
var importIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,119}$`)

// ImportResult says what ImportHashedKeys did: Imported are the new keys, Skipped the ids
// that already existed here (left exactly as they were).
type ImportResult struct {
	Imported []Credential `json:"imported"`
	Skipped  []string     `json:"skipped"`
}

// ImportHashedKeys stores each libauth.APIKey as an API key with the same hash, so the
// original token keeps working as "key_"+token. The key's id is APIKey.ID, its name
// Display (else ID), its scopes scopeOverride when given (else APIKey.Scopes), its expiry
// APIKey.ExpiresAt, and createdBy is recorded as its maker (default LocalOperator; a
// "user:<id>" maker binds the key to that person, see boundByCreator). Kind is not kept:
// every key is a service principal here.
//
// It is idempotent by id: a key whose id already exists (live, rotated or revoked) is
// skipped and left unchanged, so a second run imports nothing and a revoked import stays
// revoked. Every row is checked before anything is stored; an invalid row fails the whole
// call. A hash that is already stored under another id is ErrConflict for that row (rows
// before it stay imported; run it again after fixing the file). KeyCreated is reported for
// each imported key. It needs an owner (ErrNoOwner), as CreateKey does, and like it checks
// no scope: the caller already holds the database.
func (s *Service) ImportHashedKeys(ctx context.Context, keys []libauth.APIKey, createdBy string, scopeOverride []string) (ImportResult, error) {
	res := ImportResult{Imported: []Credential{}, Skipped: []string{}}
	for _, sc := range scopeOverride {
		if sc == "" || strings.ContainsAny(sc, " \t\r\n") {
			return res, fmt.Errorf("scope %q is not valid", sc)
		}
	}
	by := strings.TrimSpace(createdBy)
	if by == "" {
		by = LocalOperator
	}
	now := s.now().UTC().Truncate(time.Second)
	type row struct {
		c    Credential
		hash string
	}
	rows := make([]row, 0, len(keys))
	seen := map[string]bool{}
	for i, k := range keys {
		c, hash, err := importRow(k, by, scopeOverride, now)
		if err != nil {
			return res, fmt.Errorf("key %d (%q): %w", i, k.ID, err)
		}
		if seen[c.ID] || seen["hash:"+hash] {
			return res, fmt.Errorf("key %d (%q): the id or hash appears twice in the input", i, k.ID)
		}
		seen[c.ID], seen["hash:"+hash] = true, true
		rows = append(rows, row{c, hash})
	}
	if ok, err := s.OwnerExists(ctx); err != nil {
		return res, err
	} else if !ok {
		return res, ErrNoOwner
	}
	for _, r := range rows {
		created, err := s.db.importCredential(ctx, r.c, r.hash)
		if err != nil {
			return res, fmt.Errorf("key %q: %w", r.c.ID, err)
		}
		if !created {
			res.Skipped = append(res.Skipped, r.c.ID)
			continue
		}
		res.Imported = append(res.Imported, r.c)
		s.emitKey(KeyCreated, r.c, firstNonEmptyStr(actor(ctx), by))
	}
	return res, nil
}

func importRow(k libauth.APIKey, by string, scopeOverride []string, now time.Time) (Credential, string, error) {
	id := strings.TrimSpace(k.ID)
	if !importIDRe.MatchString(id) {
		return Credential{}, "", errors.New("the id must be 1 to 120 letters, digits, dot, dash or underscore")
	}
	hash := strings.ToLower(strings.TrimSpace(k.Hash))
	if b, err := hex.DecodeString(hash); err != nil || len(b) != 32 {
		return Credential{}, "", errors.New("the hash must be the hex SHA-256 of the key (libauth.HashKey)")
	}
	scopes := slices.Clone(scopeOverride)
	if len(scopes) == 0 {
		scopes = slices.Clone(k.Scopes)
	}
	if len(scopes) == 0 {
		return Credential{}, "", errors.New("a key needs at least one scope (give --scopes to set them)")
	}
	for _, sc := range scopes {
		if sc == "" || strings.ContainsAny(sc, " \t\r\n") {
			return Credential{}, "", fmt.Errorf("scope %q is not valid", sc)
		}
	}
	name := strings.TrimSpace(k.Display)
	if name == "" {
		name = id
	}
	if len(name) > 120 {
		name = name[:120]
	}
	c := Credential{ID: id, Name: name, Scopes: scopes, CreatedBy: by, CreatedAt: now}
	if !k.ExpiresAt.IsZero() {
		c.ExpiresAt = k.ExpiresAt.UTC()
	}
	return c, hash, nil
}

// readAPIKeyFile reads a JSON array of libauth.APIKey (an Outpost credentials file).
func readAPIKeyFile(path string) ([]libauth.APIKey, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the operator names the file on the command line
	if err != nil {
		return nil, err
	}
	var keys []libauth.APIKey
	if err := json.Unmarshal(b, &keys); err != nil {
		return nil, fmt.Errorf("%s is not a JSON array of API keys: %w", path, err)
	}
	return keys, nil
}
