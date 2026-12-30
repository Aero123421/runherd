package server

import (
	"context"
	"net/http"
)

// adminPart is the admin API: people, tokens and the audit log.
type adminPart struct{}

func (p *adminPart) open(ctx context.Context, s *Server) error { return nil }

func (p *adminPart) routes(s *Server, mux *http.ServeMux) {}

func (p *adminPart) run(ctx context.Context, s *Server) error { return nil }
