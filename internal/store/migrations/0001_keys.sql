-- API keys. Only a SHA-256 of the secret is stored; the secret itself never is.
-- Timestamps are UTC, RFC 3339 with nanoseconds; NULL means "not set".
CREATE TABLE api_keys (
    id           TEXT PRIMARY KEY,
    secret_hash  BLOB NOT NULL,
    name         TEXT NOT NULL,
    team         TEXT NOT NULL DEFAULT '',
    default_repo TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL,
    expires_at   TEXT,
    revoked_at   TEXT,
    last_used_at TEXT
);
