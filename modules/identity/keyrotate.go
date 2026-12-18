package identity

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/hollis-labs/substrate/apierr"
)

// Key rotation with overlap: a successor key replaces a live one, and the old key keeps
// verifying for an overlap so the holder can switch without a gap.
//
//	POST /api/identity/keys/{id}/rotate     {overlap_minutes} -> 201 {key, credential, replaced}  ({app}.admin)
//	POST /api/identity/me/keys/{id}/rotate  the same, for a key the signed-in caller made
//
// The successor has the predecessor's name, scopes, audiences and created_by, the same
// lifetime (from now) when the predecessor had one, and Replaces naming the predecessor. Its
// secret is returned once. The predecessor gets ReplacedBy and stays valid until now+overlap
// (or its own earlier expiry); an overlap of 0 leaves it valid until it is revoked. After the
// overlap it fails verification at once (and so does every token minted from it, see
// Service.Verify); the hourly sweep then marks it revoked and reports KeyRevoked.

// MaxRotateOverlap is the longest overlap a rotation may ask for.
const MaxRotateOverlap = 366 * 24 * time.Hour

// RotateKey replaces the live key id with a successor and returns the successor's key string
// (shown once) and record. The old key stays valid for overlap (0: until it is revoked).
// Unknown id: ErrNotFound. A revoked, expired or already rotated key: ErrKeyNotLive. Like
// CreateKey it takes no principal and checks no scope; the HTTP routes keep their guard.
// KeyCreated is reported for the successor.
func (s *Service) RotateKey(ctx context.Context, id string, overlap time.Duration) (string, Credential, error) {
	_, succ, key, err := s.rotateKey(ctx, id, overlap)
	return key, succ, err
}

func (s *Service) rotateKey(ctx context.Context, id string, overlap time.Duration) (Credential, Credential, string, error) {
	if strings.TrimSpace(id) == "" {
		return Credential{}, Credential{}, "", ErrNotFound
	}
	if overlap < 0 || overlap > MaxRotateOverlap {
		return Credential{}, Credential{}, "", errors.New("identity: overlap must be between 0 and 366 days")
	}
	now := s.now().UTC().Truncate(time.Second)
	var until time.Time
	if overlap > 0 {
		until = now.Add(overlap)
	}
	pred, succ, key, err := s.db.rotateCredential(ctx, id, now, until, func(p Credential) (Credential, string) {
		c := Credential{ID: newID("k_"), Name: p.Name, Scopes: p.Scopes, Audiences: p.Audiences, CreatedBy: p.CreatedBy, CreatedAt: now}
		if !p.ExpiresAt.IsZero() {
			c.ExpiresAt = now.Add(p.ExpiresAt.Sub(p.CreatedAt))
		}
		return c, randomString(32)
	})
	if err != nil {
		return Credential{}, Credential{}, "", err
	}
	s.emitKey(KeyCreated, succ, firstNonEmptyStr(actor(ctx), succ.CreatedBy))
	return pred, succ, keyPrefix + key, nil
}

// retireRotatedKeys marks revoked the rotated keys whose overlap has ended and reports
// KeyRevoked for each (by ""). The sweep runs it hourly; verification does not wait for it.
func (s *Service) retireRotatedKeys(ctx context.Context) error {
	done, err := s.db.retireRotated(ctx, s.now())
	for _, c := range done {
		s.emitKey(KeyRevoked, c, "")
	}
	return err
}

type rotateRequest struct {
	OverlapMinutes int `json:"overlap_minutes"`
}

func (s *Service) rotateKeyHandler(w http.ResponseWriter, r *http.Request) {
	s.serveRotate(w, r, r.PathValue("id"))
}

func (s *Service) myKeysRotate(w http.ResponseWriter, r *http.Request) {
	_, principal, ok := s.sessionUser(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	c, _, err := s.db.credentialByID(r.Context(), s.db.st, id)
	if errors.Is(err, ErrNotFound) || (err == nil && c.CreatedBy != principal) {
		notFound(w)
		return
	}
	if err != nil {
		failed(w)
		return
	}
	s.serveRotate(w, r, id)
}

func (s *Service) serveRotate(w http.ResponseWriter, r *http.Request, id string) {
	var in rotateRequest
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	if in.OverlapMinutes < 0 || time.Duration(in.OverlapMinutes)*time.Minute > MaxRotateOverlap {
		bad(w, "overlap_minutes is 0 (the old key stays until revoked) to 527040 (366 days)")
		return
	}
	pred, succ, key, err := s.rotateKey(r.Context(), id, time.Duration(in.OverlapMinutes)*time.Minute)
	switch {
	case errors.Is(err, ErrNotFound):
		notFound(w)
	case errors.Is(err, ErrKeyNotLive):
		apierr.Write(w, http.StatusConflict, "key_not_live", "the key is revoked, expired or already rotated", nil)
	case err != nil:
		failed(w)
	default:
		writeJSON(w, http.StatusCreated, map[string]any{"key": key, "credential": succ, "replaced": pred})
	}
}
