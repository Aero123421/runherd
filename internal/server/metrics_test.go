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
	s.github.JobStarted("runherd-linux-small", 90*time.Second)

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
		`runherd_machine_reserved_cpus{machine="big"} 8`,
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
	if got := collect(gone); len(got) != 9 || !slices.Contains(got, "runherd_machine_online big") || !slices.Contains(got, "runherd_machine_reserved_cpus big") {
		t.Errorf("without a database: %q", got)
	}
}

func TestMetricsStages(t *testing.T) {
	listen := adminAddress(t)
	s := adminWorld(t, func(c *config.Server) { c.Metrics.Listen = listen })
	ctx := t.Context()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	// 1. Rapid final transition and immediate removal from live still records execution once.
	gh, err := s.fleet.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "runherd-linux-small", TargetID: "tgt_acme", ScaleSetID: "set_acme"})
	adminCheck(t, err)
	adminCheck(t, s.fleet.Update(ctx, gh.ID, func(i *store.Instance) {
		i.CreatedAt, i.PlacedAt, i.ReadyAt = base, base.Add(2*time.Second), base.Add(9*time.Second)
	}))
	adminCheck(t, s.fleet.Update(ctx, gh.ID, func(i *store.Instance) { // repeated save does not double-count
		i.AssignedAt, i.StartedAt, i.JobID = base.Add(11*time.Second), base.Add(16*time.Second), "job_gh"
	}))
	// Failed save on a live VM must not invoke the metrics callback.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.fleet.Update(canceled, gh.ID, func(i *store.Instance) {
		i.FinishedAt, i.Result = base.Add(46*time.Second), &api.RunResult{}
	}); err == nil {
		t.Fatal("expected canceled update to fail")
	}
	adminCheck(t, s.fleet.Update(ctx, gh.ID, func(i *store.Instance) {
		i.State, i.FinishedAt, i.Result = api.InstanceGone, base.Add(46*time.Second), &api.RunResult{}
	}))
	if _, ok := s.fleet.Instance(gh.ID); ok {
		t.Fatal("expected rapidly finished VM to be removed from live")
	}

	// 2. Direct transition checks: warm claim, GitLab, RunnerDone, stops/reasons, repeats, zeros/inverted.
	m := &s.admin.metrics
	obs := m.observeInstance
	w1 := store.Instance{ID: "w", Purpose: api.PurposeWarm, Size: "s", CreatedAt: base, PlacedAt: base.Add(3 * time.Second), ReadyAt: base.Add(10 * time.Second)}
	obs(store.Instance{}, w1)
	w2 := w1
	w2.Purpose, w2.AssignedAt, w2.StartedAt, w2.JobID = api.PurposeGitHub, base.Add(time.Hour), base.Add(time.Hour+4*time.Second), "job_w"
	obs(w1, w2)
	w3 := w2
	w3.FinishedAt, w3.RunnerDone = base.Add(time.Hour+24*time.Second), true
	obs(w2, w3)
	obs(w3, w3) // duplicate resync

	gl := store.Instance{ID: "gl", Purpose: api.PurposeGitLab, Size: "s", CreatedAt: base, PlacedAt: base.Add(time.Second), ReadyAt: base.Add(5 * time.Second), AssignedAt: base, StartedAt: base.Add(2 * time.Second), FinishedAt: base.Add(9 * time.Second), Result: &api.RunResult{}}
	obs(store.Instance{}, gl)

	stopped := store.Instance{ID: "stop", Purpose: api.PurposeGitHub, Size: "stop", CreatedAt: base, PlacedAt: base, AssignedAt: base, StartedAt: base, FinishedAt: base.Add(12 * time.Second), JobID: "job_stop", Reason: "stopped by admin"}
	obs(store.Instance{}, stopped)
	stoppedDone := stopped
	stoppedDone.RunnerDone = true
	obs(stopped, stoppedDone)
	failedWithResult := store.Instance{ID: "fail", Purpose: api.PurposeGitHub, Size: "fail", StartedAt: base, FinishedAt: base.Add(8 * time.Second), JobID: "job_fail", Result: &api.RunResult{}, Reason: "the job ran for too long"}
	obs(store.Instance{}, failedWithResult)

	bad := store.Instance{ID: "bad", Purpose: api.PurposeGitHub, Size: "bad", CreatedAt: base.Add(5 * time.Second), PlacedAt: base, ReadyAt: base.Add(-time.Second), AssignedAt: base.Add(5 * time.Second), StartedAt: base, FinishedAt: base.Add(-time.Second), JobID: "job_bad", RunnerDone: true}
	obs(store.Instance{}, bad)
	obs(store.Instance{}, store.Instance{ID: "z1", Purpose: api.PurposeGitHub, Size: "zero", PlacedAt: base, StartedAt: base, JobID: "j1"})                           // zero CreatedAt, AssignedAt
	obs(store.Instance{}, store.Instance{ID: "z2", Purpose: api.PurposeGitHub, Size: "zero", ReadyAt: base, FinishedAt: base, JobID: "j2", Result: &api.RunResult{}}) // zero PlacedAt, StartedAt

	// 3. Agent JobReport (no JobID, bogus agent clock) -> exit -> gone before late Fleet.Started.
	// Use runherd-linux-large so Launch does not auto-place on big before Update sets the test size.
	agentID := s.fleet.Machines()[0].ID
	agentVM, err := s.fleet.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "runherd-linux-large", TargetID: "tgt_acme", ScaleSetID: "set_acme"})
	adminCheck(t, err)
	adminCheck(t, s.fleet.Update(ctx, agentVM.ID, func(i *store.Instance) {
		i.Size, i.State, i.AgentID, i.PlacedAt, i.ReadyAt = "report-size", api.InstanceAssigned, agentID, base, base
		i.AssignedAt = time.Now().Add(-5 * time.Second)
	}))
	syncAgent := func(seq uint64, instances ...api.InstanceStatus) {
		t.Helper()
		_, err := s.fleet.Sync(ctx, agentID, api.SyncRequest{Session: "metrics-test", Seq: seq, State: api.AgentState{Accepting: true}, Instances: instances})
		adminCheck(t, err)
	}
	syncAgent(1, api.InstanceStatus{ID: agentVM.ID, Phase: api.PhaseRunning, Job: &api.JobReport{StartedAt: base.Add(-24 * time.Hour)}})
	syncAgent(2, api.InstanceStatus{ID: agentVM.ID, Phase: api.PhaseRunning, Job: &api.JobReport{StartedAt: base.Add(-24 * time.Hour)}}) // duplicate
	syncAgent(3, api.InstanceStatus{ID: agentVM.ID, Phase: api.PhaseExited, Result: &api.RunResult{ExitCode: 0}})
	syncAgent(4) // torn down -> InstanceGone
	if err := s.fleet.Started(ctx, agentVM.ID, "job_late"); err != store.ErrNotFound {
		t.Fatalf("late Started err = %v, want ErrNotFound", err)
	}

	// 4. Refused agent JobReport -> exit -> gone records neither assignToStart nor execution.
	refusedVM, err := s.fleet.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "runherd-linux-large", TargetID: "tgt_acme", ScaleSetID: "set_acme"})
	adminCheck(t, err)
	adminCheck(t, s.fleet.Update(ctx, refusedVM.ID, func(i *store.Instance) {
		i.Size, i.State, i.AgentID, i.PlacedAt, i.ReadyAt = "refused-size", api.InstanceAssigned, agentID, base, base
		i.AssignedAt = time.Now().Add(-5 * time.Second)
	}))
	syncAgent(5, api.InstanceStatus{ID: refusedVM.ID, Phase: api.PhaseRunning, Job: &api.JobReport{Refused: "forks may not run here", StartedAt: time.Now()}})
	syncAgent(6, api.InstanceStatus{ID: refusedVM.ID, Phase: api.PhaseExited, Result: &api.RunResult{ExitCode: 1}})
	syncAgent(7)

	s.github.JobStarted("wait-clamp", -5*time.Second)

	text := ""
	eventually(t, "stage metrics over HTTP", func() bool {
		resp, err := http.Get("http://" + listen + "/metrics")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		text = string(b)
		return err == nil && resp.StatusCode == http.StatusOK && strings.Contains(text, `runherd_vm_execution_seconds_count{size="runherd-linux-small"}`)
	})
	for _, want := range []string{
		`runherd_vm_place_seconds_count{purpose="github",size="runherd-linux-small"} 1`,
		`runherd_vm_place_seconds_sum{purpose="github",size="runherd-linux-small"} 2`,
		`runherd_vm_boot_seconds_count{size="runherd-linux-small"} 1`,
		`runherd_vm_boot_seconds_sum{size="runherd-linux-small"} 7`,
		`runherd_vm_assign_to_start_seconds_count{size="runherd-linux-small"} 1`,
		`runherd_vm_assign_to_start_seconds_sum{size="runherd-linux-small"} 5`,
		`runherd_vm_execution_seconds_count{size="runherd-linux-small"} 1`,
		`runherd_vm_execution_seconds_sum{size="runherd-linux-small"} 30`,
		`runherd_vm_place_seconds_count{purpose="warm",size="s"} 1`,
		`runherd_vm_place_seconds_sum{purpose="warm",size="s"} 3`,
		`runherd_vm_place_seconds_count{purpose="gitlab",size="s"} 1`,
		`runherd_vm_place_seconds_sum{purpose="gitlab",size="s"} 1`,
		`runherd_vm_boot_seconds_count{size="s"} 2`,
		`runherd_vm_boot_seconds_sum{size="s"} 11`,
		`runherd_vm_assign_to_start_seconds_count{size="s"} 1`,
		`runherd_vm_assign_to_start_seconds_sum{size="s"} 4`,
		`runherd_vm_execution_seconds_count{size="s"} 1`,
		`runherd_vm_execution_seconds_sum{size="s"} 20`,
		`runherd_vm_place_seconds_sum{purpose="github",size="stop"} 0`,
		`runherd_vm_assign_to_start_seconds_sum{size="stop"} 0`,
		`runherd_vm_assign_to_start_seconds_count{size="report-size"} 1`,
		`runherd_vm_assign_to_start_seconds_bucket{size="report-size",le="10"} 1`,
		`runherd_vm_execution_seconds_count{size="report-size"} 1`,
		`runherd_vm_execution_seconds_bucket{size="report-size",le="5"} 1`,
		`runherd_job_wait_seconds_count{size="wait-clamp"} 1`,
		`runherd_job_wait_seconds_sum{size="wait-clamp"} 0`,
	} {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("missing %s", want)
		}
	}
	for _, unexpected := range []string{`purpose="github",size="s"`, `size="bad"`, `size="zero"`, `size="fail"`, `runherd_vm_assign_to_start_seconds_count{size="refused-size"}`, `runherd_vm_execution_seconds_count{size="refused-size"}`, `runherd_vm_execution_seconds_count{size="stop"}`} {
		if strings.Contains(text, unexpected) {
			t.Errorf("unexpected metric containing %s", unexpected)
		}
	}
	if problems, err := promlint.New(strings.NewReader(text)).Lint(); err != nil || len(problems) > 0 {
		t.Errorf("lint: %v, %v", problems, err)
	}
}
