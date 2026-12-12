package telemetry

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	hotel "github.com/hollis-labs/libs/core/util/otel"

	"github.com/hollis-labs/substrate/module"
)

// collector is a fake OTLP HTTP endpoint that counts the requests per path.
type collector struct {
	mu   sync.Mutex
	hits map[string]int
	srv  *httptest.Server
}

func newCollector(t *testing.T) *collector {
	t.Helper()
	c := &collector{hits: map[string]int{}}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.hits[r.URL.Path]++
		c.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *collector) endpoint() string { return strings.TrimPrefix(c.srv.URL, "http://") }

func (c *collector) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits[path]
}

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HOLLIS_OTEL_ENABLED", "DEMO_APP_OTEL_ENABLED", "HOLLIS_ENV", "DEMO_APP_ENV"} {
		t.Setenv(k, "")
	}
}

func TestParseDefaultsAndEnvironment(t *testing.T) {
	clearEnv(t)
	cfg, err := Parse("demo-app", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Enabled || !cfg.RuntimeMetrics || cfg.Endpoint != "" || cfg.Environment != "development" {
		t.Fatalf("defaults: %+v", cfg)
	}

	t.Setenv("DEMO_APP_OTEL_ENABLED", "1")
	t.Setenv("DEMO_APP_ENV", "staging")
	cfg, err = Parse("demo-app", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.Environment != "staging" {
		t.Fatalf("app env vars not used: %+v", cfg)
	}

	t.Setenv("HOLLIS_OTEL_ENABLED", "0")
	if cfg, _ = Parse("demo-app", nil); cfg.Enabled {
		t.Fatal("HOLLIS_OTEL_ENABLED=0 must win over the app switch")
	}

	// Config wins over the environment.
	cfg, err = Parse("demo-app", map[string]any{"enabled": true, "endpoint": " collector:4318 ", "environment": "prod", "runtime_metrics": false})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.Endpoint != "collector:4318" || cfg.Environment != "prod" || cfg.RuntimeMetrics {
		t.Fatalf("config not applied: %+v", cfg)
	}
}

func TestParseRefusesBadValuesNamingTheKey(t *testing.T) {
	clearEnv(t)
	for _, tc := range []struct {
		raw  any
		want string
	}{
		{"on", "telemetry: expected a map"},
		{map[string]any{"enabled": "yes"}, "telemetry.enabled"},
		{map[string]any{"runtime_metrics": 1.0}, "telemetry.runtime_metrics"},
		{map[string]any{"endpoint": 4318.0}, "telemetry.endpoint"},
		{map[string]any{"endpoint": "http://collector:4318"}, "without a scheme"},
		{map[string]any{"endpoint": "collector"}, "telemetry.endpoint"},
		{map[string]any{"endpoint": "collector:http"}, "no valid port"},
		{map[string]any{"sample": 1.0}, "telemetry.sample: unknown key"},
	} {
		if _, err := Parse("demo-app", tc.raw); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Parse(%v) = %v, want an error containing %q", tc.raw, err, tc.want)
		}
	}
}

func TestEnvPrefix(t *testing.T) {
	for in, want := range map[string]string{"cerberus": "CERBERUS", "cerberus-substrate": "CERBERUS_SUBSTRATE", "a.b2": "A_B2"} {
		if got := EnvPrefix(in); got != want {
			t.Errorf("EnvPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRoute(t *testing.T) {
	for _, tc := range []struct{ pattern, path, want string }{
		{"GET /api/items/{id}", "/api/items/7", "/api/items/{id}"},
		{"/api/", "/api/x", "/api/"},
		{"GET example.com/a/{x}", "/a/1", "/a/{x}"},
		{"example.com", "/x/y", "/x"},
		{"", "/healthz", "/healthz"},
		{"", "/a/b/c", "/a"},
		{"", "/", "/"},
	} {
		if got := Route(tc.pattern, tc.path); got != tc.want {
			t.Errorf("Route(%q, %q) = %q, want %q", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestNilControllerIsOff(t *testing.T) {
	var c *Controller
	if c.Enabled() || c.Recorder() != nil || c.Config() != (Config{}) {
		t.Fatal("nil controller must report off")
	}
	if err := c.Apply(context.Background(), Config{}); err == nil {
		t.Fatal("Apply on nil must fail")
	}
	if len(c.Settings()) != 4 {
		t.Fatal("Settings must describe four settings")
	}
}

// TestLiveSettings turns telemetry on, sends a request, changes a setting and turns it off,
// with no restart, and checks the collector saw traces and metrics.
func TestLiveSettings(t *testing.T) {
	clearEnv(t)
	col := newCollector(t)
	ctx := context.Background()
	c := &Controller{app: "demo-app", version: "test", boot: Config{RuntimeMetrics: true, Environment: "test"}}
	if err := c.Apply(ctx, c.boot); err != nil {
		t.Fatal(err)
	}
	if c.Enabled() || c.Recorder() != nil {
		t.Fatal("off config must leave telemetry off")
	}

	var seen string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(http.Flusher); !ok {
			t.Error("the wrapped writer must still flush")
		}
		w.WriteHeader(http.StatusTeapot)
	})
	h := c.Middleware(inner, func(r *http.Request) string { seen = r.URL.Path; return "GET /api/items/{id}" })

	// Off: the route resolver is not even called.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/items/1", nil))
	if seen != "" {
		t.Fatal("route resolved while off")
	}

	if err := c.ApplySetting(ctx, "endpoint", col.endpoint()); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySetting(ctx, "enabled", true); err != nil {
		t.Fatal(err)
	}
	if !c.Enabled() || c.Recorder() == nil {
		t.Fatal("enabled setting did not turn telemetry on")
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/api/items/1", nil))
	if rr.Code != http.StatusTeapot || seen != "/api/items/1" {
		t.Fatalf("request not served through: code %d, seen %q", rr.Code, seen)
	}

	// Changing a setting restarts the exporters (flushing the first ones) and stays on.
	first := c.Recorder()
	if err := c.ApplySetting(ctx, "environment", "uat"); err != nil {
		t.Fatal(err)
	}
	if !c.Enabled() || c.Recorder() == first || c.Config().Environment != "uat" {
		t.Fatal("environment change did not restart the exporters")
	}
	if col.count("/v1/traces") == 0 || col.count("/v1/metrics") == 0 {
		t.Fatalf("restart did not flush: %v", col.hits)
	}
	// An empty environment falls back to the boot value.
	if err := c.ApplySetting(ctx, "environment", " "); err != nil || c.Config().Environment != "test" {
		t.Fatalf("empty environment: %v, %q", err, c.Config().Environment)
	}

	// The same settings again change nothing.
	rec := c.Recorder()
	if err := c.Apply(ctx, c.Config()); err != nil || c.Recorder() != rec {
		t.Fatal("unchanged settings restarted the exporters")
	}

	if err := c.ApplySetting(ctx, "enabled", false); err != nil {
		t.Fatal(err)
	}
	if c.Enabled() || c.Recorder() != nil {
		t.Fatal("disabled setting left telemetry on")
	}

	for _, tc := range []struct {
		key string
		val any
	}{{"enabled", "yes"}, {"endpoint", 1}, {"endpoint", "http://x:1"}, {"nope", true}} {
		if err := c.ApplySetting(ctx, tc.key, tc.val); err == nil {
			t.Errorf("ApplySetting(%q, %v) accepted", tc.key, tc.val)
		}
	}
	if c.Enabled() {
		t.Fatal("a refused setting changed the state")
	}

	// A start that fails is not recorded as in force: the same settings again retry.
	realInit := initExporters
	t.Cleanup(func() { initExporters = realInit })
	initExporters = func(context.Context, ...hotel.Option) (func(context.Context) error, error) {
		return nil, errors.New("collector unreachable")
	}
	want := c.Config()
	want.Enabled = true
	if err := c.Apply(ctx, want); err == nil {
		t.Fatal("failed start reported success")
	}
	if c.Enabled() || !c.Config().Enabled {
		t.Fatalf("after a failed start: Enabled %v, Config %+v", c.Enabled(), c.Config())
	}
	initExporters = realInit
	if err := c.Apply(ctx, want); err != nil {
		t.Fatal(err)
	}
	if !c.Enabled() || c.Recorder() == nil {
		t.Fatal("the same settings did not retry after a failed start")
	}
	// The setting path retries too: fail once, then set the same value again.
	_ = c.ApplySetting(ctx, "enabled", false)
	initExporters = func(context.Context, ...hotel.Option) (func(context.Context) error, error) {
		return nil, errors.New("collector unreachable")
	}
	if err := c.ApplySetting(ctx, "enabled", true); err == nil {
		t.Fatal("failed start reported success")
	}
	initExporters = realInit
	if err := c.ApplySetting(ctx, "enabled", true); err != nil || !c.Enabled() {
		t.Fatalf("setting enabled again did not retry: %v", err)
	}
	c.Close()
}

func TestModuleStartPublishesAndStops(t *testing.T) {
	clearEnv(t)
	col := newCollector(t)
	m, ok := module.Lookup("telemetry")
	if !ok {
		t.Fatal("telemetry is not registered")
	}
	app := &module.App{Name: "demo-app", Config: map[string]any{"telemetry": map[string]any{"enabled": true, "endpoint": col.endpoint()}}, Values: map[string]any{}}
	ctx := context.Background()
	if err := m.Start(ctx, app); err != nil {
		t.Fatal(err)
	}
	c := From(app)
	if !c.Enabled() {
		t.Fatal("module did not start telemetry")
	}
	settings := c.Settings()
	if settings[0].Key != "enabled" || settings[0].Default != true || settings[1].Default != col.endpoint() {
		t.Fatalf("settings defaults are not the boot config: %+v", settings)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if c.Enabled() {
		t.Fatal("Stop left telemetry on")
	}
	// Restart, as the conformance suite does.
	if err := m.Start(ctx, app); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	bad := &module.App{Name: "demo-app", Config: map[string]any{"telemetry": map[string]any{"enabled": "on"}}, Values: map[string]any{}}
	if err := m.Start(ctx, bad); err == nil || !strings.Contains(err.Error(), "telemetry.enabled") {
		t.Fatalf("bad config: %v", err)
	}
}
