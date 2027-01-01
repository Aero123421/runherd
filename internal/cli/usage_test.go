package cli

import (
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/client/clienttest"
	"github.com/Aero123421/runherd/internal/httpjson"
)

func TestUsageCommand(t *testing.T) {
	socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var gotQuery string
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	resp := api.UsageResponse{
		Window: "30d",
		From:   now.Add(-30 * 24 * time.Hour),
		To:     now,
		Pricing: &api.UsagePricing{
			Currency:           "JPY",
			RoundToSeconds:     60,
			MinDurationSeconds: 60,
			Rates:              map[string]string{"linux": "2"},
		},
		Total: api.UsageTotals{
			Repos: 1, Jobs: 3, VMs: 3,
			ExecutionSeconds: 71 * 3600, VMSeconds: 72 * 3600,
			BilledSeconds: 71 * 3600, CostMicros: 8520_000_000, Cost: "8520",
			UnpricedJobs: 1,
		},
		Repos: []api.UsageRepo{
			{Repo: "acme/web", Jobs: 1, UnpricedJobs: 1},
			{
				Repo: "acme/web", Host: "https://github.com", Jobs: 3, VMs: 3,
				ExecutionSeconds: 71 * 3600, VMSeconds: 72 * 3600, AvgWaitSeconds: 15,
				BilledSeconds: 71 * 3600, CostMicros: 8520_000_000, Cost: "8520",
			},
			{
				Repo: "acme/free-unknown", Host: "https://github.com", Jobs: 1, VMs: 1,
				ExecutionSeconds: 60, VMSeconds: 70, AvgWaitSeconds: 5,
				BilledSeconds: 0, Cost: "0", UnpricedJobs: 1,
			},
			{
				Repo: "acme/partial", Host: "https://github.com", Jobs: 2, VMs: 2,
				ExecutionSeconds: 120, VMSeconds: 140, AvgWaitSeconds: 5,
				BilledSeconds: 60, Cost: "2", UnpricedJobs: 1,
			},
		},
		OtherRepos: &api.UsageTotals{
			Repos: 2, Jobs: 2, VMs: 2, ExecutionSeconds: 120, VMSeconds: 140,
			BilledSeconds: 0, Cost: "0", UnpricedJobs: 1, ExcludedJobs: 1,
		},
		Sizes: []api.UsageSize{
			{Size: "linux", Jobs: 3, VMs: 3, ExecutionSeconds: 71 * 3600, VMSeconds: 72 * 3600, Priced: true, PricedJobs: 3, Rate: "2", BilledSeconds: 71 * 3600, Cost: "8520"},
			{Size: "zero-exact", Jobs: 1, VMs: 1, ExecutionSeconds: 0, VMSeconds: 10, Priced: true, PricedJobs: 1, Rate: "2", BilledSeconds: 0, Cost: "0"},
			{Size: "unk-rate", Jobs: 1, VMs: 1, ExecutionSeconds: 30, VMSeconds: 40, Priced: true, UnpricedJobs: 1, Rate: "2", BilledSeconds: 0, Cost: "0"},
			{Size: "partial", Jobs: 3, VMs: 3, ExecutionSeconds: 180, VMSeconds: 200, Priced: true, PricedJobs: 1, UnpricedJobs: 1, ExcludedJobs: 1, Rate: "2", BilledSeconds: 60, Cost: "2"},
			{Size: "no-rate", Jobs: 1, VMs: 1, ExecutionSeconds: 60, VMSeconds: 70, Priced: false, ExcludedJobs: 1},
		},
		GitLab: []api.UsageGitLabGroup{{Group: "team/gl", Size: "linux", VMs: 2, VMSeconds: 1200}},
	}
	srv := &http.Server{Handler: httpjson.Handle(nil, func(r *http.Request) (any, error) {
		gotQuery = r.URL.RawQuery
		return resp, nil
	})}
	go srv.Serve(l)
	defer srv.Close()

	var out strings.Builder
	c := &cli{out: &out, open: func() (*client.Client, error) { return client.Local(socket), nil }}
	cmd := c.usageCommand()
	cmd.SetArgs([]string{"--window", "30d", "--sort", "cost", "--limit", "10"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotQuery, "window=30d") || !strings.Contains(gotQuery, "sort=cost") || !strings.Contains(gotQuery, "limit=10") {
		t.Fatalf("query = %q", gotQuery)
	}
	text := out.String()
	for _, want := range []string{
		"71 h", "8520 JPY", "acme/web (unknown host)", "acme/web (https://github.com)", "unpriced", "2 JPY (1 unpriced)",
		"1 unpriced, 1 excluded", "0 JPY", "2 JPY (1 unpriced, 1 excluded)",
		"no rate", "excluded", "team/gl", "Reference cost only", "1 unpriced jobs",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}

	out.Reset()
	c.json = true
	cmd = c.usageCommand()
	cmd.SetArgs([]string{"--window", "7d"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	var decoded api.UsageResponse
	if err := json.Unmarshal([]byte(out.String()), &decoded); err != nil || decoded.Pricing == nil || decoded.Pricing.Currency != "JPY" {
		t.Fatalf("json = %q, err = %v", out.String(), err)
	}
	if decoded.OtherRepos == nil || decoded.OtherRepos.ExcludedJobs != 1 || decoded.Sizes[3].PricedJobs != 1 || decoded.Sizes[3].UnpricedJobs != 1 || decoded.Sizes[3].ExcludedJobs != 1 {
		t.Fatalf("decoded coverage mismatch: %+v", decoded)
	}

	// Cache list --prefix passes query param.
	out.Reset()
	c.json = false
	cmd = c.cacheCommand()
	cmd.SetArgs([]string{"list", "acme/web", "--prefix", "npm-"})
	srv.Handler = httpjson.Handle(nil, func(r *http.Request) (any, error) {
		gotQuery = r.URL.RawQuery
		return []api.CacheEntry{}, nil
	})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotQuery, "prefix=npm-") || !strings.Contains(gotQuery, "repo=acme%2Fweb") {
		t.Fatalf("cache list query = %q", gotQuery)
	}
}
