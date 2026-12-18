package identity

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"strings"

	"github.com/hollis-labs/substrate/module"
)

// defaultHTTPPort is httphost's default listen port (httphost.Serve's 127.0.0.1:8080). A
// listener on it, or no httphost.addr at all, tells one copy of an app from no other.
const defaultHTTPPort = "8080"

// cookieName is the session cookie's name: the configured cookie_name, else one derived from
// the app's instance discriminator (see the package comment, "cookie_name").
//
// The discriminator is public_url when it is set, since that is where people reach this copy;
// else the port of httphost.addr, since two copies on one host differ there and cookies do not
// (RFC 6265 §8.5). Both are read from config at start, so the name is the same on every
// restart of the same config. The host part of httphost.addr is left out: binding 127.0.0.1
// or 0.0.0.0 is the same copy to a browser.
func cookieName(app *module.App, configured, publicURL string) (string, error) {
	if configured != "" {
		if len(configured) > 64 || strings.Trim(configured, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.") != "" {
			return "", fmt.Errorf("identity: cookie_name %q may hold only letters, digits, \"_\", \"-\" and \".\", at most 64", configured)
		}
		return configured, nil
	}
	var disc string
	switch {
	case publicURL != "":
		disc = strings.ToLower(publicURL)
	default:
		if port := listenPort(app); port != "" && port != defaultHTTPPort {
			disc = "port:" + port
		}
	}
	if disc == "" {
		return app.Name + "_session", nil
	}
	sum := sha256.Sum256([]byte(disc))
	return app.Name + "_" + hex.EncodeToString(sum[:4]) + "_session", nil
}

// listenPort is the TCP port in httphost.addr, or "" when there is none (unset, a unix
// socket, or not host:port).
func listenPort(app *module.App) string {
	hc, _ := app.Config["httphost"].(map[string]any)
	addr, _ := hc["addr"].(string)
	if addr == "" || strings.HasPrefix(addr, "unix:") {
		return ""
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	return port
}

// CookieName is the name of the session cookie this app sets and reads.
func (s *Service) CookieName() string { return s.cfg.cookie }
