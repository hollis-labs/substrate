// Package telemetry is the telemetry module: OpenTelemetry traces and metrics over OTLP HTTP
// through the shared bootstrap in libs (core/util/otel, "hotel"). It exports the hollis.*
// metric set, Go runtime metrics, and one server span plus one hollis.http.request.{count,duration}
// point per HTTP request.
//
// It is off until turned on, and every setting is live. Apply restarts the exporters with
// the new settings and nothing else restarts, so a host puts the settings in its settings
// menu (Controller.Settings describes them) and calls Apply or ApplySetting when the owner
// changes one.
//
// Config under "telemetry" (every key optional):
//
//	enabled:         boolean. When absent, the portfolio switch decides: HOLLIS_OTEL_ENABLED
//	                 when set, else <APP>_OTEL_ENABLED, where <APP> is the app name in upper
//	                 case with every other character an underscore. Off when neither is set.
//	endpoint:        host:port of the OTLP HTTP collector. Empty uses OTEL_EXPORTER_OTLP_ENDPOINT,
//	                 else localhost:4318.
//	environment:     deployment.environment. Empty uses HOLLIS_ENV, else <APP>_ENV, else
//	                 "development".
//	runtime_metrics: boolean, the Go runtime metrics. Default true.
//
// The service name is the app name and the version is the binary's module version or VCS
// revision. Logs are not exported over OTLP: a host collector already ships them, and
// exporting them as well would send each line twice.
//
// # HTTP
//
// The httphost module reads the controller by Key and wraps the whole handler with
// Middleware, outside hardening, so every request gets one server span and one metric
// point, refusals included. The span continues an incoming W3C trace and is named
// "<METHOD> <route>". The route is the ServeMux pattern that serves the request, with its
// method and host removed and never the raw path, so labels stay bounded. With telemetry
// off, a request costs one atomic load.
//
// # Recording more
//
// Code outside the HTTP path records through the recorder:
//
//	if rec := telemetry.From(app).Recorder(); rec != nil {
//		rec.ToolCall(ctx, "ssh.exec", "ok", d)
//	}
//
// Recorder is nil while telemetry is off. Get it again for each use and never keep it:
// Apply replaces it.
package telemetry

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	hotel "github.com/hollis-labs/libs/core/util/otel"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/hollis-labs/substrate/module"
)

// Key is where the *Controller is published.
const Key = "telemetry.controller"

// Section is the settings section a host files the settings under.
const Section = "Telemetry"

// flushTimeout bounds a flush on Apply and Stop, so telemetry never holds a reconfiguration
// or an exit for longer.
const flushTimeout = 5 * time.Second

// initExporters starts the exporters; a test replaces it to make a start fail.
var initExporters = hotel.Init

// Config is the telemetry setup. The zero value is off.
type Config struct {
	Enabled        bool
	Endpoint       string // host:port; empty uses OTEL_EXPORTER_OTLP_ENDPOINT, else localhost:4318
	Environment    string
	RuntimeMetrics bool
}

// Validate checks the endpoint: empty, or host:port with a numeric port and no scheme.
func (c Config) Validate() error {
	if c.Endpoint == "" {
		return nil
	}
	if strings.Contains(c.Endpoint, "://") {
		return fmt.Errorf("telemetry.endpoint: %q must be host:port, without a scheme", c.Endpoint)
	}
	host, port, err := net.SplitHostPort(c.Endpoint)
	if err != nil || host == "" {
		return fmt.Errorf("telemetry.endpoint: %q must be host:port", c.Endpoint)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("telemetry.endpoint: %q has no valid port", c.Endpoint)
	}
	return nil
}

// SettingType is the type of a setting's value.
type SettingType string

// Setting types.
const (
	SettingBool   SettingType = "bool"
	SettingString SettingType = "string"
)

// Setting describes one setting for a host's settings menu. Key is the config key (unprefixed);
// Default is the value this process started with, so an owner who changes nothing keeps the
// deployment's choice. Every setting is live.
type Setting struct {
	Key     string      `json:"key"`
	Title   string      `json:"title"`
	About   string      `json:"about,omitempty"`
	Type    SettingType `json:"type"`
	Default any         `json:"default"`
}

func init() { module.Register(&mod{}) }

type mod struct{ c *Controller }

func (*mod) Name() string { return "telemetry" }

func (m *mod) Start(ctx context.Context, app *module.App) error {
	cfg, err := Parse(app.Name, app.Config["telemetry"])
	if err != nil {
		return err
	}
	c := &Controller{app: app.Name, version: Version(), boot: cfg}
	if err := c.Apply(ctx, cfg); err != nil {
		// A collector problem must not stop the app: telemetry stays off and says why.
		slog.Warn("telemetry: not started", "err", err)
	}
	m.c = c
	app.Set(Key, c)
	return nil
}

func (m *mod) Stop(context.Context) error {
	if m.c != nil {
		m.c.Close()
		m.c = nil
	}
	return nil
}

