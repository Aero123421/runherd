package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil/promlint"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/store"
)

func TestMetrics(t *testing.T) {
	listen := adminAddress(t)
	s := adminWorld(t, func(c *config.Server) { c.Metrics.Listen = listen })
	ctx, now := t.Context(), time.Now()
	for id, at := range map[string]int64{"img_old": 1600000000, "img_new": 1700000000} {
		adminCheck(t, s.db.PutImage(ctx, &store.Image{ID: id, Name: "linux-x64", CreatedAt: time.Unix(at, 0)}))
	}
	_, err := s.db.ActivateImage(ctx, "img_new")
	adminCheck(t, err)
	adminCheck(t, s.db.CountCache(ctx, map[string]store.CacheCount{"acme/app": {Hits: 2, Misses: 1}}))

	// A VM boots within 7 seconds and gets a job that has waited for a minute and
	// a half.
	i, err := s.fleet.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "runherd-linux-small", TargetID: "tgt_acme", ScaleSetID: "set_acme"})
	adminCheck(t, err)
	adminCheck(t, s.db.PutJob(ctx, &store.Job{ID: "job_new", ScaleSetID: "set_acme", TargetID: "tgt_acme", RequestID: 100, State: api.JobRunning, QueuedAt: now.Add(-90 * time.Second)}))
	adminCheck(t, s.fleet.Update(ctx, i.ID, func(i *store.Instance) {
		i.State, i.PlacedAt, i.ReadyAt = api.InstanceAssigned, now, now.Add(7*time.Second)
	}))
	adminCheck(t, s.fleet.Started(ctx, i.ID, "job_new"))

	// GitHub answers well, badly and not at all.
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(map[string]int{"/ok": 200, "/no": 404, "/down": 503}[r.URL.Path])
	}))
	defer remote.Close()
	github := &http.Client{Transport: s.admin.outside.watch(http.DefaultTransport)}
	ask := func(ctx context.Context, path string) {
		r, err := http.NewRequestWithContext(ctx, "GET", remote.URL+path, nil)
		adminCheck(t, err)
		if resp, err := github.Do(r); err == nil {
			resp.Body.Close()
		}
	}
	for _, path := range []string{"/ok", "/ok", "/no", "/down"} {
		ask(ctx, path)
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	ask(short, "/slow")
	ours, cancel := context.WithCancel(ctx)
	time.AfterFunc(20*time.Millisecond, cancel)
	ask(ours, "/slow") // does not count

	text := ""
	eventually(t, "the metrics", func() bool {
		resp, err := http.Get("http://" + listen + "/metrics")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		text = string(b)
		return err == nil && resp.StatusCode == http.StatusOK && strings.Contains(text, `wait_seconds_count{size="runherd-linux-small"}`)
	})
	var got []string
	for _, line := range strings.Split(text, "\n") {
		// The rest of the histograms depends on when the fixture has run.
		if strings.HasPrefix(line, "runherd_") && (!strings.Contains(line, "_seconds_") || strings.Contains(line, "timestamp")) {
			got = append(got, line)
		}
	}
	want := []string{
		`runherd_cache_bytes 300`,
		`runherd_cache_entries 3`,
		`runherd_cache_hits_total 2`,
		`runherd_cache_misses_total 1`,
		`runherd_database_up 1`,
		`runherd_github_requests_total{code="2xx"} 2`,
		`runherd_github_requests_total{code="4xx"} 1`,
		`runherd_github_requests_total{code="5xx"} 1`,
		`runherd_github_requests_total{code="error"} 1`,
		`runherd_image_created_timestamp_seconds{image="linux-x64"} 1.7e+09`,
		`runherd_jobs{size="runherd-linux",state="assigned",target="acme"} 0`,
		`runherd_jobs{size="runherd-linux",state="assigned",target="me"} 0`,
		`runherd_jobs{size="runherd-linux",state="queued",target="acme"} 1`,
		`runherd_jobs{size="runherd-linux",state="queued",target="me"} 0`,
		`runherd_jobs{size="runherd-linux",state="running",target="acme"} 2`,
		`runherd_jobs{size="runherd-linux",state="running",target="me"} 1`,
		`runherd_jobs{size="runherd-macos",state="assigned",target="me"} 1`,
		`runherd_jobs{size="runherd-macos",state="queued",target="me"} 0`,
		`runherd_jobs{size="runherd-macos",state="running",target="me"} 0`,
		`runherd_machine_online{machine="big"} 1`,
		`runherd_machine_room_cpus{machine="big"} 8`,
		`runherd_machine_room_disk_bytes{machine="big"} 5.36870912e+11`,
		`runherd_machine_room_memory_bytes{machine="big"} 1.7179869184e+10`,
		`runherd_machine_used_cpus{machine="big"} 8`,
		`runherd_machine_used_disk_bytes{machine="big"} 1.37438953472e+11`,
		`runherd_machine_used_memory_bytes{machine="big"} 1.7179869184e+10`,
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Error(diff)
	}
	for _, line := range []string{
		`runherd_vm_boot_seconds_bucket{size="runherd-linux-small",le="5"} 0`,
		`runherd_vm_boot_seconds_bucket{size="runherd-linux-small",le="10"} 1`,
		`runherd_vm_boot_seconds_sum{size="runherd-linux-small"} 7`,
		`runherd_job_wait_seconds_bucket{size="runherd-linux-small",le="60"} 0`,
		`runherd_job_wait_seconds_bucket{size="runherd-linux-small",le="120"} 1`,
	} {
		if !strings.Contains(text, line+"\n") {
			t.Errorf("missing: %s", line)
		}
	}
	if !strings.Contains(text, "\ngo_goroutines ") || !strings.Contains(text, "\nprocess_start_time_seconds ") || strings.Contains(text, "me/site") {
		t.Errorf("metrics = %s", text)
	}
	problems, err := promlint.New(strings.NewReader(text)).Lint()
	if err != nil || len(problems) > 0 {
		t.Errorf("lint: %v, %v", problems, err)
	}
}

// TestMetricsNow asks without a database, and with a policy that names
// repositories.
func TestMetricsNow(t *testing.T) {
	s := adminWorld(t, func(c *config.Server) { c.GitHub[0].Only = []string{"me/site"} })
	collect := func(ctx context.Context) (names []string) {
		r := prometheus.NewRegistry()
		r.MustRegister(metricsNow{ctx, adminAPI{s.Server}})
		families, err := r.Gather()
		adminCheck(t, err)
		for _, f := range families {
			for _, m := range f.GetMetric() {
				name := f.GetName()
				for _, l := range m.GetLabel() {
					name += " " + l.GetValue()
				}
				names = append(names, name)
			}
			if f.GetName() == "runherd_database_up" && (f.GetMetric()[0].GetGauge().GetValue() == 0) != (ctx.Err() != nil) {
				t.Errorf("%v while the context is %v", f, ctx.Err())
			}
		}
		return names
	}
	if got := collect(t.Context()); !slices.Contains(got, "runherd_jobs runherd-linux running me/site") {
		t.Errorf("collected %q", got)
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if got := collect(gone); len(got) != 8 || !slices.Contains(got, "runherd_machine_online big") {
		t.Errorf("without a database: %q", got)
	}
}
