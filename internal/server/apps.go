package server

import (
	"context"
	"net/http"
)

// appsPart connects GitHub Apps at run time.
type appsPart struct{}

func (p *appsPart) open(ctx context.Context, s *Server) error { return nil }

func (p *appsPart) routes(s *Server, mux *http.ServeMux) {}

func (p *appsPart) run(ctx context.Context, s *Server) error { return nil }
