package telemetry_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hollis-labs/substrate/boot"
	_ "github.com/hollis-labs/substrate/modules/health"
	"github.com/hollis-labs/substrate/modules/httphost"
	"github.com/hollis-labs/substrate/modules/telemetry"
)

// TestBootedAppExportsRequests boots health, telemetry and httphost the way an app does,
// serves a request, and checks the collector receives traces and metrics on stop.
func TestBootedAppExportsRequests(t *testing.T) {
	t.Setenv("HOLLIS_OTEL_ENABLED", "")
	var mu sync.Mutex
	hits := map[string]int{}
	col := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
	}))
	defer col.Close()

	cfg := `{"telemetry":{"enabled":true,"endpoint":"` + strings.TrimPrefix(col.URL, "http://") + `","runtime_metrics":false}}`
	run, err := boot.Start(context.Background(), "demo", []string{"health", "telemetry", "httphost"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !telemetry.From(run.App).Enabled() {
		t.Fatal("telemetry not on after boot")
	}
	h, err := httphost.Handler(run.App, httphost.Options{})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("healthz: %d", w.Code)
	}
	if err := run.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits["/v1/traces"] == 0 || hits["/v1/metrics"] == 0 {
		t.Fatalf("collector saw %v", hits)
	}
}
