package identity_test

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hollis-labs/substrate/boot"
	"github.com/hollis-labs/substrate/modules/identity"
)

// startWith boots the identity test app in dir with extra top-level config (the httphost
// block, say) and extra identity keys, and returns its service. It does not listen:
// httphost.addr is only read.
func startWith(t *testing.T, dir, top, extra string) (*identity.Service, *boot.Running, error) {
	t.Helper()
	cfg := fmt.Sprintf(`{
		"database": {"sqlite": {"path": %q}},
		"auth": {"mode": "enforce"},
		"identity": {"key_file": %q, "bcrypt_cost": 4, "setup": "http"%s}%s
	}`, filepath.Join(dir, "t.db"), filepath.Join(dir, "id.key"), extra, top)
	run, err := boot.Start(context.Background(), "demo", []string{"health", "logging", "auth", "database", "httphost", "identity"}, cfg)
	if err != nil {
		return nil, nil, err
	}
	return identity.From(run.App), run, nil
}

func cookieNameOf(t *testing.T, top, extra string) string {
	t.Helper()
	svc, run, err := startWith(t, t.TempDir(), top, extra)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = run.Stop(context.Background()) }()
	return svc.CookieName()
}

var derived = regexp.MustCompile(`^demo_[0-9a-f]{8}_session$`)

// Two copies of one app on one host share cookies (cookies ignore the port), so each copy's
// session cookie is named for that copy: by public_url, else by listen port.
func TestCookieNameDistinguishesCopiesOnOneHost(t *testing.T) {
	// Nothing tells this copy from another: the old name.
	for _, top := range []string{"", `, "httphost": {"addr": "127.0.0.1:8080"}`, `, "httphost": {"addr": "unix:/tmp/x.sock"}`} {
		if got := cookieNameOf(t, top, ""); got != "demo_session" {
			t.Fatalf("no discriminator (%q): %q, want demo_session", top, got)
		}
	}
	// Different ports.
	a := cookieNameOf(t, `, "httphost": {"addr": "127.0.0.1:8191"}`, "")
	b := cookieNameOf(t, `, "httphost": {"addr": "127.0.0.1:8192"}`, "")
	if !derived.MatchString(a) || !derived.MatchString(b) || a == b {
		t.Fatalf("ports 8191 and 8192: %q and %q", a, b)
	}
	// The bind host does not matter; the port does.
	if c := cookieNameOf(t, `, "httphost": {"addr": "0.0.0.0:8191"}`, ""); c != a {
		t.Fatalf("0.0.0.0:8191 gave %q, 127.0.0.1:8191 gave %q", c, a)
	}
	// Different public URLs; public_url wins over the port, and its case does not count.
	p := cookieNameOf(t, `, "httphost": {"addr": "127.0.0.1:8191"}`, `, "public_url": "https://one.example.test"`)
	q := cookieNameOf(t, `, "httphost": {"addr": "127.0.0.1:8191"}`, `, "public_url": "https://two.example.test"`)
	if !derived.MatchString(p) || !derived.MatchString(q) || p == q || p == a {
		t.Fatalf("public URLs: %q and %q (port name %q)", p, q, a)
	}
	if r := cookieNameOf(t, "", `, "public_url": "https://ONE.example.test/"`); r != p {
		t.Fatalf("the same public_url in another case gave %q, want %q", r, p)
	}
	// An explicit name wins.
	if got := cookieNameOf(t, `, "httphost": {"addr": "127.0.0.1:8191"}`, `, "cookie_name": "studio-b_session"`); got != "studio-b_session" {
		t.Fatalf("cookie_name: %q", got)
	}
}

func TestCookieNameStableAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	const top = `, "httphost": {"addr": "127.0.0.1:8192"}`
	svc, run, err := startWith(t, dir, top, "")
	if err != nil {
		t.Fatal(err)
	}
	first := svc.CookieName()
	_ = run.Stop(context.Background())
	svc, run, err = startWith(t, dir, top, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = run.Stop(context.Background()) }()
	if second := svc.CookieName(); second != first || !derived.MatchString(first) {
		t.Fatalf("restart changed the cookie name: %q then %q", first, second)
	}
}

func TestCookieNameRefusesABadName(t *testing.T) {
	for _, bad := range []string{"a b", "a;b", "a=b", strings.Repeat("x", 65)} {
		if _, run, err := startWith(t, t.TempDir(), "", `, "cookie_name": "`+bad+`"`); err == nil || !strings.Contains(err.Error(), "cookie_name") {
			if run != nil {
				_ = run.Stop(context.Background())
			}
			t.Fatalf("cookie_name %q: %v", bad, err)
		}
	}
}

// The derived name is the one sign-in sets and the middleware reads: a session from one copy
// is not seen by the other, which has its own cookie.
func TestDerivedCookieSignsIn(t *testing.T) {
	a := start(t, "enforce", `, "public_url": "http://127.0.0.1:8191"`)
	b := start(t, "enforce", `, "public_url": "http://127.0.0.1:8192"`)
	if a.svc.CookieName() == b.svc.CookieName() {
		t.Fatalf("same cookie name %q", a.svc.CookieName())
	}
	w := a.do("POST", "/api/setup", map[string]string{"username": "owner", "password": password})
	code(t, w, 200)
	c := w.cookie(a.svc.CookieName())
	if c == nil {
		t.Fatalf("no %s cookie", a.svc.CookieName())
	}
	code(t, a.do("GET", "/api/me", nil, cookie(c)), 200)
	code(t, b.do("GET", "/api/me", nil, cookie(c)), 401)
}
