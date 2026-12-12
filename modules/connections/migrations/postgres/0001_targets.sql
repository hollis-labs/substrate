-- +goose Up
CREATE TABLE connections_targets (
  name TEXT PRIMARY KEY,
  manifest_url TEXT NOT NULL,
  audience TEXT NOT NULL,
  scopes TEXT NOT NULL,
  status TEXT NOT NULL,
  parent_ref TEXT NOT NULL,
  grant_id TEXT NOT NULL,
  last_mint BIGINT NOT NULL,
  expires_at BIGINT NOT NULL,
  revision BIGINT NOT NULL
);

-- +goose Down
DROP TABLE connections_targets;