// From returns the app's controller, or nil when the module is not started.
func From(app *module.App) *Controller {
	v, _ := app.Value(Key)
	c, _ := v.(*Controller)
	return c
}

// Controller owns the exporters and applies settings live. Its methods are safe for concurrent
// use, and a nil *Controller reports telemetry off.
type Controller struct {
	app, version string
	boot         Config

	mu       sync.Mutex // serializes Apply and Close
	applied  bool
	cfg      Config
	shutdown func(context.Context) error

	cur atomic.Pointer[state]
}

type state struct {
	tracer trace.Tracer
	rec    *hotel.Recorder
}

// Config returns the settings last requested. After a failed start it still holds them (with
// Enabled true) while Enabled reports false; applying the same settings again retries.
func (c *Controller) Config() Config {
	if c == nil {
		return Config{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg
}

// Enabled reports whether telemetry is exporting.
func (c *Controller) Enabled() bool { return c != nil && c.cur.Load() != nil }

// Recorder is the hollis.* recorder, or nil while telemetry is off.
func (c *Controller) Recorder() *hotel.Recorder {
	if c == nil {
		return nil
	}
	if s := c.cur.Load(); s != nil {
		return s.rec
	}
	return nil
}

// Settings describes the settings for a host's settings menu, with the values this process
// started with as defaults.
func (c *Controller) Settings() []Setting {
	b := Config{RuntimeMetrics: true}
	if c != nil {
		b = c.boot
	}
	return []Setting{
		{Key: "enabled", Title: "Send telemetry", Type: SettingBool, Default: b.Enabled,
			About: "Export traces and metrics over OTLP HTTP. Takes effect at once."},
		{Key: "endpoint", Title: "Collector endpoint", Type: SettingString, Default: b.Endpoint,
			About: "host:port of the OTLP HTTP collector. Empty uses OTEL_EXPORTER_OTLP_ENDPOINT, else localhost:4318."},
		{Key: "environment", Title: "Environment", Type: SettingString, Default: b.Environment,
			About: "The deployment.environment every signal carries."},
		{Key: "runtime_metrics", Title: "Go runtime metrics", Type: SettingBool, Default: b.RuntimeMetrics,
			About: "Export Go runtime metrics (memory, goroutines, GC) with the app's own."},
	}
}

// ApplySetting changes one setting by its key (as Settings names it) and applies the result.
func (c *Controller) ApplySetting(ctx context.Context, key string, value any) error {
	if c == nil {
		return errors.New("telemetry: the module is not started")
	}
	cfg := c.Config()
	switch key {
	case "enabled", "runtime_metrics":
		b, ok := value.(bool)
		if !ok {
			return fmt.Errorf("telemetry.%s: expected a boolean, got %T", key, value)
		}
		if key == "enabled" {
			cfg.Enabled = b
		} else {
			cfg.RuntimeMetrics = b
		}
	case "endpoint", "environment":
		s, ok := value.(string)
		if !ok {
			return fmt.Errorf("telemetry.%s: expected a string, got %T", key, value)
		}
		s = strings.TrimSpace(s)
		if key == "endpoint" {
			cfg.Endpoint = s
		} else {
			if s == "" {
				s = c.boot.Environment
			}
			cfg.Environment = s
		}
	default:
		return fmt.Errorf("telemetry: unknown setting %q", key)
	}
	return c.Apply(ctx, cfg)
}

// Apply puts cfg in force. Settings already in force do nothing; otherwise the running exporters
// are flushed (within 5 s) and, when cfg is enabled, started again with the new settings. On an
// error telemetry is off, the error says why, and the same settings may be applied again to retry.
func (c *Controller) Apply(ctx context.Context, cfg Config) error {
	if c == nil {
		return errors.New("telemetry: the module is not started")
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.applied && cfg == c.cfg {
		return nil
	}
	c.stopLocked()
	c.cfg, c.applied = cfg, true
	if !cfg.Enabled {
		return nil
	}
	opts := []hotel.Option{
		hotel.WithServiceName(c.app),
		hotel.WithServiceVersion(c.version),
		hotel.WithServiceNamespace("hollis"),
		hotel.WithEnvironment(cfg.Environment),
		hotel.WithMetricsEnabled(),
		hotel.WithResourceDetectors(hotel.DefaultDetectors()...),
	}
	if cfg.Endpoint != "" {
		opts = append(opts, hotel.WithOTLPEndpoint(cfg.Endpoint))
	}
	if cfg.RuntimeMetrics {
		opts = append(opts, hotel.WithRuntimeMetrics())
	}
	sd, err := initExporters(ctx, opts...)
	if err != nil {
		c.applied = false // not in force: the same settings must retry
		return fmt.Errorf("telemetry: start the exporters: %w", err)
	}
	rec, err := hotel.RegisterRecorder(otel.Meter(c.app), c.app)
	if err != nil {
		_ = hotel.ShutdownWithTimeout(sd, flushTimeout)
		otel.SetTracerProvider(noop.NewTracerProvider())
		c.applied = false // not in force: the same settings must retry
		return fmt.Errorf("telemetry: register the hollis.* instruments: %w", err)
	}
	c.shutdown = sd
	c.cur.Store(&state{tracer: otel.Tracer("github.com/hollis-labs/substrate/modules/telemetry"), rec: rec})
	return nil
}

// Close flushes and stops the exporters. Apply may start them again.
func (c *Controller) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopLocked()
	c.applied = false
}

func (c *Controller) stopLocked() {
	c.cur.Store(nil)
	if c.shutdown == nil {
		return
	}
	if err := hotel.ShutdownWithTimeout(c.shutdown, flushTimeout); err != nil {
		slog.Warn("telemetry: flush on stop", "err", err)
	}
	c.shutdown = nil
	// Spans started elsewhere after this go nowhere, instead of to a stopped exporter.
	otel.SetTracerProvider(noop.NewTracerProvider())
}

// Middleware wraps next: a server span and a hollis.http.request point per request. route
// names the pattern that serves a request (httphost supplies it); nil labels by the first path
// segment. With telemetry off the request goes straight to next.
func (c *Controller) Middleware(next http.Handler, route func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := c.cur.Load()
		if s == nil {
			next.ServeHTTP(w, r)
			return
		}
		pattern := ""
		if route != nil {
			pattern = route(r)
		}
		rt := Route(pattern, r.URL.Path)
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := s.tracer.Start(ctx, r.Method+" "+rt,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.request.method", r.Method),
				attribute.String("http.route", rt),
			))
		defer span.End()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(sw, r.WithContext(ctx))
		span.SetAttributes(attribute.Int("http.response.status_code", sw.status))
		if sw.status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(sw.status))
		}
		s.rec.HTTPRequest(ctx, rt, sw.status, time.Since(start))
	})
}

