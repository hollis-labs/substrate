// Package identity lets an app be its own identity provider: the mechanism for
// accounts, sign-in, sessions, API keys, app-to-app pairing and token minting,
// so an app stands alone and decides how far to integrate with others. The app
// owns the users and the policy; this module supplies the machinery.
//
// What it gives an app
//
//	people    first-run setup (the owner: offline, or through a single-use setup
//	          link), users with a role in a space (owner, admin, member, guest;
//	          roles grant scopes, see roles.go), password sign-in and sign-out,
//	          password change, profile, session list and revoke. Browsers keep a
//	          session cookie; Middleware turns it into the bearer the guard reads.
//	machines  API keys with scopes and audiences (rotated with an overlap, see
//	          keyrotate.go, or imported under their existing hashes from a libs
//	          static-key file such as Cerberus Outpost's, see keyimport.go),
//	          pairing codes another app
//	          redeems for a key, and POST /api/token, which trades a key or a
//	          session for a short-lived EdDSA JWT. That endpoint has Tether's
//	          mint shape, so a client configures auth.mint_url at it.
//	trust     GET /api/identity/jwks publishes the signing key. Another app trusts
//	          this one by setting its auth.jwks_url to it; this app can equally
//	          trust any other issuer by setting auth.jwks_url, or none.
//
// Sessions, API keys and local JWTs are accepted by the app's auth guard through
// auth.AddVerifier, in whatever mode the guard is in. Selecting this module in
// enforce mode needs no other verifier.
//
// Config under "identity" (the block must exist, even empty, when the module is
// selected; the auth module reads its presence):
//
//	key_file:        Ed25519 signing key (PEM), created 0600 on first start.
//	                 Default "identity-signing.key" in the working directory. A
//	                 public JWKS is written beside it ("<key_file>.jwks.json").
//	                 One issuer per database: when key_file does not exist but the
//	                 database already holds users or API keys, start refuses to
//	                 create a key (it would be a second issuer) and names key_file.
//	allow_new_signing_key: true lets that one start create the key anyway (the key
//	                 is truly lost, or a new issuer is intended). Default false; a
//	                 database with no identity rows creates its key without it.
//	issuer:          the iss claim. Default: the app name.
//	audience:        the aud of tokens for this app. Default: the app name.
//	session_ttl:     absolute session life. Default "720h".
//	token_ttl:       default token life. Default "15m"; the most a caller may ask is 1h.
//	min_password:    minimum password length. Default 12.
//	bcrypt_cost:     password hashing cost. Default 12.
//	secure_cookies:  "auto" (default: secure when the request arrived over TLS or
//	                 trusted_proxy is set and says https), "always" or "never".
//	trusted_proxy:   true to believe a single X-Forwarded-Proto from a local TLS proxy (a loopback
//	                 peer; package forwarded, the rule httphost.Harden shares).
//	retired_key_ttl: how long a rotated-out signing key stays published and
//	                 verifies. Default and minimum "70m" (the longest token life
//	                 plus ten minutes); a lower value refuses to start.
//	setup:           "offline" (default) or "http". Under "offline" POST /api/setup is
//	                 always refused (403 setup_offline): the owner is created with
//	                 "<app> identity setup" before the service starts. "http" keeps the
//	                 first-run setup over HTTP, for local development only.
//	allowed_origins: extra exact origins whose cookie-authenticated writes are
//	                 accepted; the request's own origin always is.
//	public_url:      where people reach the app ("https://app.example.com"): its origin
//	                 is accepted like the request's own, an https one makes cookies
//	                 Secure, and its host is the WebAuthn relying party for passkeys
//	                 (passkeys need https, or http on localhost). Behind a TLS proxy set
//	                 it to the proxy's public address.
//	trusted_proxies: CIDRs of TLS-terminating proxies whose single X-Forwarded-Proto:
//	                 https is believed (cookies Secure). trusted_proxy: true is the
//	                 loopback case. Nobody else's forwarded headers count.
//	passkeys:        false turns passkeys off even with a secure public_url.
//	cookie_name:     the session cookie's name (letters, digits, "_", "-", "."; at most
//	                 64). Default: "<app>_session" when nothing tells this copy of the app
//	                 from another; otherwise "<app>_<8 hex>_session", the hex the start of
//	                 the SHA-256 of the instance discriminator: public_url (lower-cased)
//	                 when it is set, else "port:<port>" when httphost.addr names a port
//	                 other than httphost's default 8080. Cookies ignore the port (RFC 6265
//	                 §8.5), so two copies of one app on one host shared a single cookie and
//	                 signed each other out. Both inputs are config, so a restart keeps the
//	                 name; changing public_url or the port changes it (people sign in again).
//	require_second_factor: roles (e.g. [owner, admin]) whose accounts must have TOTP or a
//	                 passkey; until they do, their sessions carry no scopes (totp.go).
//
// Signing-key rotation: POST /api/identity/signing-key/rotate (scope
// "<app>.admin", body {"compromised": bool}) swaps the signing key in the
// running process; GET /api/identity/signing-key reports the active and retired
// keys. The old key stays in the published set and keeps verifying until
// retired_key_ttl has passed, so no token dies before its own exp, unless
// "compromised" is set, which drops it at once. Single process per key_file.
// Boot hooks (boot.Options) must not register modules; nothing here does.
//
// Strict-mode extras (passkeys, signed operation approval) are not here; they
// belong to a later, opt-in layer on the same users and sessions.
package identity

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	libauth "github.com/hollis-labs/libs/security/auth"

	"github.com/hollis-labs/substrate/forwarded"
	"github.com/hollis-labs/substrate/module"
	"github.com/hollis-labs/substrate/modules/auth"
	"github.com/hollis-labs/substrate/modules/cli"
	"github.com/hollis-labs/substrate/modules/database"
	"github.com/hollis-labs/substrate/ui"
)

