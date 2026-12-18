package identity_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	libauth "github.com/hollis-labs/libs/security/auth"

	"github.com/hollis-labs/substrate/boot"
	"github.com/hollis-labs/substrate/modules/auth"
	"github.com/hollis-labs/substrate/modules/httphost"
	"github.com/hollis-labs/substrate/modules/identity"
)

// idApp is one independent app: its own database, signing key and identity service behind a
// real HTTP listener, with a clock the test can move forward. GET /api/things is an app route
// guarded by "<name>.read" that answers with the principal the guard stamped.
type idApp struct {
	t       *testing.T
	name    string
	svc     *identity.Service
	srv     *httptest.Server
	offset  atomic.Int64 // added to the real time on this app's identity clock
	owner   *http.Cookie
	ownerID string
}

func startPeer(t *testing.T, name string) *idApp {
	t.Helper()
	dir := t.TempDir()
	cfg := fmt.Sprintf(`{
		"database": {"sqlite": {"path": %q}},
		"auth": {"mode": "enforce"},
		"identity": {"key_file": %q, "bcrypt_cost": 4, "setup": "http"}
	}`, filepath.Join(dir, "t.db"), filepath.Join(dir, "id.key"))
	run, err := boot.Start(context.Background(), name, []string{"health", "logging", "auth", "database", "httphost", "identity"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Stop(context.Background()) })
	routes := http.NewServeMux()
	routes.HandleFunc("GET /api/things", func(w http.ResponseWriter, r *http.Request) {
		p, _ := libauth.FromContext(r.Context())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p)
	})
	auth.ScopeTable(run.App).Route("GET", "/api/things", name+".read")
	inner, err := httphost.Handler(run.App, httphost.Options{Routes: routes})
	if err != nil {
		t.Fatal(err)
	}
	p := &idApp{t: t, name: name, svc: identity.From(run.App)}
	p.svc.SetClockForTest(func() time.Time { return time.Now().Add(time.Duration(p.offset.Load())) })
	p.srv = httptest.NewServer(p.svc.Middleware(inner))
	t.Cleanup(p.srv.Close)

	// The owner signs in on this app (first-run setup over HTTP, for the test).
	st, body, res := p.send("POST", "/api/setup", map[string]string{"display_name": name + " owner", "username": "owner", "password": password}, nil)
	if st != 200 {
		t.Fatalf("%s setup: %d %s", name, st, body)
	}
	for _, c := range res.Cookies() {
		if c.Name == name+"_session" {
			p.owner = c
		}
	}
	if p.owner == nil {
		t.Fatalf("%s: no session cookie", name)
	}
	var prof struct {
		ID string `json:"id"`
	}
	p.mustJSON(p.asOwner("GET", "/api/identity/profile", nil, 200), &prof)
	p.ownerID = prof.ID
	return p
}

func (p *idApp) advance(d time.Duration) { p.offset.Add(int64(d)) }

// send makes one HTTP request to the app; with is "" (none), a bearer credential, or uses the
// owner's cookie when cookie is set.
func (p *idApp) send(method, path string, body any, set func(*http.Request)) (int, []byte, *http.Response) {
	p.t.Helper()
	var rd io.Reader = http.NoBody
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, p.srv.URL+path, rd)
	if err != nil {
		p.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if set != nil {
		set(req)
	}
	res, err := p.srv.Client().Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b, res
}

func withBearer(tok string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
}

// asOwner calls with the owner's browser session (the cookie and X-Requested-With) and
// checks the status.
func (p *idApp) asOwner(method, path string, body any, want int) []byte {
	p.t.Helper()
	st, b, _ := p.send(method, path, body, func(r *http.Request) {
		r.AddCookie(p.owner)
		r.Header.Set("X-Requested-With", "test")
	})
	if st != want {
		p.t.Fatalf("%s %s %s: %d, want %d: %s", p.name, method, path, st, want, b)
	}
	return b
}

func (p *idApp) mustJSON(b []byte, v any) {
	p.t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		p.t.Fatalf("%s: not JSON: %s", p.name, b)
	}
}

// things calls the guarded app route with a bearer credential and returns the status and,
// on 200, the principal the app saw.
func (p *idApp) things(tok string) (int, libauth.Principal) {
	p.t.Helper()
	st, b, _ := p.send("GET", "/api/things", nil, withBearer(tok))
	var pr libauth.Principal
	if st == 200 {
		p.mustJSON(b, &pr)
	}
	return st, pr
}

func (p *idApp) expect(tok string, want int, why string) libauth.Principal {
	p.t.Helper()
	st, pr := p.things(tok)
	if st != want {
		p.t.Fatalf("%s: %s: GET /api/things %d, want %d", p.name, why, st, want)
	}
	return pr
}

