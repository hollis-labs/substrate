package httphost_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/hollis-labs/substrate/boot"
	"github.com/hollis-labs/substrate/modules/httphost"
)

// fakeTelemetry stands in for the telemetry module's controller: it records the route label
// httphost resolves for each request.
type fakeTelemetry struct {
	mu     sync.Mutex
	routes []string
}

func (f *fakeTelemetry) Middleware(next http.Handler, route func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.routes = append(f.routes, route(r))
		f.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

func TestTelemetryWrapsTheWholeHandlerWithBoundedRoutes(t *testing.T) {
	run, err := boot.Start(context.Background(), "t", []string{"health", "httphost"}, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Stop(context.Background()) })
	fake := &fakeTelemetry{}
	run.App.Set("telemetry.controller", fake)
	routes := http.NewServeMux()
	routes.Handle("GET /api/items/{id}", ok("item"))
	h, err := httphost.Handler(run.App, httphost.Options{
		Routes: routes,
		Mounts: []httphost.Mount{{Pattern: "GET /.well-known/agent.json", Handler: ok("card"), Open: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, want string }{
		{"/api/items/42", "GET /api/items/{id}"},
		{"/api/nothing/here", "/api/"},
		{"/healthz", "GET /healthz"},
		{"/.well-known/agent.json", "GET /.well-known/agent.json"},
		{"/some/spa/page", "/"},
	} {
		fake.routes = nil
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		if len(fake.routes) != 1 || fake.routes[0] != tc.want {
			t.Errorf("%s: routes %q, want [%q]", tc.path, fake.routes, tc.want)
		}
	}
}

func TestNoTelemetryLeavesTheHandlerAlone(t *testing.T) {
	run, err := boot.Start(context.Background(), "t", []string{"health", "httphost"}, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Stop(context.Background()) })
	run.App.Set("telemetry.controller", struct{}{}) // wrong shape: ignored
	h, err := httphost.Handler(run.App, httphost.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := status(h, "GET", "/healthz", ""); code != http.StatusOK {
		t.Fatalf("healthz: %d", code)
	}
}
