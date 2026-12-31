package store

import (
	"context"
	"slices"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

const schemaAuth = `
CREATE TABLE tokens (id TEXT PRIMARY KEY, doc TEXT NOT NULL, hash TEXT NOT NULL UNIQUE);
CREATE TABLE sessions (id TEXT PRIMARY KEY, doc TEXT NOT NULL, expires_at BIGINT NOT NULL);
`

const (
	sqliteOIDCSubExpr = `json_extract(doc, '$.OIDCSubject')`
	sqliteOIDCSIDExpr = `json_extract(doc, '$.OIDCSID')`
	pgOIDCSubExpr     = `substring(doc FROM '"OIDCSubject":"([A-Za-z0-9_-]{1,128})"')`
	pgOIDCSIDExpr     = `substring(doc FROM '"OIDCSID":"([A-Za-z0-9_-]{1,128})"')`
)

func isIndexedOIDCKey(k string) bool {
	if len(k) == 0 || len(k) > 128 {
		return false
	}
	for i := range len(k) {
		c := k[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// Token is an API token.
type Token struct {
	api.Token
	Hash string
}

// Session is a signed-in browser. It says who signed in; what they may do is
// looked up on every request.
type Session struct {
	ID           string    // hash of the cookie
	Name         string    // as in the audit log
	Email        string    // empty unless the identity provider has verified it
	Groups       []string  // as the identity provider told
	Link         bool      // signed in with a one-time link, which makes an administrator
	OIDCProvider string    `json:",omitempty"` // opaque hash of issuer and client ID
	OIDCSubject  string    `json:",omitempty"` // opaque hash of provider and subject
	OIDCSID      string    `json:",omitempty"` // opaque hash of provider and session ID
	RevalidateAt time.Time `json:",omitzero"`  // when IdP claims must next be rechecked
	CreatedAt    time.Time
	SeenAt       time.Time // last request, give or take a minute
	ExpiresAt    time.Time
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

// TouchToken remembers that a token was used just now. It never brings back one
// that was deleted in the meantime.
func (s *Store) TouchToken(ctx context.Context, id string) error {
	_, err := tokens.update(ctx, s, id, func(t *Token) error { t.UsedAt = s.now(); return nil })
	return err
}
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

// Sessions returns all sessions that have not yet expired.
func (s *Store) Sessions(ctx context.Context) ([]*Session, error) {
	now := s.now()
	all, err := sessions.list(ctx, s, s.db, "WHERE expires_at >= ? ORDER BY id", ms(now))
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(v *Session) bool { return !now.Before(v.ExpiresAt) }), nil
}

// SessionsByOIDC returns unexpired, non-link sessions matching the given opaque
// OIDC provider key and session ID and/or subject keys. When sidKey is
// non-empty, OIDCSID must match it (and OIDCSubject must match subKey if
// non-empty); otherwise OIDCSubject must match subKey.
func (s *Store) SessionsByOIDC(ctx context.Context, providerKey, subKey, sidKey string) ([]*Session, error) {
	if providerKey == "" || (subKey == "" && sidKey == "") {
		return nil, nil
	}
	now := s.now()
	var (
		rest string
		args []any
	)
	switch {
	case sidKey != "":
		if s.postgres {
			if isIndexedOIDCKey(sidKey) {
				rest = "WHERE " + pgOIDCSIDExpr + " = ? AND expires_at >= ? ORDER BY id"
				args = []any{sidKey, ms(now)}
			} else {
				rest = "WHERE expires_at >= ? ORDER BY id"
				args = []any{ms(now)}
			}
		} else {
			rest = "WHERE " + sqliteOIDCSIDExpr + " = ? AND expires_at >= ? ORDER BY id"
			args = []any{sidKey, ms(now)}
		}
	default:
		if s.postgres {
			if isIndexedOIDCKey(subKey) {
				rest = "WHERE " + pgOIDCSubExpr + " = ? AND expires_at >= ? ORDER BY id"
				args = []any{subKey, ms(now)}
			} else {
				rest = "WHERE expires_at >= ? ORDER BY id"
				args = []any{ms(now)}
			}
		} else {
			rest = "WHERE " + sqliteOIDCSubExpr + " = ? AND expires_at >= ? ORDER BY id"
			args = []any{subKey, ms(now)}
		}
	}
	all, err := sessions.list(ctx, s, s.db, rest, args...)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(v *Session) bool {
		if !now.Before(v.ExpiresAt) || v.Link || v.OIDCProvider != providerKey {
			return true
		}
		if sidKey != "" {
			return v.OIDCSID != sidKey || (subKey != "" && v.OIDCSubject != subKey)
		}
		return v.OIDCSubject != subKey
	}), nil
}

func (s *Store) PutSession(ctx context.Context, v *Session) error {
	return sessions.put(ctx, s, s.db, v)
}

// UpdateSession modifies an existing, unexpired session. It never brings back
// one that was signed out or expired in the meantime.
func (s *Store) UpdateSession(ctx context.Context, id string, fn func(*Session) error) error {
	_, err := sessions.update(ctx, s, id, func(v *Session) error {
		if !s.now().Before(v.ExpiresAt) {
			return ErrNotFound
		}
		return fn(v)
	})
	return err
}

// TouchSession remembers that a session was used just now. It never brings back
// one that was signed out in the meantime.
func (s *Store) TouchSession(ctx context.Context, id string) error {
	_, err := sessions.update(ctx, s, id, func(v *Session) error { v.SeenAt = s.now(); return nil })
	return err
}
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := sessions.delete(ctx, s, s.db, "id = ?", id)
	return err
}

// ExpireSessions drops sessions that have ended.
func (s *Store) ExpireSessions(ctx context.Context) error {
	_, err := sessions.delete(ctx, s, s.db, "expires_at < ?", ms(s.now()))
	return err
}
