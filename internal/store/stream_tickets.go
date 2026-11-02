package store

import (
	"context"
	"database/sql"
	"errors"
)

// Stream tickets are stored only as digests, so every server can validate
// Range requests and revocations without sharing process memory.
func (s *Store) SaveStreamTicket(ctx context.Context, digest, trackRef, identityID string, expiresAt int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO stream_tickets (token_hash, track_ref, identity_id, expires_at) VALUES (?, ?, ?, ?)`,
		digest, trackRef, identityID, expiresAt)
	return err
}

func (s *Store) HasStreamTicket(ctx context.Context, digest, trackRef string, now int64) (bool, error) {
	var found int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM stream_tickets WHERE token_hash = ? AND track_ref = ? AND expires_at > ?`,
		digest, trackRef, now).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) DeleteStreamTicketsForTrack(ctx context.Context, trackRef string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stream_tickets WHERE track_ref = ?`, trackRef)
	return err
}

func (s *Store) PruneStreamTickets(ctx context.Context, now int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stream_tickets WHERE expires_at <= ?`, now)
	return err
}
