-- API keys (package keys owns this table). Only the SHA-256 of a key is
-- stored, and a key is found by it. prefix is the key's first 12
-- characters: it only helps a person tell keys apart in a list.
CREATE TABLE api_keys (
	id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	name         TEXT NOT NULL,
	prefix       TEXT NOT NULL,
	sha256       BYTEA NOT NULL UNIQUE,
	scope        TEXT NOT NULL CHECK (scope IN ('read', 'write', 'admin')),
	created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
	last_used_at TIMESTAMPTZ,
	revoked_at   TIMESTAMPTZ
);
