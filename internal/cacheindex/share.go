package cacheindex

import (
	"path"
	"slices"
	"strings"

	"github.com/Aero123421/runherd/internal/config"
)

// Shares reports whether jobs of the repository reader may read what the default
// branch of the repository writer saved. Both are an owner/name on the same
// GitHub server, and different: a repository's own cache has other rules.
func Shares(c config.Cache, reader, writer string) bool {
	reader, writer = strings.ToLower(reader), strings.ToLower(writer)
	switch c.Scope {
	case "organization":
		a, _, _ := strings.Cut(reader, "/")
		b, _, _ := strings.Cut(writer, "/")
		return a != "" && a == b
	case "group":
		for _, patterns := range c.Groups {
			if matches(patterns, reader) && matches(patterns, writer) {
				return true
			}
		}
	}
	return false
}

// matches compares with patterns like my-org/site and my-org/*. A pattern that
// is broken matches nothing.
func matches(patterns []string, repo string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		ok, err := path.Match(strings.ToLower(p), repo)
		return ok && err == nil
	})
}
