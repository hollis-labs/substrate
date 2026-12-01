package httphost

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Restrict sources to the exact HTTP(S) origin form of a CSP host-source.
var frameOrigin = regexp.MustCompile(`^(?:[Hh][Tt][Tt][Pp][Ss]?)://[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.?(?::([0-9]+))?$`)

func frameAncestorsPolicy(cfg map[string]any) (string, error) {
	origins, err := strList(cfg, "frame_ancestors")
	if err != nil || len(origins) == 0 {
		return "", err
	}
	sources := make([]string, 0, len(origins))
	for _, origin := range origins {
		source := strings.TrimSuffix(origin, "/")
		match := frameOrigin.FindStringSubmatch(source)
		if match == nil {
			return "", fmt.Errorf("httphost.frame_ancestors: %q must be an HTTP(S) origin without a wildcard or path", origin)
		}
		if match[1] != "" {
			port, err := strconv.ParseUint(match[1], 10, 16)
			if err != nil || port == 0 {
				return "", fmt.Errorf("httphost.frame_ancestors: %q has an invalid port", origin)
			}
			source = strings.TrimSuffix(source, match[1]) + strconv.FormatUint(port, 10)
		}
		source = strings.ToLower(source)
		if !slices.Contains(sources, source) {
			sources = append(sources, source)
		}
	}
	return "frame-ancestors " + strings.Join(sources, " "), nil
}

func withFrameAncestors(next http.Handler, policy string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fw := &framePolicyWriter{ResponseWriter: w, policy: policy}
		next.ServeHTTP(fw, r)
		fw.addPolicy()
	})
}

type framePolicyWriter struct {
	http.ResponseWriter
	policy string
}

func (w *framePolicyWriter) addPolicy() {
	if w.policy != "" {
		// A separate CSP policy is enforced alongside the app's own policies.
		w.Header().Add("Content-Security-Policy", w.policy)
		w.policy = ""
	}
}

func (w *framePolicyWriter) WriteHeader(status int) {
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.addPolicy()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *framePolicyWriter) Write(b []byte) (int, error) {
	w.addPolicy()
	return w.ResponseWriter.Write(b)
}

func (w *framePolicyWriter) Flush() { _ = w.FlushError() }

func (w *framePolicyWriter) FlushError() error {
	w.addPolicy()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *framePolicyWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *framePolicyWriter) Push(target string, opts *http.PushOptions) error {
	if pusher, ok := w.ResponseWriter.(http.Pusher); ok {
		return pusher.Push(target, opts)
	}
	return http.ErrNotSupported
}

func (w *framePolicyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
