package connections

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDiscoverAtServiceOrigin(t *testing.T) {
	const manifest = `{"name":"example","audience":"example","base_url":"https://example.test/app","public_url":"https://example.test/app","scopes":[{"id":"example.read","description":"Read","default":true}],"openapi":""}`
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/.well-known/service.json" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected discovery request")
		}
		_, _ = w.Write([]byte(manifest))
	}))
	defer srv.Close()
	got, err := Discover(t.Context(), srv.URL+"/app/", srv.Client().Transport)
	if err != nil || got.Name != "example" || len(got.Scopes) != 1 || !got.Scopes[0].Default {
		t.Fatalf("discovery: %v", err)
	}
}
func TestDiscoveryRefusesRedirect(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/service.json" {
			t.Error("redirect followed")
		}
		http.Redirect(w, r, "/next", http.StatusFound)
	}))
	defer srv.Close()
	if _, err := Discover(t.Context(), srv.URL, srv.Client().Transport); err == nil {
		t.Fatal("expected redirect error")
	}
}
