//go:build unix

package tart

import (
	"strings"
	"testing"
)

var goodMac = facts{
	appleSilicon: true, macOS: "26.1", tart: "2.43.0",
	softnet: "0.26.0-1a2b3c4", softnetPath: "/opt/homebrew/bin/softnet", softnetRoot: true,
}

func TestProblems(t *testing.T) {
	for name, c := range map[string]struct {
		change  func(*facts)
		problem string // no guests at all
		softnet string // no protection of the local network
	}{
		"fine":                 {change: func(*facts) {}},
		"Intel":                {change: func(f *facts) { f.appleSilicon = false }, problem: "Intel"},
		"macOS 13":             {change: func(f *facts) { f.macOS = "13.7.2" }, problem: "macOS 14 or newer", softnet: "macOS 26"},
		"macOS 15":             {change: func(f *facts) { f.macOS = "15.7" }, softnet: "macOS 26 or newer"},
		"no Tart":              {change: func(f *facts) { f.tart = "" }, problem: "brew install openai/tools/tart"},
		"old Tart":             {change: func(f *facts) { f.tart = "2.9.1" }, problem: "Tart 2.9.1 is too old"},
		"Tart from its source": {change: func(f *facts) { f.tart = "SNAPSHOT" }},
		"no Softnet":           {change: func(f *facts) { f.softnet = "" }, softnet: "brew install openai/tools/softnet"},
		"old Softnet":          {change: func(f *facts) { f.softnet = "0.24.0-1a2b3c4" }, softnet: "Softnet 0.24.0-1a2b3c4 is too old"},
		"Softnet as a user": {
			change:  func(f *facts) { f.softnetRoot = false },
			softnet: "sudo chown root '/opt/homebrew/bin/softnet' && sudo chmod u+s '/opt/homebrew/bin/softnet'",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := goodMac
			c.change(&f)
			check := func(what string, err error, want string) {
				if (err != nil) != (want != "") || err != nil && !strings.Contains(err.Error(), want) {
					t.Errorf("%s: got %v, want %q", what, err, want)
				}
			}
			check("problem", f.problem(), c.problem)
			check("softnetProblem", f.softnetProblem(), c.softnet)
		})
	}
}

func TestOlder(t *testing.T) {
	for _, c := range []struct {
		version, than string
		want          bool
	}{
		{"2.40.0", "2.40.0", false},
		{"2.39.9", "2.40.0", true},
		{"2.100.0", "2.40.0", false},
		{"3", "2.40.0", false},
		{"2", "2.40.0", true},
		{"14", "14", false},
		{"13.7.2", "14", true},
		{"0.25.0-1a2b3c4", "0.25.0", false},
		{"unknown", "2.40.0", false},
		{"", "14", false},
	} {
		if got := older(c.version, c.than); got != c.want {
			t.Errorf("older(%q, %q) = %v", c.version, c.than, got)
		}
	}
}
