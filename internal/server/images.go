package server

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"runherd/internal/api"
	"runherd/internal/store"
)

// imagesPart decides which build of an image is in use and who makes the next.
type imagesPart struct{}

func (p *imagesPart) open(ctx context.Context, s *Server) error { return nil }

func (p *imagesPart) routes(s *Server, mux *http.ServeMux) {}

func (p *imagesPart) run(ctx context.Context, s *Server) error { return nil }

// digests lists the blobs that belong to images. The cache must not clean them up.
func (p *imagesPart) digests() []string { return nil }

// specs lists the images a machine should have. The fleet calls it with its lock
// held and hashes the result, so it must be quick, always in the same order, and
// must not call the fleet or the database.
func (p *imagesPart) specs(s *Server, a *store.Agent) []api.ImageSpec {
	var out []api.ImageSpec
	for name, img := range s.cfg.Images {
		platform := api.Platform{OS: img.OS, Arch: img.Arch}
		if slices.ContainsFunc(a.Facts.Backends, func(b api.BackendFacts) bool { return slices.Contains(b.Guests, platform) }) {
			out = append(out, api.ImageSpec{Name: name, Platform: platform})
		}
	}
	slices.SortFunc(out, func(a, b api.ImageSpec) int { return strings.Compare(a.Name, b.Name) })
	return out
}
