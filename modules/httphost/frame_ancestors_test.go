package httphost_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/hollis-labs/substrate/modules/httphost"
)

func TestFrameAncestorsPolicy(t *testing.T) {
	app, stop := serveApp(t, `{"httphost":{"frame_ancestors":["https://App.Example/","https://app.example","http://localhost:8080"],"access_log":true}}`)
	defer stop()

	h, err := httphost.Handler(app, httphost.Options{Mounts: []httphost.Mount{
		{Pattern: "/own-policy", Open: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
			w.WriteHeader(http.StatusAccepted)
		})},
		{Pattern: "/stream", Open: true, Raw: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("flush: %v", err)
			}
		})},
		{Pattern: "/empty", Open: true, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})},
	}})
	if err != nil {
		t.Fatal(err)
	}

	const configured = "frame-ancestors https://app.example http://localhost:8080"
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"/", []string{configured}},
		{"/healthz", []string{configured}},
		{"/empty", []string{configured}},
		{"/stream", []string{configured}},
		{"/own-policy", []string{"default-src 'self'; frame-ancestors 'none'", configured}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if got := w.Result().Header.Values("Content-Security-Policy"); !slices.Equal(got, tc.want) {
				t.Errorf("CSP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFrameAncestorsInvalidConfig(t *testing.T) {
	for _, value := range []string{
		`"https://app.example"`,
		`[3]`,
		`["https://*.example"]`,
		`["https://app.example:*"]`,
		`["https://app.example:0"]`,
		`["https://app.example:65536"]`,
		`["https://app.example/route"]`,
		`["https://app.example//"]`,
		`["https://app.example?"]`,
		`["https://app.example#"]`,
		`["https://user@app.example"]`,
		`["https://app.example https://other.example"]`,
		`["https://app.example;frame-ancestors *"]`,
		`["https://app.example\r\n"]`,
	} {
		t.Run(value, func(t *testing.T) {
			app, stop := serveApp(t, `{"httphost":{"frame_ancestors":`+value+`}}`)
			defer stop()
			if _, err := httphost.Handler(app, httphost.Options{}); err == nil || !strings.Contains(err.Error(), "httphost.frame_ancestors") {
				t.Fatalf("expected config error, got %v", err)
			}
		})
	}
}

func TestFrameAncestorsOptIn(t *testing.T) {
	for _, cfg := range []string{`{}`, `{"httphost":{"frame_ancestors":[]}}`} {
		app, stop := serveApp(t, cfg)
		t.Cleanup(stop)
		h, err := httphost.Handler(app, httphost.Options{})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if got := w.Result().Header.Values("Content-Security-Policy"); len(got) != 0 {
			t.Errorf("CSP with %s = %q, want no policy", cfg, got)
		}
	}
}
