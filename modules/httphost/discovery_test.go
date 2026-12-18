package httphost_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/hollis-labs/substrate/boot"
	_ "github.com/hollis-labs/substrate/modules/capabilities"
	"github.com/hollis-labs/substrate/modules/connections"
	"github.com/hollis-labs/substrate/modules/httphost"
)

func TestServiceDiscoveryRoundTrip(t *testing.T) {
	ctx := t.Context()
	cfg := `{"httphost":{"publish_service":true,"public_url":"https://services.example.test/sample","scope_info":{"sample.read":{"description":"Read capabilities","default":true}}}}`
	run, err := boot.Start(ctx, "sample", []string{"health", "httphost", "capabilities"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = run.Stop(context.Background()) }()
	h, err := httphost.Handler(run.App, httphost.Options{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(h)
	defer srv.Close()
	m, err := connections.Discover(ctx, srv.URL, srv.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	if m.BaseURL != "https://services.example.test/sample" || m.Audience != "sample" || m.OpenAPI != m.BaseURL+"/openapi.json" || len(m.Scopes) != 1 || !m.Scopes[0].Default || m.Scopes[0].ID != "sample.read" {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	res, err := srv.Client().Get(srv.URL + "/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var spec struct {
		Paths map[string]map[string]struct {
			Scope     string `json:"x-scope"`
			Responses map[string]struct {
				Content map[string]struct {
					Schema struct{ Properties map[string]any }
				}
			}
		}
	}
	if m.Pairing != nil {
		t.Fatal("service without identity advertised pairing")
	}
	if err := json.NewDecoder(res.Body).Decode(&spec); err != nil {
		t.Fatal(err)
	}
	operation := spec.Paths["/api/capabilities"]["get"]
	if operation.Scope != "sample.read" || operation.Responses["200"].Content["application/json"].Schema.Properties["started"] == nil {
		t.Fatal("missing scope or response type")
	}
}

func TestServiceDiscoveryIsOptIn(t *testing.T) {
	for _, cfg := range []string{`{"httphost":{"fallback":"not_found"}}`, `{"httphost":{"fallback":"not_found","publish_service":false}}`} {
		run, err := boot.Start(t.Context(), "sample", []string{"health", "httphost", "capabilities"}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		h, err := httphost.Handler(run.App, httphost.Options{})
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/.well-known/service.json", "/openapi.json"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
			if rec.Code != 404 {
				t.Fatalf("%s: %s served without publish_service", cfg, path)
			}
		}
		_ = run.Stop(context.Background())
	}
	run, err := boot.Start(t.Context(), "sample", []string{"health", "httphost"}, `{"httphost":{"publish_service":"yes"}}`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = run.Stop(context.Background()) }()
	if _, err := httphost.Handler(run.App, httphost.Options{}); err == nil {
		t.Fatal("accepted a non-boolean publish_service")
	}
}
