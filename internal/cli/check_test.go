package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShowHidesCredentials(t *testing.T) {
	for _, role := range []string{"server", "agent"} {
		t.Run(role, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), role+".yaml")
			settings := "proxy: 'https://proxy-user:hide-me@proxy.example:3128/'\n"
			if role == "server" {
				settings += "database: 'postgres://db-user:hide-db@db.example/test?password=hide-query&sslmode=require'\n" +
					"network: {proxy: 'http://job-user:hide-job@guest.example:80'}\n"
			}
			if err := os.WriteFile(file, []byte(settings), 0600); err != nil {
				t.Fatal(err)
			}
			var out, errOut strings.Builder
			if Run(t.Context(), []string{"config", "show", role, "--file", file}, nil, &out, &errOut) != 0 {
				t.Fatal(errOut.String())
			}
			got := out.String()
			if strings.Contains(got, "hide-") || strings.Contains(got, "-user") || !strings.Contains(got, "proxy.example:3128") {
				t.Error("expected masked user information and visible proxy address")
			}
			if role == "server" && (!strings.Contains(got, "sslmode=require") || !strings.Contains(got, "guest.example:80")) {
				t.Error("lost non-sensitive database or guest proxy settings")
			}
		})
	}
}
