package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

type handler = func(r *http.Request, who auth.Identity) (any, error)

// allow lets callers through who hold a role for the whole installation.
func (s *Server) allow(role api.Role, fn handler) http.Handler {
	return s.allowLimited(role, func(r *http.Request, who auth.Identity) (any, error) {
		if len(who.Targets) > 0 {
			return nil, errLimited(who)
		}
		return fn(r, who)
	})
}

func errLimited(who auth.Identity) error {
	return httpjson.Errorf(api.CodeForbidden, "this concerns the whole installation, and you are limited to %s", strings.Join(who.Targets, ", "))
}

// allowLimited also lets callers through who hold the role for some accounts or
// repositories only. fn has to look after that.
func (s *Server) allowLimited(role api.Role, fn handler) http.Handler {
	return httpjson.Handle(s.log, func(r *http.Request) (any, error) {
		who, err := s.identify(r)
		if err != nil {
			return nil, err
		}
		if !who.Role.Allows(role) {
			return nil, httpjson.Errorf(api.CodeForbidden, "this needs the role %s, you have %s", role, who.Role)
		}
		return fn(r, who)
	})
}

// identify finds out who sent a request: whoever a listener has already
// authenticated, or the holder of an API token.
func (s *Server) identify(r *http.Request) (auth.Identity, error) {
	if who, ok := auth.From(r.Context()); ok {
		return who, nil
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	refused := httpjson.Errorf(api.CodeUnauthorized, "sign in first, or use a valid token")
	if !ok || token == "" {
		return auth.Identity{}, refused
	}
	t, err := s.db.TokenByHash(r.Context(), secrets.Hash(token))
	if errors.Is(err, store.ErrNotFound) {
		return auth.Identity{}, refused
	}
	if err != nil {
		return auth.Identity{}, err
	}
	if !t.ExpiresAt.IsZero() && !time.Now().Before(t.ExpiresAt) {
		return auth.Identity{}, refused
	}
	if time.Since(t.UsedAt) > time.Minute {
		// Good to know, but no reason to refuse anybody.
		if err := s.db.TouchToken(r.Context(), t.ID); err != nil && r.Context().Err() == nil {
			s.log.Warn("could not note the use of a token", "token", t.Name, "error", err)
		}
	}
	return auth.Identity{Name: "token:" + t.Name, Role: t.Role, Targets: t.Targets}, nil
}

// audit records what somebody did. It fails the operation when it cannot: an
// action that leaves no trace must not happen, so call it first.
func (s *Server) audit(ctx context.Context, who auth.Identity, action, object string, detail map[string]any) error {
	return s.auditStep(ctx, who, action, object, detail, true)
}

// auditReplayable records an idempotent audit event (such as promoting a newer
// agent certificate) without marking the enclosing request as non-replayable.
func (s *Server) auditReplayable(ctx context.Context, who auth.Identity, action, object string, detail map[string]any) error {
	return s.auditStep(ctx, who, action, object, detail, false)
}

func (s *Server) auditStep(ctx context.Context, who auth.Identity, action, object string, detail map[string]any, markApplied bool) error {
	err := s.db.AppendAudit(ctx, &api.AuditEvent{Actor: who.Name, Action: action, Object: object, Detail: detail})
	if err != nil {
		return fmt.Errorf("write the audit log: %w", err)
	}
	if markApplied {
		httpjson.Applied(ctx)
	}
	s.admin.audit.poke()
	return nil
}
