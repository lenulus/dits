CREATE TABLE IF NOT EXISTS actor_names (
    actor_id   TEXT PRIMARY KEY,
    name       TEXT NOT NULL,
    public_key TEXT NOT NULL,
    named_at   INTEGER NOT NULL, -- Unix time in nanoseconds
    signature  BLOB NOT NULL
);