//go:embed ui.json
var uiJSON []byte

// Key under which the *Service is published.
const Key = "identity.service"

func init() { module.Register(&mod{}) }

type mod struct{ svc *Service }

func (*mod) Name() string { return "identity" }

// UI declares the identity routes with their scopes.
func (*mod) UI() ui.Contribution { return ui.MustParse(uiJSON) }

// From returns the service of a started identity module, or nil.
func From(app *module.App) *Service {
	v, _ := app.Value(Key)
	s, _ := v.(*Service)
	return s
}

// Service is the running identity module.
type Service struct {
	app *module.App
	db  db
	cfg config

	keys  atomic.Pointer[keyState] // the signing key ring; see keyring.go
	rot   sync.Mutex               // serialises rotation and pruning
	now   func() time.Time
	fault func(point string) error // test hook at rotation steps; nil in production

	limiter  *limiter
	keyWatch keyWatchers // see WatchKeys
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

type config struct {
	issuer, audience, cookie string
	sessionTTL, tokenTTL     time.Duration
	minPassword, cost        int
	secure                   string
	trustedProxy             bool
	proxies                  []netip.Prefix // trusted_proxies (and trusted_proxy: loopback)
	origins                  map[string]bool
	// publicURL is where people reach the app (public_url), "" when not set: its origin is
	// accepted, an https one makes cookies Secure, and its host is the WebAuthn RP ID.
	publicURL, publicOrigin, rpID string
	passkeys                      bool // WebAuthn is on (public_url set, a secure context, passkeys not false)
	keyFile                       string
	allowNewKey                   bool
	retiredTTL                    time.Duration
	setupHTTP                     bool // identity.setup: http
	// requireSecondFactor are roles whose accounts must have TOTP or a passkey.
	requireSecondFactor []string
}

const maxTokenTTL = time.Hour

func (m *mod) Start(ctx context.Context, app *module.App) error {
	cfg, err := parseConfig(app)
	if err != nil {
		return err
	}
	st := database.From(app)
	if st == nil {
		return errors.New("identity: needs the database module")
	}
	svc := &Service{app: app, db: db{st}, cfg: cfg, limiter: newLimiter(), now: time.Now}
	if err := svc.db.migrate(ctx); err != nil {
		return err
	}
	if err := svc.loadKey(); err != nil {
		return err
	}
	if err := auth.AddVerifier(app, svc); err != nil {
		return fmt.Errorf("identity: %w", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	svc.cancel = cancel
	svc.wg.Add(1)
	go svc.sweep(runCtx)
	m.svc = svc
	app.Set(Key, svc)
	cli.AddCommand(app, svc.cliCommand()) // the offline bootstrap; see cli.go
	return module.AddRoutes(app, m.UI(), svc.handlers())
}

func (m *mod) Stop(context.Context) error {
	if m.svc != nil && m.svc.cancel != nil {
		m.svc.cancel()
		m.svc.wg.Wait()
		m.svc = nil
	}
	return nil
}

func parseConfig(app *module.App) (config, error) {
	m, _ := app.Config["identity"].(map[string]any)
	if m == nil {
		return config{}, errors.New(`identity: add an "identity" block to the manifest config (it may be empty)`)
	}
	str := func(k, def string) string {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
		return def
	}
	dur := func(k, def string) (time.Duration, error) {
		d, err := time.ParseDuration(str(k, def))
		if err != nil || d <= 0 {
			return 0, fmt.Errorf("identity: %s must be a positive duration", k)
		}
		return d, nil
	}
	num := func(k string, def int) int {
		if n, ok := m[k].(float64); ok && n > 0 {
			return int(n)
		}
		return def
	}
	c := config{
		issuer: str("issuer", app.Name), audience: str("audience", app.Name),
		keyFile:     str("key_file", "identity-signing.key"),
		minPassword: num("min_password", 12), cost: num("bcrypt_cost", 12), secure: str("secure_cookies", "auto"),
		origins: map[string]bool{},
	}
	c.trustedProxy, _ = m["trusted_proxy"].(bool)
	if c.trustedProxy {
		c.proxies = append(c.proxies, forwarded.Loopback...)
	}
	if l, ok := m["trusted_proxies"].([]any); ok {
		var list []string
		for _, v := range l {
			if s, ok := v.(string); ok {
				list = append(list, s)
			}
		}
		ps, err := forwarded.ParsePrefixes(list)
		if err != nil {
			return c, fmt.Errorf("identity: trusted_proxies: %w", err)
		}
		c.proxies = append(c.proxies, ps...)
	}
	if pu := strings.TrimRight(str("public_url", ""), "/"); pu != "" {
		u, err := url.Parse(pu)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" {
			return c, fmt.Errorf("identity: public_url %q must be http(s)://host[:port], with no path", pu)
		}
		c.publicURL, c.publicOrigin, c.rpID = pu, u.Scheme+"://"+u.Host, u.Hostname()
		c.origins[c.publicOrigin] = true
		// WebAuthn needs a secure context: https, or http on localhost.
		c.passkeys = u.Scheme == "https" || u.Hostname() == "localhost"
		if v, ok := m["passkeys"].(bool); ok && !v {
			c.passkeys = false
		}
	}
	c.allowNewKey, _ = m["allow_new_signing_key"].(bool)
	var err error
	if c.cookie, err = cookieName(app, str("cookie_name", ""), c.publicURL); err != nil {
		return c, err
	}
	if c.sessionTTL, err = dur("session_ttl", "720h"); err != nil {
		return c, err
	}
	if c.tokenTTL, err = dur("token_ttl", "15m"); err != nil {
		return c, err
	}
	if c.tokenTTL > maxTokenTTL {
		return c, errors.New("identity: token_ttl is at most 1h")
	}
	if c.retiredTTL, err = dur("retired_key_ttl", "70m"); err != nil {
		return c, err
	}
	if c.retiredTTL < minRetiredTTL {
		return c, fmt.Errorf("identity: retired_key_ttl %s is below the minimum %s (an hour of token life plus ten minutes of skew); a lower value would cut off live tokens", c.retiredTTL, minRetiredTTL)
	}
	if c.cost < 4 || c.cost > 14 {
		return c, errors.New("identity: bcrypt_cost must be between 4 and 14")
	}
	if l, ok := m["require_second_factor"].([]any); ok {
		for _, v := range l {
			r, _ := v.(string)
			if !ValidRole(r) {
				return c, fmt.Errorf("identity: require_second_factor: %q is not a role (owner, admin, member, guest)", v)
			}
			c.requireSecondFactor = append(c.requireSecondFactor, r)
		}
	}
	switch str("setup", "offline") {
	case "offline":
	case "http":
		c.setupHTTP = true
	default:
		return c, errors.New(`identity: setup must be "offline" or "http"`)
	}
	switch c.secure {
	case "auto", "always", "never":
	default:
		return c, errors.New(`identity: secure_cookies must be "auto", "always" or "never"`)
	}
	if l, ok := m["allowed_origins"].([]any); ok {
		for _, o := range l {
			if s, ok := o.(string); ok {
				c.origins[strings.TrimRight(s, "/")] = true
			}
		}
	}
	return c, nil
}

// ---- the verifier the guard consults ----

// Verify implements libauth.Verifier for sessions, API keys and local tokens.
func (s *Service) Verify(ctx context.Context, token string) (libauth.Principal, error) {
	now := s.now()
	switch {
	case strings.HasPrefix(token, sessionPrefix):
		sess, u, err := s.db.sessionByToken(ctx, strings.TrimPrefix(token, sessionPrefix), now)
		if err != nil {
			return libauth.Principal{}, libauth.ErrInvalidToken
		}
		s.db.touchSession(ctx, sess.ID, now)
		role, err := s.db.roleOf(ctx, s.db.st, u.ID)
		if err != nil {
			return libauth.Principal{}, err
		}
		scopes := effectiveScopes(s.app.Name, u.Scopes, role)
		if s.secondFactorRequired(ctx, u.ID, role) {
			scopes = []string{} // enough to enroll (the signed-in identity routes), nothing else
		}
		return libauth.Principal{Verified: true, ID: userPrincipal(u.ID), Kind: "user", Display: u.DisplayName,
			Scopes: scopes, Audience: s.cfg.audience, SessionID: sess.ID, ExpiresAt: sess.ExpiresAt}, nil
	case strings.HasPrefix(token, keyPrefix):
		c, err := s.db.credentialByToken(ctx, strings.TrimPrefix(token, keyPrefix), now)
		if err != nil {
			return libauth.Principal{}, libauth.ErrInvalidToken
		}
		scopes, live := s.boundByCreator(ctx, c)
		if !live {
			return libauth.Principal{}, libauth.ErrInvalidToken
		}
		// Parent is the person a key acts for ("user:<id>"), when a person made it: an app
		// attributes the key's work to them.
		var parent string
		if strings.HasPrefix(c.CreatedBy, "user:") {
			parent = c.CreatedBy
		}
		return libauth.Principal{Verified: true, ID: "key:" + c.ID, Kind: "service", Display: c.Name,
			Scopes: scopes, Audience: s.cfg.audience, TokenID: c.ID, ExpiresAt: c.ExpiresAt, Parent: parent}, nil
	}
	p, err := s.current().jwt.Verify(ctx, token)
	if err != nil {
		return p, err
	}
	// A token this app minted from one of its API keys (POST /api/token with the key: sub
	// "key:<id>") lives no longer than the key: once the key is revoked or past its expiry
	// (for a rotated key, the end of its overlap) the token is refused too, before its own
	// exp. One primary-key lookup. A "key:" subject with no row here came from another
	// issuer's principal and is left alone; so is every token this verifier does not accept
	// (other issuers are verified by the auth module, not here).
	if id, ok := strings.CutPrefix(p.ID, "key:"); ok {
		found, live, err := s.db.keyLive(ctx, id, now)
		if err != nil {
			return libauth.Principal{}, libauth.ErrUnavailable
		}
		if found && !live {
			return libauth.Principal{}, libauth.ErrInvalidToken
		}
	}
	return p, nil
}

const (
	sessionPrefix = "ses_"
	keyPrefix     = "key_"
)

func userPrincipal(id string) string { return "user:" + id }

// sweep drops expired and revoked rows now and then.
func (s *Service) sweep(ctx context.Context) {
	defer s.wg.Done()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.prune(); err != nil {
				slog.Warn("identity: pruning retired signing keys", "error", err)
			}
			if err := s.retireRotatedKeys(ctx); err != nil {
				slog.Warn("identity: retiring rotated API keys", "error", err)
			}
			cutoff := time.Now().Add(-24 * time.Hour).Unix()
			_, _ = s.db.st.ExecContext(ctx, s.db.q(`DELETE FROM identity_sessions WHERE expires_at < ? OR (revoked_at <> 0 AND revoked_at < ?)`), cutoff, cutoff)
			_, _ = s.db.st.ExecContext(ctx, s.db.q(`DELETE FROM identity_pairing_codes WHERE expires_at < ?`), cutoff)
			_, _ = s.db.st.ExecContext(ctx, s.db.q(`DELETE FROM identity_setup_tokens WHERE expires_at < ?`), cutoff)
			_, _ = s.db.st.ExecContext(ctx, s.db.q(`DELETE FROM identity_webauthn_challenges WHERE expires_at < ?`), time.Now().Unix())
			_, _ = s.db.st.ExecContext(ctx, s.db.q(`DELETE FROM identity_invites WHERE expires_at < ? AND used_at = 0`), cutoff)
		}
	}
}
