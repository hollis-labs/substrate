package connections

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/hollis-labs/substrate/apierr"
	"github.com/hollis-labs/substrate/module"
	"github.com/hollis-labs/substrate/modules/database"
	"github.com/hollis-labs/substrate/modules/identity"
	"github.com/hollis-labs/substrate/servicedoc"
	"github.com/hollis-labs/substrate/ui"
)

//go:embed ui.json
var uiJSON []byte

type mod struct{}

func init()                            { module.Register(mod{}) }
func (mod) Name() string               { return "connections" }
func (mod) UI() ui.Contribution        { return ui.MustParse(uiJSON) }
func (mod) Stop(context.Context) error { return nil }

type discoveryInput struct {
	URL string `json:"url"`
}
type targetStatus struct {
	Name      string   `json:"name"`
	Audience  string   `json:"audience"`
	Scopes    []string `json:"scopes"`
	Status    string   `json:"status"`
	LastMint  int64    `json:"last_mint,omitempty"`
	ExpiresAt int64    `json:"expires_at,omitempty"`
}

func (m mod) Start(ctx context.Context, app *module.App) error {
	db := database.From(app)
	if db == nil {
		return errors.New("connections requires database")
	}
	targets, err := openTargets(ctx, db)
	if err != nil {
		return err
	}
	ownerOnly := func(next http.HandlerFunc) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			svc := identity.From(app)
			token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if svc == nil || !bearer {
				apierr.Write(w, 401, "session_required", "Sign in as the app owner.", nil)
				return
			}
			principal, err := svc.Verify(r.Context(), token)
			if err != nil || !principal.Verified || principal.SessionID == "" || !principal.HasScope(app.Name+".admin") {
				apierr.Write(w, 403, "owner_required", "An owner session is required.", nil)
				return
			}
			userID, isUser := strings.CutPrefix(principal.ID, "user:")
			role, err := svc.Role(r.Context(), userID)
			if !isUser || err != nil || role != identity.RoleOwner {
				apierr.Write(w, 403, "owner_required", "An owner session is required.", nil)
				return
			}
			next(w, r)
		})
	}
	return module.AddRoutes(app, m.UI(), map[string]http.Handler{
		"GET /api/connections": module.JSONRoute(ownerOnly(func(w http.ResponseWriter, r *http.Request) {
			all, err := targets.list(r.Context())
			if err != nil {
				apierr.Write(w, 500, "store_unavailable", "Unable to read connections.", nil)
				return
			}
			items := make([]targetStatus, 0, len(all))
			for _, t := range all {
				items = append(items, targetStatus{t.Name, t.Audience, t.Scopes, t.Status, t.LastMint, t.ExpiresAt})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(items)
		}), nil, []targetStatus{}),
		"POST /api/connections/discover": module.JSONRoute(ownerOnly(func(w http.ResponseWriter, r *http.Request) {
			var in discoveryInput
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&in); err != nil {
				apierr.Write(w, 400, "invalid_request", "Enter a service URL.", nil)
				return
			}
			result, err := Discover(r.Context(), in.URL, nil)
			if err != nil {
				apierr.Write(w, 422, "discovery_failed", "Unable to read a valid service manifest at that address.", nil)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(result)
		}), discoveryInput{}, servicedoc.Manifest{}),
	})
}
