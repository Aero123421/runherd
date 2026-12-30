package store

import (
	"context"
	"time"

	"runherd/internal/api"
)

const schemaAuth = `
CREATE TABLE tokens (id TEXT PRIMARY KEY, doc TEXT NOT NULL, hash TEXT NOT NULL UNIQUE);
CREATE TABLE sessions (id TEXT PRIMARY KEY, doc TEXT NOT NULL, expires_at BIGINT NOT NULL);
`

// Token is an API token.
type Token struct {
	api.Token
	Hash string
}

// Session is a signed-in browser. Its ID is the hash of the cookie.
type Session struct {
	ID        string
	User      string
	Name      string
	Role      api.Role
	Targets   []string
	CSRF      string
	CreatedAt time.Time
	ExpiresAt time.Time
}

var tokens = table[Token]{"tokens", func(v *Token) string { return v.ID }, []string{"hash"}, func(v *Token) []any { return []any{v.Hash} }}
var sessions = table[Session]{"sessions", func(v *Session) string { return v.ID }, []string{"expires_at"}, func(v *Session) []any { return []any{ms(v.ExpiresAt)} }}

func (s *Store) Tokens(ctx context.Context) ([]*Token, error) {
	return tokens.list(ctx, s, s.db, "ORDER BY id")
}
func (s *Store) TokenByHash(ctx context.Context, hash string) (*Token, error) {
	return tokens.get(ctx, s, s.db, "hash = ?", hash)
}
func (s *Store) PutToken(ctx context.Context, t *Token) error { return tokens.put(ctx, s, s.db, t) }
func (s *Store) DeleteToken(ctx context.Context, id string) error {
	n, err := tokens.delete(ctx, s, s.db, "id = ?", id)
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}
func (s *Store) Session(ctx context.Context, id string) (*Session, error) {
	v, err := sessions.get(ctx, s, s.db, "id = ?", id)
	if err == nil && !s.now().Before(v.ExpiresAt) {
		return nil, ErrNotFound
	}
	return v, err
}
func (s *Store) PutSession(ctx context.Context, v *Session) error {
	return sessions.put(ctx, s, s.db, v)
}
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := sessions.delete(ctx, s, s.db, "id = ?", id)
	return err
}