// Route is the bounded route label: pattern without its method and host ("GET
// example.com/api/x/{id}" is "/api/x/{id}"), or, with no pattern, "/<first path segment>".
func Route(pattern, path string) string {
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		pattern = strings.TrimSpace(pattern[i+1:])
	}
	if pattern != "" && !strings.HasPrefix(pattern, "/") {
		if i := strings.IndexByte(pattern, '/'); i >= 0 {
			pattern = pattern[i:]
		} else {
			pattern = ""
		}
	}
	if pattern != "" {
		return pattern
	}
	seg := strings.TrimPrefix(path, "/")
	if i := strings.IndexByte(seg, '/'); i >= 0 {
		seg = seg[:i]
	}
	return "/" + seg
}

// Parse reads the "telemetry" config block for app, filling what is absent from the
// environment as the package comment says.
func Parse(app string, raw any) (Config, error) {
	cfg := Config{RuntimeMetrics: true}
	m, ok := raw.(map[string]any)
	if raw != nil && !ok {
		return cfg, fmt.Errorf("telemetry: expected a map, got %T", raw)
	}
	for k := range m {
		switch k {
		case "enabled", "endpoint", "environment", "runtime_metrics":
		default:
			return cfg, fmt.Errorf("telemetry.%s: unknown key", k)
		}
	}
	prefix := EnvPrefix(app)
	switch v := m["enabled"].(type) {
	case nil:
		cfg.Enabled = hotel.EnabledFromEnv(prefix + "_OTEL_ENABLED")
	case bool:
		cfg.Enabled = v
	default:
		return cfg, fmt.Errorf("telemetry.enabled: expected a boolean, got %T", v)
	}
	switch v := m["runtime_metrics"].(type) {
	case nil:
	case bool:
		cfg.RuntimeMetrics = v
	default:
		return cfg, fmt.Errorf("telemetry.runtime_metrics: expected a boolean, got %T", v)
	}
	for _, k := range []string{"endpoint", "environment"} {
		switch v := m[k].(type) {
		case nil:
		case string:
			v = strings.TrimSpace(v)
			if k == "endpoint" {
				cfg.Endpoint = v
			} else {
				cfg.Environment = v
			}
		default:
			return cfg, fmt.Errorf("telemetry.%s: expected a string, got %T", k, v)
		}
	}
	if cfg.Environment == "" {
		cfg.Environment = hotel.EnvironmentFromEnv(prefix+"_ENV", "development")
	}
	return cfg, cfg.Validate()
}

// EnvPrefix is app in upper case with every character other than a letter or digit an
// underscore: "cerberus-substrate" is "CERBERUS_SUBSTRATE".
func EnvPrefix(app string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, app)
}

// Version is the running binary's module version, else its VCS revision (12 characters),
// else "dev".
func Version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 12 {
			return s.Value[:12]
		}
	}
	return "dev"
}

// statusWriter records the status and keeps streaming working: Flush and Hijack pass through,
// and Unwrap serves http.ResponseController.
type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status, w.wroteHeader = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	w.wroteHeader = true
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if !w.wroteHeader {
		w.status, w.wroteHeader = http.StatusSwitchingProtocols, true
	}
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
