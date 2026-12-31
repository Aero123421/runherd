package cacheindex

import (
	"testing"

	"github.com/Aero123421/runherd/internal/config"
)

func TestShares(t *testing.T) {
	groups := map[string][]string{
		"web":    {"my-org/site", "My-Org/api-*"},
		"all":    {"big/*"},
		"mixed":  {"big/tools", "partner/tools"},
		"broken": {"[", "my-org/site"},
	}
	for _, tt := range []struct {
		scope, reader, writer string
		want                  bool
	}{
		{"repository", "my-org/site", "my-org/api-v1", false},
		{"", "my-org/site", "my-org/api-v1", false},

		{"organization", "my-org/site", "my-org/secret", true},
		{"organization", "my-org/site", "MY-ORG/secret", true},
		{"organization", "my-org/site", "my-org2/secret", false},
		{"organization", "my/site", "my-org/secret", false},
		{"organization", "", "", false},

		{"group", "my-org/site", "my-org/api-v1", true},
		{"group", "my-org/API-v1", "my-org/site", true},
		{"group", "my-org/site", "my-org/secret", false},
		{"group", "my-org/secret", "my-org/site", false},
		{"group", "big/one", "big/two", true},
		{"group", "big/one", "partner/tools", false}, // big/one is not in that group
		{"group", "big/tools", "partner/tools", true},
		{"group", "partner/tools", "big/one", false}, // groups do not add up
		{"group", "bigger/one", "big/two", false},
	} {
		if got := Shares(config.Cache{Scope: tt.scope, Groups: groups}, tt.reader, tt.writer); got != tt.want {
			t.Errorf("%s: %s reads from %s = %v", tt.scope, tt.reader, tt.writer, got)
		}
	}
}