type issuedKey struct {
	Key        string              `json:"key"`
	Credential identity.Credential `json:"credential"`
	Replaced   identity.Credential `json:"replaced"`
}

// pairFrom is the client contract, A side: an authenticated session on the callee makes a
// pairing code (handed to the caller out of band), and the caller's backend redeems it at the
// callee's public /api/pair for a key.
func pairFrom(t *testing.T, caller string, callee *idApp, scopes []string) issuedKey {
	t.Helper()
	var pc struct {
		Code      string    `json:"code"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	callee.mustJSON(callee.asOwner("POST", "/api/identity/pairing-codes", map[string]any{"name": caller, "scopes": scopes, "ttl_minutes": 5}, 201), &pc)
	if len(pc.Code) < 6 || pc.Code[:5] != "pair_" || pc.ExpiresAt.IsZero() {
		t.Fatalf("pairing code reply %+v", pc)
	}
	st, b, _ := callee.send("POST", "/api/pair", map[string]string{"code": pc.Code}, nil)
	if st != 201 {
		t.Fatalf("pair at %s: %d %s", callee.name, st, b)
	}
	var k struct {
		issuedKey
		TokenURL string `json:"token_url"`
		JWKSURL  string `json:"jwks_url"`
	}
	callee.mustJSON(b, &k)
	if len(k.Key) < 5 || k.Key[:4] != "key_" || k.TokenURL != "/api/token" || k.JWKSURL != "/api/identity/jwks" {
		t.Fatalf("pair reply: credential %+v token_url %q jwks_url %q", k.Credential, k.TokenURL, k.JWKSURL)
	}
	// The code is single-use.
	if st, b, _ := callee.send("POST", "/api/pair", map[string]string{"code": pc.Code}, nil); st != 401 || !bytes.Contains(b, []byte("invalid_code")) {
		t.Fatalf("a used code: %d %s", st, b)
	}
	return k.issuedKey
}

// mintFrom trades a key for a short-lived JWT at the app's /api/token.
func (p *idApp) mintFrom(key string) string {
	p.t.Helper()
	st, b, _ := p.send("POST", "/api/token", nil, withBearer(key))
	if st != 200 {
		p.t.Fatalf("%s mint: %d %s", p.name, st, b)
	}
	var out struct {
		Token string `json:"token"`
	}
	p.mustJSON(b, &out)
	return out.Token
}

func checkPrincipal(t *testing.T, pr libauth.Principal, id, display, parent string) {
	t.Helper()
	if !pr.Verified || pr.ID != id || pr.Display != display || pr.Parent != parent {
		t.Fatalf("principal %+v, want id %s display %q parent %s", pr, id, display, parent)
	}
}

// Two independent apps, each its own identity provider, pair with each other in both
// directions over HTTP, and B's key lifecycle (rotate with overlap, revoke, Outpost import)
// is seen from A's side of the wire.
func TestTwoIndependentAppsPairRotateRevokeImport(t *testing.T) {
	alpha, beta := startPeer(t, "alpha"), startPeer(t, "beta")

	// ---- A pairs into B ----
	k := pairFrom(t, "alpha", beta, []string{"beta.read"})
	pr := beta.expect(k.Key, 200, "the paired key")
	checkPrincipal(t, pr, "key:"+k.Credential.ID, "alpha", "user:"+beta.ownerID)
	// Missing scope is 403; a garbage key is 401; B's key means nothing at A.
	if st, b, _ := beta.send("GET", "/api/identity/users", nil, withBearer(k.Key)); st != 403 {
		t.Fatalf("a scope the key lacks: %d %s", st, b)
	}
	beta.expect("key_"+hex.EncodeToString(make([]byte, 32)), 401, "an unknown key")
	alpha.expect(k.Key, 401, "B's key at A")

	// ---- rotate with a 10 minute overlap ----
	var rot issuedKey
	beta.mustJSON(beta.asOwner("POST", "/api/identity/keys/"+k.Credential.ID+"/rotate", map[string]int{"overlap_minutes": 10}, 201), &rot)
	if rot.Credential.ID == k.Credential.ID || rot.Credential.Replaces != k.Credential.ID || rot.Credential.Name != "alpha" ||
		rot.Credential.CreatedBy != "user:"+beta.ownerID || rot.Replaced.ReplacedBy != rot.Credential.ID {
		t.Fatalf("rotation: %+v", rot)
	}
	oldJWT := beta.mintFrom(k.Key)
	// Inside the overlap both keys (and a token from the old one) work.
	checkPrincipal(t, beta.expect(k.Key, 200, "old key inside the overlap"), "key:"+k.Credential.ID, "alpha", "user:"+beta.ownerID)
	checkPrincipal(t, beta.expect(rot.Key, 200, "new key inside the overlap"), "key:"+rot.Credential.ID, "alpha", "user:"+beta.ownerID)
	beta.expect(oldJWT, 200, "token from the old key inside the overlap")
	// Rotating the old key again is refused: it already has a successor.
	beta.asOwner("POST", "/api/identity/keys/"+k.Credential.ID+"/rotate", map[string]int{"overlap_minutes": 1}, 409)
	// After the overlap only the new key works, and the old key's tokens stop with it.
	beta.advance(11 * time.Minute)
	beta.expect(k.Key, 401, "old key after the overlap")
	beta.expect(oldJWT, 401, "token from the old key after the overlap")
	beta.expect(rot.Key, 200, "new key after the overlap")
	// Rotating a key past its overlap, or one that never existed, is refused.
	beta.asOwner("POST", "/api/identity/keys/"+k.Credential.ID+"/rotate", nil, 409)
	beta.asOwner("POST", "/api/identity/keys/k_nosuchkey/rotate", nil, 404)

	// ---- revoke: the next request is 401, including a token minted before ----
	newJWT := beta.mintFrom(rot.Key)
	beta.expect(newJWT, 200, "token from the new key")
	beta.asOwner("DELETE", "/api/identity/keys/"+rot.Credential.ID, nil, 204)
	beta.expect(rot.Key, 401, "revoked key")
	beta.expect(newJWT, 401, "token minted before the revoke")
	beta.asOwner("POST", "/api/identity/keys/"+rot.Credential.ID+"/rotate", nil, 409)

	// ---- import an Outpost credentials file ----
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(raw) // what Outpost hands the controller
	file, err := json.MarshalIndent([]libauth.APIKey{{Hash: libauth.HashKey(token), ID: "ctl-alpha", Scopes: []string{"outpost.alpha"}}}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	var keys []libauth.APIKey
	if err := json.Unmarshal(file, &keys); err != nil {
		t.Fatal(err)
	}
	res, err := beta.svc.ImportHashedKeys(t.Context(), keys, "", []string{"beta.read"})
	if err != nil || len(res.Imported) != 1 || len(res.Skipped) != 0 {
		t.Fatalf("import: %+v %v", res, err)
	}
	checkPrincipal(t, beta.expect("key_"+token, 200, "imported Outpost token with the key_ prefix"), "key:ctl-alpha", "ctl-alpha", "")
	beta.expect(token, 401, "imported Outpost token without the prefix")
	if res, err := beta.svc.ImportHashedKeys(t.Context(), keys, "", nil); err != nil || len(res.Imported) != 0 || len(res.Skipped) != 1 {
		t.Fatalf("a second import: %+v %v", res, err)
	}
	// Rollback is a revoke of the imported id.
	beta.asOwner("DELETE", "/api/identity/keys/ctl-alpha", nil, 204)
	beta.expect("key_"+token, 401, "imported key after its revoke")

	// ---- B pairs into A, independently ----
	k2 := pairFrom(t, "beta", alpha, []string{"alpha.read"})
	checkPrincipal(t, alpha.expect(k2.Key, 200, "B's key at A"), "key:"+k2.Credential.ID, "beta", "user:"+alpha.ownerID)
	beta.expect(k2.Key, 401, "A's key at B")
	// A's clock and keys are untouched by everything that happened at B.
	alphaJWT := alpha.mintFrom(k2.Key)
	alpha.expect(alphaJWT, 200, "token from A's key")
	beta.expect(alphaJWT, 401, "A's token at B (B does not trust A's issuer)")
}

func TestPairWithExpectedScopes(t *testing.T) {
	p := startPeer(t, "sample")
	var pc struct{ Code string }
	p.mustJSON(p.asOwner("POST", "/api/identity/pairing-codes", map[string]any{"name": "viewer", "scopes": []string{"sample.read", "sample.write"}}, 201), &pc)
	redeem := func(scopes []string) int {
		status, _, _ := p.send("POST", "/api/pair", map[string]any{"code": pc.Code, "expected_scopes": scopes}, nil)
		return status
	}
	if status := redeem(nil); status != 400 {
		t.Fatalf("explicit null should be invalid: %d", status)
	}
	for _, scopes := range [][]string{{}, {"sample.read"}, {"sample.read", "sample.read"}, {"sample.read", "sample.write", "sample.admin"}} {
		if status := redeem(scopes); status != 401 {
			t.Fatalf("unexpected scopes %v: %d", scopes, status)
		}
	}
	exact := []string{"sample.write", "sample.read"}
	if status := redeem(exact); status != 201 {
		t.Fatalf("matching code was lost: %d", status)
	}
	if status := redeem(exact); status != 401 {
		t.Fatalf("code replay: %d", status)
	}
}
