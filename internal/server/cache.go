package server

import (
	"context"
	"net/http"
)

// cachePart is the cache index as machines see it.
type cachePart struct{}

func (p *cachePart) open(ctx context.Context, s *Server) error { return nil }

func (p *cachePart) routes(s *Server, mux *http.ServeMux) {}

func (p *cachePart) run(ctx context.Context, s *Server) error { return nil }
