package server

import (
	"context"
	"net/http"
)

// gitlabPart serves the GitLab plugin.
type gitlabPart struct{}

func (p *gitlabPart) open(ctx context.Context, s *Server) error { return nil }

func (p *gitlabPart) routes(s *Server, mux *http.ServeMux) {}

func (p *gitlabPart) run(ctx context.Context, s *Server) error { return nil }
