package connections_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hollis-labs/substrate/boot"
	_ "github.com/hollis-labs/substrate/modules/auth"
	"github.com/hollis-labs/substrate/modules/connections"
	_ "github.com/hollis-labs/substrate/modules/database"
	_ "github.com/hollis-labs/substrate/modules/health"
	"github.com/hollis-labs/substrate/modules/httphost"
	"github.com/hollis-labs/substrate/modules/identity"
	_ "github.com/hollis-labs/substrate/modules/logging"
	_ "github.com/hollis-labs/substrate/modules/secrets"
)

func TestOwnerSessionDiscoversService(t *testing.T) {
	dir := t.TempDir()
	cfg := fmt.Sprintf(`{"httphost":{"publish_service":true},"database":{"sqlite":{"path":%q}},"auth":{"mode":"enforce"},"identity":{"key_file":%q,"bcrypt_cost":4,"setup":"http"}}`, filepath.Join(dir, "db"), filepath.Join(dir, "identity.key"))
	run, err := boot.Start(t.Context(), "demo", []string{"health", "logging", "auth", "database", "httphost", "identity", "secrets", "connections"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Stop(context.Background()) })
	host, err := httphost.Handler(run.App, httphost.Options{})
	if err != nil {
		t.Fatal(err)
	}
	handler := identity.From(run.App).Middleware(host)
	publisher := httptest.NewServer(handler)
	defer publisher.Close()
	manifest, err := connections.Discover(t.Context(), publisher.URL, nil)
	if err != nil || manifest.Pairing == nil || !manifest.Pairing.ExpectedScopes {
		t.Fatalf("identity discovery: %v %v", manifest, err)
	}
	for _, scope := range manifest.Scopes {
		if scope.Description == "" {
			t.Fatalf("missing scope description: %s", scope.ID)
		}
	}
	call := func(method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Requested-With", "XMLHttpRequest")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if w := call("GET", "/api/connections", "", nil); w.Code != 401 && w.Code != 403 {
		t.Fatalf("anonymous list: %d", w.Code)
	}
	owner := call("POST", "/api/setup", `{"display_name":"Owner","username":"owner","password":"local fixture password"}`, nil)
	if owner.Code != 200 {
		t.Fatalf("setup: %d", owner.Code)
	}
	var cookie *http.Cookie
	for _, c := range owner.Result().Cookies() {
		if c.Name == "demo_session" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("missing session cookie")
	}
	if w := call("GET", "/api/connections", "", cookie); w.Code != 200 {
		t.Fatalf("owner list: %d %s", w.Code, w.Body)
	}
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pipeline/.well-known/service.json" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected discovery path or credentials")
		}
		_, _ = fmt.Fprint(w, `{"name":"Example","audience":"example","base_url":"https://example.test/pipeline","public_url":"https://example.test/pipeline","scopes":[{"id":"example.read","description":"Read","default":true}],"openapi":""}`)
	}))
	defer service.Close()
	w := call("POST", "/api/connections/discover", fmt.Sprintf(`{"url":%q}`, service.URL+"/pipeline"), cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "example.read") {
		t.Fatalf("owner discovery: %d %s", w.Code, w.Body)
	}
}
