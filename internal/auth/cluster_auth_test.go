package auth

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/youwenqwq/yuzu-jukebox/internal/store"
)

func TestSessionsAndTicketsAcrossManagers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.db")
	st, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	peerStore, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peerStore.Close() })

	a := NewManager("", st)
	b := NewManager("", peerStore)
	token := a.IssueSession(Identity{
		ID: "alice", Name: "Alice", Kind: "guest", Roles: []string{RoleListener},
	})
	if token == "" {
		t.Fatal("session issue failed")
	}
	if id, err := b.Session(token); err != nil || id.ID != "alice" {
		t.Fatalf("session issued after peer startup: id=%+v err=%v", id, err)
	}

	streamTicket := a.IssueTicket("alice", "local:one")
	if streamTicket == "" {
		t.Fatal("ticket issue failed")
	}
	if err := b.ValidateTicket(streamTicket, "local:one"); err != nil {
		t.Fatalf("peer rejected ticket: %v", err)
	}
	if err := b.ValidateTicket(streamTicket, "local:two"); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("ticket accepted for wrong track: %v", err)
	}
	b.RevokeTrack("local:one")
	if err := a.ValidateTicket(streamTicket, "local:one"); !errors.Is(err, ErrTicketInvalid) {
		t.Fatalf("ticket accepted after peer revocation: %v", err)
	}

	b.Revoke(token)
	if _, err := a.Session(token); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("session accepted after peer revocation: %v", err)
	}

	shortToken, _, err := a.IssueSessionWithTTL(Identity{ID: "alice"}, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Session(shortToken); err != nil {
		t.Fatalf("peer rejected short session: %v", err)
	}
	if got := b.sessions[sessionTokenDigest(shortToken)].renewalTTL; got != 15*time.Minute {
		t.Fatalf("peer changed short session renewal TTL: %v", got)
	}
}
