package identity_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	libauth "github.com/hollis-labs/libs/security/auth"

	"github.com/hollis-labs/substrate/modules/identity"
)

// clocked starts an app whose identity clock the test moves with the returned function.
func clocked(t *testing.T) (*app, func(time.Duration)) {
	a := start(t, "enforce", "")
	var off atomic.Int64
	a.svc.SetClockForTest(func() time.Time { return time.Now().Add(time.Duration(off.Load())) })
	return a, func(d time.Duration) { off.Add(int64(d)) }
}

func outpostToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

type keyLog struct {
	mu sync.Mutex
	ev []identity.KeyEvent
}

func watch(a *app) *keyLog {
	l := &keyLog{}
	stop := a.svc.WatchKeys(func(e identity.KeyEvent) { l.mu.Lock(); l.ev = append(l.ev, e); l.mu.Unlock() })
	a.t.Cleanup(stop)
	return l
}

func (l *keyLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, e := range l.ev {
		out = append(out, e.Action+" "+e.Key.ID)
	}
	l.ev = nil
	return out
}

// The stored hash is libs auth.HashKey of the secret, byte for byte the hex SHA-256 the
// module stored before it used the shared function: existing rows need no migration.
func TestStoredKeyHashIsTheLibsHash(t *testing.T) {
	a := start(t, "enforce", "")
	a.owner()
	key, c, err := a.svc.CreateKey(t.Context(), identity.KeyInput{Name: "tool", Scopes: []string{"demo.read"}})
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := a.svc.DBForTest().QueryRow(`SELECT token_hash FROM identity_credentials WHERE id = ?`, c.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	secret := strings.TrimPrefix(key, "key_")
	sum := sha256.Sum256([]byte(secret))
	if stored != hex.EncodeToString(sum[:]) || stored != libauth.HashKey(secret) {
		t.Fatalf("stored hash %q is not the hex SHA-256 of the secret", stored)
	}
}

func TestRotateWithNoOverlapKeepsTheOldKeyUntilRevoked(t *testing.T) {
	a, advance := clocked(t)
	a.owner()
	log := watch(a)
	old, c, err := a.svc.CreateKey(t.Context(), identity.KeyInput{Name: "svc", Scopes: []string{"demo.admin"}, Audiences: []string{"other"}, TTL: 48 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	neu, n, err := a.svc.RotateKey(t.Context(), c.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n.Name != c.Name || n.CreatedBy != c.CreatedBy || n.Replaces != c.ID || strings.Join(n.Scopes, " ") != "demo.admin" ||
		strings.Join(n.Audiences, " ") != "other" || n.ExpiresAt.Sub(n.CreatedAt) != 48*time.Hour {
		t.Fatalf("successor %+v of %+v", n, c)
	}
	if got := log.take(); len(got) != 2 || got[1] != "created "+n.ID {
		t.Fatalf("events %v", got)
	}
	advance(24 * time.Hour)
	code(t, a.do("GET", "/api/identity/users", nil, bearer(old)), 200)
	code(t, a.do("GET", "/api/identity/users", nil, bearer(neu)), 200)
	if err := a.svc.RetireRotatedForTest(t.Context()); err != nil || len(log.take()) != 0 {
		t.Fatalf("an overlap of 0 must not end the old key: %v", err)
	}
	// A second rotation of the same key is refused; the successor may be rotated.
	if _, _, err := a.svc.RotateKey(t.Context(), c.ID, 0); !errors.Is(err, identity.ErrKeyNotLive) {
		t.Fatalf("rotate twice: %v", err)
	}
	if err := a.svc.RevokeKey(t.Context(), c.ID); err != nil {
		t.Fatal(err)
	}
	if got := log.take(); len(got) != 1 || got[0] != "revoked "+c.ID {
		t.Fatalf("events %v", got)
	}
	code(t, a.do("GET", "/api/identity/users", nil, bearer(old)), 401)
	code(t, a.do("GET", "/api/identity/users", nil, bearer(neu)), 200)
	if _, _, err := a.svc.RotateKey(t.Context(), c.ID, time.Minute); !errors.Is(err, identity.ErrKeyNotLive) {
		t.Fatalf("rotate a revoked key: %v", err)
	}
	if _, _, err := a.svc.RotateKey(t.Context(), "k_none", time.Minute); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("rotate an unknown key: %v", err)
	}
	if _, _, err := a.svc.RotateKey(t.Context(), n.ID, -time.Minute); err == nil {
		t.Fatal("a negative overlap was accepted")
	}
}

func TestRotatedKeyIsReportedRevokedAfterItsOverlap(t *testing.T) {
	a, advance := clocked(t)
	own := cookie(a.owner())
	log := watch(a)
	var made struct {
		Key        string              `json:"key"`
		Credential identity.Credential `json:"credential"`
	}
	a.do("POST", "/api/identity/keys", map[string]any{"name": "agent", "scopes": []string{"demo.read"}}, own).json(&made)
	var rot struct {
		Key        string              `json:"key"`
		Credential identity.Credential `json:"credential"`
		Replaced   identity.Credential `json:"replaced"`
	}
	w := a.do("POST", "/api/identity/keys/"+made.Credential.ID+"/rotate", map[string]int{"overlap_minutes": 5}, own)
	code(t, w, 201)
	w.json(&rot)
	if rot.Replaced.ExpiresAt.IsZero() || rot.Replaced.ReplacedBy != rot.Credential.ID {
		t.Fatalf("replaced %+v", rot.Replaced)
	}
	code(t, a.do("POST", "/api/identity/keys/"+made.Credential.ID+"/rotate", map[string]int{"overlap_minutes": -1}, own), 400)
	code(t, a.do("POST", "/api/identity/keys/"+made.Credential.ID+"/rotate", map[string]any{"overlap": 1}, own), 400)
	// The rotate route takes the admin scope, like the other key routes.
	code(t, a.do("POST", "/api/identity/keys/"+rot.Credential.ID+"/rotate", nil, bearer(rot.Key)), 403)
	_ = log.take()
	if err := a.svc.RetireRotatedForTest(t.Context()); err != nil || len(log.take()) != 0 {
		t.Fatalf("retired inside the overlap: %v", err)
	}
	advance(6 * time.Minute)
	code(t, a.do("GET", "/api/me", nil, bearer(made.Key)), 401) // verification does not wait for the sweep
	if err := a.svc.RetireRotatedForTest(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := log.take(); len(got) != 1 || got[0] != "revoked "+made.Credential.ID {
		t.Fatalf("events at the end of the overlap %v", got)
	}
	if err := a.svc.RetireRotatedForTest(t.Context()); err != nil || len(log.take()) != 0 {
		t.Fatalf("reported twice: %v", err)
	}
	keys, _ := a.svc.ListKeys(t.Context())
	if len(keys) != 1 || keys[0].ID != rot.Credential.ID || keys[0].Replaces != made.Credential.ID {
		t.Fatalf("keys after the overlap %+v", keys)
	}
	// Revoking it now is not an error and reports nothing more.
	if err := a.svc.RevokeKey(t.Context(), made.Credential.ID); err != nil || len(log.take()) != 0 {
		t.Fatalf("revoke after retire: %v", err)
	}
}

func TestMyKeysRotate(t *testing.T) {
	a := start(t, "enforce", "")
	own := cookie(a.owner())
	code(t, a.do("POST", "/api/identity/users", map[string]any{"username": "sam", "password": password, "role": "member"}, own), 201)
	w := a.login("sam", password)
	code(t, w, 200)
	sam := cookie(w.cookie("demo_session"))
	type made struct {
		Key        string              `json:"key"`
		Credential identity.Credential `json:"credential"`
		Replaced   identity.Credential `json:"replaced"`
	}
	var mine, owners made
	a.do("POST", "/api/identity/me/keys", map[string]any{"name": "laptop", "scopes": []string{"demo.read"}, "ttl_hours": 24}, sam).json(&mine)
	a.do("POST", "/api/identity/me/keys", map[string]any{"name": "owner tool", "scopes": []string{"demo.read"}}, own).json(&owners)

	code(t, a.do("POST", "/api/identity/me/keys/"+owners.Credential.ID+"/rotate", nil, sam), 404) // not Sam's
	code(t, a.do("POST", "/api/identity/me/keys/k_none/rotate", nil, sam), 404)
	code(t, a.do("POST", "/api/identity/me/keys/"+mine.Credential.ID+"/rotate", nil, bearer(mine.Key)), 403) // a key cannot rotate keys
	code(t, a.do("POST", "/api/identity/keys/"+mine.Credential.ID+"/rotate", nil, sam), 403)                 // the admin route needs the admin scope

	var rot made
	w = a.do("POST", "/api/identity/me/keys/"+mine.Credential.ID+"/rotate", map[string]int{"overlap_minutes": 30}, sam)
	code(t, w, 201)
	w.json(&rot)
	if rot.Credential.CreatedBy != mine.Credential.CreatedBy || rot.Credential.Replaces != mine.Credential.ID || rot.Key == "" {
		t.Fatalf("rotated %+v", rot)
	}
	code(t, a.do("GET", "/api/me", nil, bearer(mine.Key)), 200)
	code(t, a.do("GET", "/api/me", nil, bearer(rot.Key)), 200)
	code(t, a.do("POST", "/api/identity/me/keys/"+mine.Credential.ID+"/rotate", nil, sam), 409) // already rotated
	var list struct {
		Keys []identity.Credential `json:"keys"`
	}
	a.do("GET", "/api/identity/me/keys", nil, sam).json(&list)
	if len(list.Keys) != 2 {
		t.Fatalf("sam's keys during the overlap %+v", list.Keys)
	}
}

// Creator continuity, as it stands (boundByCreator, unchanged): a key a person made, or its
// rotated successor, verifies only while that person is enabled; keys made offline
// (LocalOperator), by a module or service, or imported keep verifying whoever is disabled.
func TestKeyCreatorContinuity(t *testing.T) {
	a := start(t, "enforce", "")
	own := cookie(a.owner())
	w := a.do("POST", "/api/identity/users", map[string]any{"username": "sam", "password": password, "role": "admin"}, own)
	code(t, w, 201)
	var sam struct {
		ID string `json:"id"`
	}
	w.json(&sam)
	w = a.login("sam", password)
	samc := cookie(w.cookie("demo_session"))
	var self, admin, rotated struct {
		Key        string              `json:"key"`
		Credential identity.Credential `json:"credential"`
	}
	a.do("POST", "/api/identity/me/keys", map[string]any{"name": "self", "scopes": []string{"demo.read"}}, samc).json(&self)
	a.do("POST", "/api/identity/keys", map[string]any{"name": "admin-made", "scopes": []string{"demo.read"}}, samc).json(&admin)
	a.do("POST", "/api/identity/me/keys/"+self.Credential.ID+"/rotate", map[string]int{"overlap_minutes": 60}, samc).json(&rotated)
	local, _, err := a.svc.CreateKey(t.Context(), identity.KeyInput{Name: "offline", Scopes: []string{"demo.read"}})
	if err != nil {
		t.Fatal(err)
	}
	service, _, err := a.svc.CreateKey(t.Context(), identity.KeyInput{Name: "module", Scopes: []string{"demo.read"}, CreatedBy: "service:scheduler"})
	if err != nil {
		t.Fatal(err)
	}
	tok := outpostToken(t)
	if _, err := a.svc.ImportHashedKeys(t.Context(), []libauth.APIKey{{Hash: libauth.HashKey(tok), ID: "ctl-1", Scopes: []string{"demo.read"}}}, "", nil); err != nil {
		t.Fatal(err)
	}
	all := map[string]string{"self": self.Key, "admin": admin.Key, "rotated": rotated.Key, "local": local, "service": service, "imported": "key_" + tok}
	for n, k := range all {
		if p, err := a.svc.Verify(t.Context(), k); err != nil {
			t.Fatalf("%s before: %v", n, err)
		} else if (n == "self" || n == "admin" || n == "rotated") != (p.Parent == "user:"+sam.ID) {
			t.Fatalf("%s parent %q", n, p.Parent)
		}
	}
	code(t, a.do("PUT", "/api/identity/users/"+sam.ID, map[string]any{"disabled": true}, own), 200)
	for n, k := range all {
		_, err := a.svc.Verify(t.Context(), k)
		bound := n == "self" || n == "admin" || n == "rotated"
		if bound != (err != nil) {
			t.Fatalf("%s after the maker is disabled: %v (bound to the maker: %v)", n, err, bound)
		}
	}
}

func TestImportHashedKeys(t *testing.T) {
	a := start(t, "enforce", "")
	ctx := t.Context()
	tok := outpostToken(t)
	good := libauth.APIKey{Hash: libauth.HashKey(tok), ID: "ctl-a", Display: "Controller A", Scopes: []string{"demo.read"}}
	if _, err := a.svc.ImportHashedKeys(ctx, []libauth.APIKey{good}, "", nil); !errors.Is(err, identity.ErrNoOwner) {
		t.Fatalf("before setup: %v", err)
	}
	a.owner()
	for name, bad := range map[string][]libauth.APIKey{
		"short hash":   {{Hash: "abc", ID: "x", Scopes: []string{"demo.read"}}},
		"no scopes":    {{Hash: libauth.HashKey(outpostToken(t)), ID: "x"}},
		"bad id":       {{Hash: libauth.HashKey(outpostToken(t)), ID: "a/b", Scopes: []string{"demo.read"}}},
		"repeated id":  {good, {Hash: libauth.HashKey(outpostToken(t)), ID: "ctl-a", Scopes: []string{"demo.read"}}},
		"bad scope":    {{Hash: libauth.HashKey(outpostToken(t)), ID: "x", Scopes: []string{"a b"}}},
		"invalid good": {good, {Hash: "zz", ID: "y", Scopes: []string{"demo.read"}}},
	} {
		if _, err := a.svc.ImportHashedKeys(ctx, bad, "", nil); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	if keys, _ := a.svc.ListKeys(ctx); len(keys) != 0 {
		t.Fatalf("a refused import stored %+v", keys)
	}

	expired, soon := outpostToken(t), outpostToken(t)
	in := []libauth.APIKey{
		good,
		{Hash: strings.ToUpper(libauth.HashKey(expired)), ID: "ctl-old", Scopes: []string{"demo.read"}, ExpiresAt: time.Now().Add(-time.Hour)},
		{Hash: libauth.HashKey(soon), ID: "ctl-b", Scopes: []string{"outpost.b"}, ExpiresAt: time.Now().Add(time.Hour)},
	}
	res, err := a.svc.ImportHashedKeys(ctx, in, "user:someone-gone", []string{"demo.read"})
	if err != nil || len(res.Imported) != 3 {
		t.Fatalf("import %+v %v", res, err)
	}
	// A "user:" maker binds the keys to that person (here nobody), as for any key.
	if _, err := a.svc.Verify(ctx, "key_"+tok); err == nil {
		t.Fatal("a key bound to a missing maker verified")
	}
	for _, id := range []string{"ctl-a", "ctl-old", "ctl-b"} {
		if err := a.svc.RevokeKey(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	// Revoked ids stay revoked: importing again skips them.
	res, err = a.svc.ImportHashedKeys(ctx, in, "", nil)
	if err != nil || len(res.Imported) != 0 || len(res.Skipped) != 3 {
		t.Fatalf("re-import over revoked ids %+v %v", res, err)
	}
	// A hash already held under another id is a conflict.
	if _, err := a.svc.ImportHashedKeys(ctx, []libauth.APIKey{{Hash: good.Hash, ID: "ctl-dup", Scopes: []string{"demo.read"}}}, "", nil); !errors.Is(err, identity.ErrConflict) {
		t.Fatalf("same hash, new id: %v", err)
	}

	b := start(t, "enforce", "")
	b.owner()
	if res, err := b.svc.ImportHashedKeys(ctx, in, "", nil); err != nil || len(res.Imported) != 3 {
		t.Fatalf("import %+v %v", res, err)
	}
	p, err := b.svc.Verify(ctx, "key_"+tok)
	if err != nil || p.ID != "key:ctl-a" || p.Display != "Controller A" || p.Parent != "" || strings.Join(p.Scopes, " ") != "demo.read" {
		t.Fatalf("imported principal %+v %v", p, err)
	}
	if _, err := b.svc.Verify(ctx, "key_"+expired); err == nil {
		t.Fatal("an expired Outpost key verified")
	}
	if p, err := b.svc.Verify(ctx, "key_"+soon); err != nil || p.Display != "ctl-b" || strings.Join(p.Scopes, " ") != "outpost.b" || p.ExpiresAt.IsZero() {
		t.Fatalf("file scopes and expiry: %+v %v", p, err)
	}
	if _, err := b.svc.Verify(ctx, tok); err == nil {
		t.Fatal("the bare Outpost token verified without the key_ prefix")
	}
	code(t, b.do("GET", "/api/me", nil, bearer("key_"+tok)), 200)
}

func TestImportKeysCommand(t *testing.T) {
	dir := bootstrapped(t)
	tok := outpostToken(t)
	file := filepath.Join(t.TempDir(), "credentials.json")
	body, _ := json.MarshalIndent([]libauth.APIKey{{Hash: libauth.HashKey(tok), ID: "ctl-cli", Scopes: []string{"outpost.cli"}}}, "", "  ")
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	r := runCLI(t, dir, strings.NewReader(""), "identity", "import-keys", "--file", file, "--scopes", "demo.read,demo.write")
	if r.err != nil || r.stdout != "imported ctl-cli (ctl-cli) scopes=demo.read,demo.write\n" {
		t.Fatalf("import-keys: %v %q %s", r.err, r.stdout, r.logs)
	}
	if strings.Contains(r.all(), tok) {
		t.Fatal("the token appeared in the output")
	}
	r = runCLI(t, dir, strings.NewReader(""), "identity", "import-keys", "--file", file)
	if r.err != nil || r.stdout != "skipped ctl-cli (already exists)\n" {
		t.Fatalf("second import-keys: %v %q", r.err, r.stdout)
	}
	if r := runCLI(t, dir, strings.NewReader(""), "identity", "import-keys"); r.err == nil {
		t.Fatal("no --file accepted")
	}
	if after, _ := os.ReadFile(file); !bytes.Equal(after, body) {
		t.Fatal("the Outpost file changed")
	}
	a := serve(t, dir)
	var me struct {
		Principal libauth.Principal `json:"principal"`
	}
	w := a.do("GET", "/api/me", nil, bearer("key_"+tok))
	code(t, w, 200)
	w.json(&me)
	if me.Principal.ID != "key:ctl-cli" || me.Principal.Parent != "" || strings.Join(me.Principal.Scopes, " ") != "demo.read demo.write" {
		t.Fatalf("principal %+v", me.Principal)
	}
}
