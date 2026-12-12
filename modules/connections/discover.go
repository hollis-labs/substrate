package connections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hollis-labs/substrate/servicedoc"
	"io"
	"net/http"
	"strings"
	"time"
)

// Discovery runs before enrollment. Never use a target's authenticated client,
// send cookies, or follow a redirect to another origin.
func Discover(ctx context.Context, base string, transport http.RoundTripper) (*servicedoc.Manifest, error) {
	u, err := servicedoc.ServiceURL(strings.TrimSpace(base))
	if err != nil {
		return nil, err
	}
	u = u.JoinPath(servicedoc.Path)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	client := http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("connections: service discovery returned HTTP %d", resp.StatusCode)
	}
	const max = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if len(body) > max {
		return nil, errors.New("connections: service manifest exceeds 1 MiB")
	}
	var manifest servicedoc.Manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return nil, errors.New("connections: invalid service manifest JSON")
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	return &manifest, nil
}
