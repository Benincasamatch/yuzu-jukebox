-- +goose Up
ALTER TABLE sessions ADD COLUMN renewal_ttl_ms INTEGER NOT NULL DEFAULT 0;

CREATE TABLE stream_tickets (
    token_hash TEXT PRIMARY KEY,
    track_ref TEXT NOT NULL,
    identity_id TEXT NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE INDEX idx_stream_tickets_track ON stream_tickets(track_ref);
CREATE INDEX idx_stream_tickets_expiry ON stream_tickets(expires_at);

-- +goose Down
DROP TABLE stream_tickets;
ALTER TABLE sessions DROP COLUMN renewal_ttl_ms;
