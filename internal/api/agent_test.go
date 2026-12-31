package api

import (
	"slices"
	"testing"
)

func TestJobReportFork(t *testing.T) {
	for _, tc := range []struct {
		name string
		r    JobReport
		want bool
	}{
		{"non-PR empty head", JobReport{Repository: "MyOrg/MyRepo", Event: "push"}, false},
		{"same repo exact", JobReport{Repository: "MyOrg/MyRepo", HeadRepository: "MyOrg/MyRepo"}, false},
		{"same repo different case", JobReport{Repository: "MyOrg/MyRepo", HeadRepository: "myorg/myrepo"}, false},
		{"same repo upper head", JobReport{Repository: "myorg/myrepo", HeadRepository: "MYORG/MYREPO"}, false},
		{"same repo trimmed", JobReport{Repository: "MyOrg/MyRepo", HeadRepository: " myorg/myrepo "}, false},
		{"different repo", JobReport{Repository: "MyOrg/MyRepo", HeadRepository: "someone/MyRepo"}, true},
		{"deleted fork unknown", JobReport{Repository: "MyOrg/MyRepo", HeadRepository: "unknown"}, true},
		{"unknown case-insensitive", JobReport{Repository: "unknown", HeadRepository: "Unknown"}, true},
		{"empty base unknown head", JobReport{HeadRepository: "unknown"}, true},
		{"empty base named head", JobReport{HeadRepository: "someone/repo"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.r.Fork(); got != tc.want {
				t.Errorf("Fork(%+v) = %v, want %v", tc.r, got, tc.want)
			}
		})
	}
}

func TestProxyEnvironment(t *testing.T) {
	p := Proxy{
		URL:    "http://proxy.internal:3128",
		Direct: []string{"LOCALHOST", " .corp.example, 10.20.0.0/16 ", "", "cache.runherd.internal", "10.213.0.1", "10.213.0.1"},
	}
	const wantDirect = "localhost,127.0.0.1,::1,cache.runherd.internal,.corp.example,10.20.0.0/16,10.213.0.1"
	want := []string{
		"http_proxy=http://proxy.internal:3128",
		"https_proxy=http://proxy.internal:3128",
		"no_proxy=" + wantDirect,
		"HTTP_PROXY=http://proxy.internal:3128",
		"HTTPS_PROXY=http://proxy.internal:3128",
		"NO_PROXY=" + wantDirect,
	}
	if got := p.Environment(); !slices.Equal(got, want) {
		t.Errorf("Environment() =\n%q\nwant\n%q", got, want)
	}
}
