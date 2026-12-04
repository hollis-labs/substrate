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
	cfg := `{"httphost":{"public_url":"https://services.example.test/sample","scope_info":{"sample.read":{"description":"Read capabilities","default":true}}}}`
	run, err := boot.Start(ctx, "sample", []string{"health", "httphost", "capabilities"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Stop(context.Background())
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
	defer res.Body.Close()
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
	if err := json.NewDecoder(res.Body).Decode(&spec); err != nil {
		t.Fatal(err)
	}
	operation := spec.Paths["/api/capabilities"]["get"]
	if operation.Scope != "sample.read" || operation.Responses["200"].Content["application/json"].Schema.Properties["started"] == nil {
		t.Fatal("missing scope or response type")
	}
}
