package config

import (
	"strings"
	"testing"
)

func TestFloorConfig(t *testing.T) {
	c, err := LoadServer(write(t, "github:\n  - name: a\n  - name: b\n    min_jobs: 2\n    max_jobs: 5\n  - name: c\n    min_jobs: 3\ngitlab:\n  min_vms: 2\n  max_vms: 4\n"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.GitHub[0].MinJobs != 0 || c.GitHub[1].MinJobs != 2 || c.GitHub[2].MinJobs != 3 || c.GitLab.MinVMs != 2 {
		t.Fatalf("unexpected floors: github=%+v gitlab=%+v", c.GitHub, c.GitLab)
	}
	for name, tt := range map[string]struct{ yaml, want string }{
		"github negative min":  {"github: [{name: a, min_jobs: -1}]\n", "github[0].min_jobs: must not be negative"},
		"github min above max": {"github: [{name: a, min_jobs: 4, max_jobs: 2}]\n", "github[0].min_jobs: must not exceed max_jobs (2)"},
		"gitlab negative min":  {"gitlab: {min_vms: -1}\n", "gitlab.min_vms: must not be negative"},
		"gitlab negative max":  {"gitlab: {max_vms: -1}\n", "gitlab.max_vms: must not be negative"},
		"gitlab min above max": {"gitlab: {min_vms: 3, max_vms: 2}\n", "gitlab.min_vms: must not exceed max_vms (2)"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadServer(write(t, tt.yaml)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
		})
	}
}
