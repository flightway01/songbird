-- Compute pool: invites, machines and models. Invite tokens are stored only
-- as a SHA-256. Timestamps are UTC, RFC 3339 with nanoseconds; NULL means
-- "not set".
CREATE TABLE pool_invites (
    token_hash BLOB PRIMARY KEY,
    name       TEXT NOT NULL DEFAULT '',
    approve    INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    used_at    TEXT,
    used_by    TEXT NOT NULL DEFAULT ''
);

CREATE TABLE pool_machines (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL DEFAULT '',
    hostname     TEXT NOT NULL DEFAULT '',
    class        TEXT NOT NULL DEFAULT 'server',
    status       TEXT NOT NULL,
    created_at   TEXT NOT NULL,
    approved_at  TEXT,
    revoked_at   TEXT,
    cert_serial  TEXT NOT NULL DEFAULT '',
    cert_expires TEXT,
    last_seen    TEXT
);

CREATE TABLE pool_models (
    name       TEXT PRIMARY KEY,
    sha256     TEXT NOT NULL,
    size       INTEGER NOT NULL,
    path       TEXT NOT NULL,
    created_at TEXT NOT NULL
);
