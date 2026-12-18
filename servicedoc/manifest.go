// Package servicedoc defines the public discovery document shared by a service
// publisher and its connection clients.
package servicedoc

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

const Path = "/.well-known/service.json"

type Scope struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Default     bool   `json:"default"`
}

// Pairing advertises the one-time code exchange at POST /api/pair on
// the configured mount. It never supplies a credential destination.
type Pairing struct {
	ExpectedScopes bool `json:"expected_scopes"`
}

type Manifest struct {
	Pairing   *Pairing `json:"pairing,omitempty"`
	Name      string   `json:"name"`
	Audience  string   `json:"audience"`
	BaseURL   string   `json:"base_url"`
	PublicURL string   `json:"public_url"`
	Scopes    []Scope  `json:"scopes"`
	OpenAPI   string   `json:"openapi"`
}

// ServiceURL accepts path-based gateways. Plain HTTP is for loopback development.
func ServiceURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid service URL")
	}
	loopback := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
		return nil, errors.New("service URL requires HTTPS")
	}
	return u, nil
}

func (m Manifest) Validate() error {
	if strings.TrimSpace(m.Name) == "" || strings.TrimSpace(m.Audience) == "" || m.Scopes == nil {
		return errors.New("service manifest requires name, audience and scopes")
	}
	for _, raw := range []string{m.BaseURL, m.PublicURL} {
		if _, err := ServiceURL(raw); err != nil {
			return err
		}
	}
	if m.OpenAPI != "" {
		if _, err := ServiceURL(m.OpenAPI); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, s := range m.Scopes {
		if s.ID == "" || strings.ContainsAny(s.ID, " \t\n\r*") || seen[s.ID] {
			return fmt.Errorf("service manifest contains an invalid or duplicate scope")
		}
		seen[s.ID] = true
	}
	return nil
}
