-- +goose Up
-- API key rotation: a successor key names the key it replaces, and the replaced key names its
-- successor (so it is rotated once). The replaced key's overlap end is its expires_at. Additive:
-- existing rows get '' (never rotated) and keep verifying exactly as before.
ALTER TABLE identity_credentials ADD COLUMN replaces TEXT NOT NULL DEFAULT '';
ALTER TABLE identity_credentials ADD COLUMN replaced_by TEXT NOT NULL DEFAULT '';

-- +goose Down
-- No down migration: identity data is not dropped by a downgrade.
