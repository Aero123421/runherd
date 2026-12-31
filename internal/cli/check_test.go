package cli

import (
	"encoding/json"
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
					"network: {proxy: 'http://job-user:hide-job@guest.example:80'}\n" +
					"sizes: {}\n"
			} else {
				settings += "hours: 'mon-fri 19:00-08:00'\nlimits: {memory: 8GiB}\n"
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

			// --json must emit a single valid JSON object with YAML schema keys and redacted credentials.
			out.Reset()
			errOut.Reset()
			if Run(t.Context(), []string{"config", "show", role, "--file", file, "--json"}, nil, &out, &errOut) != 0 {
				t.Fatalf("config show --json failed: %s", errOut.String())
			}
			jgot := out.String()
			if strings.Contains(jgot, "hide-") || strings.Contains(jgot, "-user") || !strings.Contains(jgot, "proxy.example:3128") {
				t.Errorf("config show --json leaked credentials or dropped host: %s", jgot)
			}
			var doc map[string]any
			if err := json.Unmarshal([]byte(jgot), &doc); err != nil {
				t.Fatalf("config show --json invalid JSON: %v\n%s", err, jgot)
			}
			if role == "server" {
				if _, ok := doc["data_dir"]; !ok {
					t.Errorf("expected snake_case data_dir key in %s", jgot)
				}
				if sizes, ok := doc["sizes"].(map[string]any); !ok || len(sizes) != 0 {
					t.Errorf("expected empty sizes map preserved, got %#v", doc["sizes"])
				}
			} else {
				if doc["hours"] != "mon-fri 19:00-08:00" {
					t.Errorf("hours = %#v, want string", doc["hours"])
				}
			}

			// config check --json returns valid structured JSON.
			out.Reset()
			errOut.Reset()
			if Run(t.Context(), []string{"config", "check", role, "--file", file, "--json"}, nil, &out, &errOut) != 0 {
				t.Fatalf("config check --json failed: %s", errOut.String())
			}
			var checkRes struct {
				Role   string `json:"role"`
				File   string `json:"file"`
				Exists bool   `json:"exists"`
				Valid  bool   `json:"valid"`
			}
			if err := json.Unmarshal([]byte(out.String()), &checkRes); err != nil {
				t.Fatalf("config check --json invalid JSON: %v\n%s", err, out.String())
			}
			if checkRes.Role != role || checkRes.File != file || !checkRes.Exists || !checkRes.Valid {
				t.Errorf("unexpected config check --json: %+v", checkRes)
			}
		})
	}
}
