package server

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/store"
)

func adminCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// adminGet asks for something that has to be there.
func adminGet[T any](t *testing.T, c *httpjson.Client, path string) T {
	t.Helper()
	var out T
	if _, err := c.Do(t.Context(), http.MethodGet, "/api/v1/"+path, nil, &out); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return out
}

func adminDo(t *testing.T, c *httpjson.Client, method, path string, in any) error {
	t.Helper()
	_, err := c.Do(t.Context(), method, "/api/v1/"+path, in, nil)
	return err
}

// adminMachine adds a machine that has room for two ordinary Linux VMs. Nothing
// really starts there.
func adminMachine(t *testing.T, s *testServer, name string) *agent.Link {
	t.Helper()
	facts := api.Facts{Hostname: name, Backends: []api.BackendFacts{{Name: "test", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}}
	m := s.machine(name, facts)
	_, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 1, Facts: facts, State: api.AgentState{
		Mode: "dedicated", Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 500}, CPURatio: 1,
		Images: []api.ImageState{{Name: "linux-x64", Phase: "ready"}},
	}}, nil)
	adminCheck(t, err)
	return m
}

// adminWorld is an installation with a machine, two accounts at GitHub that send
// jobs, one GitLab, and something in the cache.
func adminWorld(t *testing.T, edit ...func(*config.Server)) *testServer {
	t.Helper()
	// An App that is still signing leaves its targets as they are.
	app := func(c *config.Server) {
		c.GitHub = []config.GitHub{{Name: "main", ClientID: "Iv1", SignCommand: []string{os.Args[0], "sleep"}}}
	}
	s := startServer(t, append([]func(*config.Server){app}, edit...)...)
	adminMachine(t, s, "big")
	ctx, now := t.Context(), time.Now().UTC()

	for id, name := range map[string]string{"acme": "acme", "site": "me/site"} {
		adminCheck(t, s.db.PutTarget(ctx, &store.Target{ID: "tgt_" + id, Kind: "github", App: "main", Name: name, URL: "https://github.com/" + name, CreatedAt: now}))
		adminCheck(t, s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_" + id, TargetID: "tgt_" + id, Label: "runherd-linux"}))
	}
	adminCheck(t, s.db.PutScaleSet(ctx, &store.ScaleSet{ID: "set_mac", TargetID: "tgt_site", Label: "runherd-macos"}))
	adminCheck(t, s.db.PutInstance(ctx, &store.Instance{ID: "ins_old", State: api.InstanceGone, TargetID: "tgt_acme", AgentID: "agt_old", Result: &api.RunResult{ExitCode: 1}}))
	launch := func(l fleet.Launch, job string) string {
		t.Helper()
		l.Size = "runherd-linux"
		i, err := s.fleet.Launch(ctx, l)
		adminCheck(t, err)
		if job != "" {
			adminCheck(t, s.fleet.Update(ctx, i.ID, func(i *store.Instance) {
				i.State, i.JobID, i.StartedAt = api.InstanceRunning, job, now
				i.Report = &api.JobReport{Repository: map[string]string{"job_run": "acme/app", "job_site": "me/site"}[job]}
			}))
		}
		return i.ID
	}
	for n, j := range []*store.Job{
		{ID: "job_done", ScaleSetID: "set_acme", TargetID: "tgt_acme", Repo: "acme/app", State: api.JobCompleted, Result: "Failed", InstanceID: "ins_old", RunID: 7},
		{ID: "job_run", ScaleSetID: "set_acme", TargetID: "tgt_acme", Repo: "acme/app", State: api.JobRunning,
			InstanceID: launch(fleet.Launch{Purpose: api.PurposeGitHub, App: "main", TargetID: "tgt_acme", ScaleSetID: "set_acme"}, "job_run")},
		{ID: "job_site", ScaleSetID: "set_site", TargetID: "tgt_site", Repo: "me/site", State: api.JobRunning,
			InstanceID: launch(fleet.Launch{Purpose: api.PurposeGitHub, App: "main", TargetID: "tgt_site", ScaleSetID: "set_site"}, "job_site")},
		{ID: "job_wait", ScaleSetID: "set_acme", TargetID: "tgt_acme", Repo: "acme/lib", State: api.JobQueued},
		{ID: "job_mac", ScaleSetID: "set_mac", TargetID: "tgt_site", Repo: "me/site", State: api.JobAssigned, Label: "runherd-macos"},
	} {
		j.RequestID, j.Name, j.QueuedAt = int64(n+1), "build", now.Add(time.Duration(n-60)*time.Minute)
		if j.Label == "" {
			j.Label = "runherd-linux"
		}
		adminCheck(t, s.db.PutJob(ctx, j))
	}
	launch(fleet.Launch{Purpose: api.PurposeGitLab, Group: "lab"}, "") // finds no room

	for n, repo := range []string{"acme/app", "acme/app", "me/site"} {
		key := string(rune('a' + n))
		e := api.CacheEntry{Kind: api.CacheActions, Repo: repo, Scope: "refs/heads/main", Key: "deps-" + key, Version: "v"}
		adminCheck(t, s.db.ReserveCache(ctx, &store.CacheUpload{
			ID: key, Agent: "agt", Instance: "ins", RepoID: repo, Until: now.Add(time.Hour), Entry: e,
		}))
		_, err := s.db.CommitCache(ctx, key, "ins", "agt", "digest-"+key, 100)
		adminCheck(t, err)
	}
	return s
}

// adminTrail returns the audit log, one line per event.
// adminTrail returns what the audit log has, except for what a test begins with.
func adminTrail(t *testing.T, s *testServer) []string {
	t.Helper()
	events, err := s.db.Audit(t.Context(), 0, 1000)
	adminCheck(t, err)
	var out []string
	for _, e := range events {
		if e.Actor != "test" {
			detail, _ := json.Marshal(e.Detail)
			out = append(out, strings.Join([]string{e.Actor, e.Action, e.Object, string(detail)}, " "))
		}
	}
	return out
}

// TestAdminRoles sends every request as everybody.
func TestAdminRoles(t *testing.T) {
	s := adminWorld(t)
	yes, no := true, false
	endpoints := []struct {
		method, path string
		in           any
		least        api.Role // empty: any
		everywhere   bool     // concerns the whole installation
		want         string   // what those who may get; empty means success
	}{
		{"GET", "whoami", nil, "", false, ""},
		{"GET", "overview", nil, api.RoleViewer, false, ""},
		{"GET", "machines", nil, api.RoleViewer, true, ""},
		{"GET", "machines/big", nil, api.RoleViewer, true, ""},
		{"GET", "machines/none", nil, api.RoleViewer, true, api.CodeNotFound},
		{"PATCH", "machines/big", api.UpdateMachineRequest{Drained: &no}, api.RoleOperator, true, ""},
		{"PATCH", "machines/big", api.UpdateMachineRequest{Labels: map[string]string{"site": "lab"}}, api.RoleAdmin, true, ""},
		{"PATCH", "machines/none", api.UpdateMachineRequest{Drained: &yes}, api.RoleOperator, true, api.CodeNotFound},
		{"DELETE", "machines/none", nil, api.RoleAdmin, true, api.CodeNotFound},
		{"POST", "join", api.CreateJoinRequest{}, api.RoleAdmin, true, ""},
		{"GET", "targets", nil, api.RoleViewer, false, ""},
		{"PATCH", "targets/acme", api.UpdateTargetRequest{Paused: &no}, api.RoleOperator, false, ""},
		{"PATCH", "targets/none", api.UpdateTargetRequest{Paused: &no}, api.RoleOperator, false, api.CodeNotFound},
		{"GET", "jobs", nil, api.RoleViewer, false, ""},
		{"GET", "jobs/job_run", nil, api.RoleViewer, false, ""},
		{"GET", "jobs/none", nil, api.RoleViewer, false, api.CodeNotFound},
		{"POST", "jobs/job_done/stop", nil, api.RoleOperator, false, api.CodeConflict},
		{"POST", "jobs/job_wait/stop", nil, api.RoleOperator, false, api.CodeConflict},
		{"GET", "vms", nil, api.RoleViewer, false, ""},
		{"POST", "vms/none/stop", nil, api.RoleOperator, false, api.CodeNotFound},
		{"POST", "pause", api.ReasonRequest{Reason: "tests"}, api.RoleOperator, true, ""},
		{"POST", "resume", nil, api.RoleOperator, true, ""},
		{"GET", "sizes", nil, api.RoleViewer, false, ""},
		{"GET", "cache", nil, api.RoleViewer, false, ""},
		{"GET", "cache/entries?repo=acme/app", nil, api.RoleViewer, false, ""},
		{"GET", "cache/entries", nil, api.RoleViewer, false, api.CodeBadRequest},
		{"DELETE", "cache/entries?repo=acme/none", nil, api.RoleOperator, false, ""},
		{"DELETE", "cache/entries?all=true&prefix=none", nil, api.RoleOperator, true, ""},
		{"GET", "tokens", nil, api.RoleAdmin, true, ""},
		{"POST", "tokens", api.CreateTokenRequest{}, api.RoleAdmin, true, api.CodeBadRequest},
		{"DELETE", "tokens/none", nil, api.RoleAdmin, true, api.CodeNotFound},
		{"GET", "audit", nil, api.RoleAdmin, true, ""},
		{"GET", "audit/verify", nil, api.RoleAdmin, true, ""},
		{"POST", "login-link", nil, api.RoleAdmin, true, api.CodeConflict}, // there is no web interface
		{"GET", "apps", nil, api.RoleAdmin, true, ""},
		{"POST", "apps", api.ConnectGitHubRequest{}, api.RoleAdmin, true, api.CodeBadRequest},
		{"DELETE", "apps/none", nil, api.RoleAdmin, true, api.CodeNotFound},
		{"GET", "gitlab/cache", nil, api.RoleAdmin, true, ""},
		{"GET", "images", nil, api.RoleViewer, true, ""},
		{"POST", "images/none/build", nil, api.RoleAdmin, true, api.CodeNotFound},
		{"POST", "images/none/activate", nil, api.RoleAdmin, true, api.CodeNotFound},
	}
	for _, c := range []struct {
		role    api.Role
		targets []string
	}{
		{"", nil}, {api.RoleGitLab, nil}, {api.RoleViewer, nil}, {api.RoleOperator, nil}, {api.RoleAdmin, nil},
		{api.RoleViewer, []string{"acme"}}, {api.RoleOperator, []string{"acme"}}, {api.RoleAdmin, []string{"acme"}},
	} {
		client := s.person(c.role, c.targets...)
		if c.role == "" {
			client.Token = "wrong"
		}
		for _, e := range endpoints {
			want := e.want
			switch {
			case c.role == "":
				want = api.CodeUnauthorized
			case e.least != "" && !c.role.Allows(e.least), e.everywhere && c.targets != nil:
				want = api.CodeForbidden
			}
			err := adminDo(t, client, e.method, e.path, e.in)
			if want == "" && err != nil || want != "" && !httpjson.IsCode(err, want) {
				t.Errorf("%s %v: %s %s = %v, want %q", c.role, c.targets, e.method, e.path, err, want)
			}
		}
	}
}

// TestAdminTargets looks at an installation as somebody who may see a part.
func TestAdminTargets(t *testing.T) {
	s := adminWorld(t)
	names := func(c *httpjson.Client) string {
		var out []string
		for _, v := range adminGet[[]api.Target](t, c, "targets") {
			out = append(out, v.Name)
		}
		for _, v := range adminGet[[]api.Job](t, c, "jobs") {
			out = append(out, v.ID)
		}
		for _, v := range adminGet[[]api.Instance](t, c, "vms") {
			out = append(out, string(v.Purpose)+":"+v.Job)
		}
		for _, v := range adminGet[api.CacheSummary](t, c, "cache").Repos {
			out = append(out, v.Repo)
		}
		return strings.Join(out, " ")
	}
	for _, tt := range []struct {
		targets []string
		want    string
	}{
		{nil, "acme me/site job_mac job_wait job_site job_run job_done github:job_run github:job_site gitlab: acme/app me/site"},
		{[]string{"acme"}, "acme job_wait job_run job_done github:job_run acme/app"},
		{[]string{"ACME", "lab"}, "acme job_wait job_run job_done github:job_run gitlab: acme/app"},
		{[]string{"me"}, "me/site job_mac job_site github:job_site me/site"},
		{[]string{"me/site"}, "me/site job_mac job_site github:job_site me/site"},
		{[]string{"Acme/App"}, "job_run job_done github:job_run acme/app"},
		{[]string{"acme/lib", "me"}, "me/site job_mac job_wait job_site github:job_site me/site"},
		{[]string{"m", "acme/", "site"}, ""},
	} {
		if got := names(s.person(api.RoleViewer, tt.targets...)); got != tt.want {
			t.Errorf("%v sees\n%s, want\n%s", tt.targets, got, tt.want)
		}
	}

	c := s.person(api.RoleOperator, "acme")
	o := adminGet[api.Overview](t, c, "overview")
	if len(o.Machines) != 0 || len(o.Targets) != 1 || o.Queued != 1 || o.Running != 1 || o.Cache.Entries != 2 || o.Cache.Bytes != 200 || len(o.Problems) != 0 {
		t.Errorf("overview = %+v", o)
	}
	if got := adminGet[[]api.Job](t, c, "jobs?limit=1&state=running,completed"); len(got) != 1 || got[0].ID != "job_run" || got[0].Machine != "big" {
		t.Errorf("the newest = %+v", got)
	}
	single := s.person(api.RoleOperator, "acme/app")
	o = adminGet[api.Overview](t, single, "overview")
	if len(o.Targets) != 0 || o.Queued != 0 || o.Running != 1 || o.Cache.Entries != 2 {
		t.Errorf("overview for one repository = %+v", o)
	}
	if got := adminGet[api.JobDetail](t, single, "jobs/job_done"); got.Target != "acme" || got.URL != "https://github.com/acme/app/actions/runs/7" {
		t.Errorf("a job of one repository = %+v", got)
	}
	if err := adminDo(t, single, "PATCH", "targets/acme", api.UpdateTargetRequest{Paused: new(bool)}); !httpjson.IsCode(err, api.CodeNotFound) {
		t.Errorf("one repository can speak for its organization: %v", err)
	}
	if err := adminDo(t, single, "POST", "jobs/job_run/stop", nil); err != nil {
		t.Errorf("stopping a job of one repository: %v", err)
	}
	vm := adminGet[api.JobDetail](t, s.person(api.RoleViewer), "jobs/job_site").VM.ID
	no := false
	for _, e := range []struct {
		method, path string
		in           any
		want         string
	}{
		{"GET", "jobs/job_site", nil, api.CodeNotFound},
		{"POST", "jobs/job_site/stop", nil, api.CodeNotFound},
		{"POST", "vms/" + vm + "/stop", nil, api.CodeNotFound},
		{"PATCH", "targets/me/site", api.UpdateTargetRequest{Paused: &no}, api.CodeNotFound},
		{"PATCH", "targets/tgt_site", api.UpdateTargetRequest{Paused: &no}, api.CodeNotFound},
		{"GET", "cache/entries?repo=me/site", nil, api.CodeForbidden},
		{"DELETE", "cache/entries?repo=me/site", nil, api.CodeForbidden},
	} {
		if err := adminDo(t, c, e.method, e.path, e.in); !httpjson.IsCode(err, e.want) {
			t.Errorf("%s %s = %v, want %s", e.method, e.path, err, e.want)
		}
	}
}

func TestAdminStop(t *testing.T) {
	s := adminWorld(t)
	c := s.person(api.RoleOperator)
	adminCheck(t, adminDo(t, c, "POST", "jobs/job_site/stop", api.ReasonRequest{Reason: "wrong branch"}))
	if j := adminGet[api.JobDetail](t, c, "jobs/job_site"); j.VM.State != api.InstanceEnding || j.VM.Reason != "stopped by token:operator: wrong branch" {
		t.Errorf("a stopped job's VM = %+v", j.VM)
	}
	vm := adminGet[api.JobDetail](t, c, "jobs/job_run").Instance
	adminCheck(t, adminDo(t, c, "POST", "vms/"+vm+"/stop", nil))
	if i, _ := s.fleet.Instance(vm); i.State != api.InstanceEnding {
		t.Errorf("a stopped VM = %+v", i)
	}
	// GitHub notices minutes later, and only then do these jobs count as finished.
	for _, who := range []*httpjson.Client{c, s.person(api.RoleViewer, "me/site")} {
		if o := adminGet[api.Overview](t, who, "overview"); o.Running != 0 {
			t.Errorf("%d jobs run without a VM", o.Running)
		}
	}
	for _, j := range adminGet[[]api.Job](t, c, "jobs?state=running") {
		if j.State != api.JobEnding {
			t.Errorf("a job without a VM is %s", j.State)
		}
	}
	for i, want := range []string{
		`token:operator job.stop job_site {"name":"build","reason":"wrong branch","repo":"me/site","vm":"ins-`,
		`token:operator vm.stop ` + vm + ` {"job":"job_run","purpose":"github","size":"runherd-linux"}`,
	} {
		if got := adminTrail(t, s); len(got) != 2 || !strings.HasPrefix(got[i], want) {
			t.Errorf("audit = %q", got)
		}
	}
}

func TestAdminMachine(t *testing.T) {
	s := startServer(t)
	c := s.person(api.RoleAdmin)
	adminMachine(t, s, "big")
	id := adminGet[api.Machine](t, c, "machines/big").ID
	for _, purpose := range []api.Purpose{api.PurposeWarm, api.PurposeGitHub} {
		// A warm VM would be used for the other one.
		size := map[api.Purpose]string{api.PurposeWarm: "runherd-linux-small", api.PurposeGitHub: "runherd-linux"}[purpose]
		_, err := s.fleet.Launch(t.Context(), fleet.Launch{Purpose: purpose, Size: size})
		adminCheck(t, err)
	}
	change := func(in any) (m api.Machine, err error) {
		_, err = c.Do(t.Context(), "PATCH", "/api/v1/machines/"+id, in, &m)
		return m, err
	}

	yes, no := true, false
	m, err := change(api.UpdateMachineRequest{Drained: &yes, Reason: "new disk", Labels: map[string]string{"disk": "slow"}})
	if err != nil || !m.Drained || m.DrainReason != "new disk" || m.Labels["disk"] != "slow" {
		t.Errorf("drained = %+v, %v", m, err)
	}
	for _, i := range s.fleet.Instances(nil) {
		if ending := i.State == api.InstanceEnding; i.AgentID != id || ending != (i.Purpose == api.PurposeWarm) {
			t.Errorf("on the drained machine: %+v", i)
		}
	}
	m, err = change(api.UpdateMachineRequest{Drained: &no})
	if err != nil || m.Drained || m.DrainReason != "" || m.Labels["disk"] != "slow" {
		t.Errorf("back in service = %+v, %v", m, err)
	}
	m, err = change(json.RawMessage(`{"labels":{}}`))
	if err != nil || len(m.Labels) != 0 {
		t.Errorf("without labels = %+v, %v", m, err)
	}
	for _, bad := range []api.UpdateMachineRequest{
		{}, {Drained: &yes, Reason: "\x1b[2J"}, {Drained: &yes, Reason: "\u202eback to front"}, {Drained: &yes, Reason: strings.Repeat("a", 501)},
		{Labels: map[string]string{"a b": "c"}}, {Labels: map[string]string{"a": "b\nc"}},
	} {
		if _, err := change(bad); !httpjson.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%+v = %v", bad, err)
		}
	}
	adminCheck(t, adminDo(t, c, "DELETE", "machines/big", nil))
	if got := adminGet[[]api.Machine](t, c, "machines"); len(got) != 0 {
		t.Errorf("machines = %+v", got)
	}
	want := []string{
		`token:admin machine.update big {"drained":true,"id":"` + id + `","labels":{"disk":"slow"},"reason":"new disk"}`,
		`token:admin machine.update big {"drained":false,"id":"` + id + `"}`,
		`token:admin machine.update big {"id":"` + id + `","labels":{}}`,
		`token:admin machine.remove big {"id":"` + id + `","vms":2}`,
	}
	if got := adminTrail(t, s); !slices.Equal(got, want) {
		t.Errorf("audit = %q", got)
	}
}

func TestAdminWaiting(t *testing.T) {
	s := adminWorld(t, func(c *config.Server) { c.GitHub[0].MaxJobs = 2 })
	c := s.person(api.RoleOperator)
	why := func(c *httpjson.Client, job string) string {
		return strings.Join(adminGet[api.JobDetail](t, c, "jobs/"+job).Waiting, "\n")
	}
	// One more waits for a machine, which does not count.
	_, err := s.fleet.Launch(t.Context(), fleet.Launch{Purpose: api.PurposeGitHub, App: "main", Size: "runherd-linux", Max: 2})
	adminCheck(t, err)
	if got, want := why(c, "job_wait"), "the App main has 2 VMs, and max_jobs allows no more\nbig is full"; got != want {
		t.Errorf("full: %s", got)
	}
	if got, want := why(s.person(api.RoleViewer, "acme"), "job_wait"), "a machine is full"; !strings.Contains(got, want) || strings.Contains(got, "big") {
		t.Errorf("for somebody who may not see machines: %s", got)
	}
	if got, want := why(c, "job_mac"), "no machine can run runherd-macos, so waiting will not help\nbig cannot run macos/arm64"; !strings.HasSuffix(got, want) {
		t.Errorf("impossible: %s", got)
	}
	if got := why(c, "job_run"); got != "" {
		t.Errorf("running: %s", got)
	}
	yes := true
	adminCheck(t, adminDo(t, c, "PATCH", "targets/acme", api.UpdateTargetRequest{Paused: &yes}))
	adminCheck(t, adminDo(t, c, "POST", "pause", api.ReasonRequest{Reason: "power cut"}))
	if got, want := why(c, "job_wait"), "token:operator has paused everything: power cut\nacme is paused\n"; !strings.HasPrefix(got, want) {
		t.Errorf("paused: %s", got)
	}
	adminCheck(t, adminDo(t, c, "POST", "resume", nil))
	if o := adminGet[api.Overview](t, c, "overview"); o.Paused != nil || !o.Targets[0].Paused {
		t.Errorf("resumed: %+v", o)
	}

	_, err = s.db.UpdateTarget(t.Context(), "tgt_acme", func(row *store.Target) error { row.Paused, row.Error = false, "no permission"; return nil })
	adminCheck(t, err)
	for _, i := range s.fleet.Instances(func(i *store.Instance) bool { return i.ScaleSetID == "set_acme" }) {
		adminCheck(t, s.fleet.Update(t.Context(), i.ID, func(i *store.Instance) { i.State = api.InstanceBooting }))
	}
	if got, want := why(c, "job_wait"), "GitHub: no permission\n1 VM is starting for runherd-linux right now\n"; !strings.HasPrefix(got, want) {
		t.Errorf("starting: %s", got)
	}
	adminCheck(t, s.db.PutJob(t.Context(), &store.Job{ID: "job_old", RequestID: 9, ScaleSetID: "set_acme", TargetID: "tgt_acme", Label: "runherd-old", State: api.JobQueued}))
	if got := why(c, "job_old"); got != "There is no size runherd-old in the configuration any more." {
		t.Errorf("a size that is gone: %s", got)
	}
}

func TestAdminSizes(t *testing.T) {
	s := adminWorld(t)
	got := map[string]api.Size{}
	for _, size := range adminGet[[]api.Size](t, s.person(api.RoleViewer), "sizes") {
		got[size.Name] = size
	}
	// The machine is busy, which is no problem.
	if v := got["runherd-linux"]; v.Machines != 1 || v.Problem != "" || v.Resources.CPU != 4 {
		t.Errorf("linux = %+v", v)
	}
	if v := got["runherd-linux-large"]; v.Machines != 0 || v.Problem != "big has 16 GiB of memory for jobs, 32 GiB needed" {
		t.Errorf("large = %+v", v)
	}
	if v := got["runherd-macos"]; v.Machines != 0 || v.Problem != "big cannot run macos/arm64" {
		t.Errorf("macos = %+v", v)
	}
}

func TestAdminTokens(t *testing.T) {
	s := startServer(t)
	c := s.person(api.RoleAdmin)
	create := func(in api.CreateTokenRequest) (api.CreateTokenResponse, error) {
		var out api.CreateTokenResponse
		_, err := c.Do(t.Context(), "POST", "/api/v1/tokens", in, &out)
		return out, err
	}
	made, err := create(api.CreateTokenRequest{Name: "deploy", Role: api.RoleOperator, Targets: []string{"acme"}})
	adminCheck(t, err)
	if left := time.Until(made.Token.ExpiresAt); left < 89*24*time.Hour || left > 90*24*time.Hour || made.Token.CreatedBy != "token:admin" {
		t.Errorf("token = %+v", made.Token)
	}
	// The secret is enough to reach the server.
	access, err := pki.ParseAccess(made.Secret.Reveal())
	adminCheck(t, err)
	if len(access.Servers) == 0 || access.Fingerprint != s.ca.Fingerprint() {
		t.Errorf("access = %+v", access)
	}
	d := &httpjson.Client{HTTP: c.HTTP, Base: s.base, Token: api.Secret(access.Token)}
	if who := adminGet[api.WhoAmI](t, d, "whoami"); who.Name != "token:deploy" || who.Role != api.RoleOperator || !slices.Equal(who.Targets, []string{"acme"}) {
		t.Errorf("whoami = %+v", who)
	}
	list := adminGet[[]api.Token](t, c, "tokens")
	if i := slices.IndexFunc(list, func(t api.Token) bool { return t.Name == "deploy" }); i < 0 || time.Since(list[i].UsedAt) > time.Minute {
		t.Errorf("tokens = %+v", list)
	}
	// Neither the list nor the audit log gives a secret away.
	for _, path := range []string{"tokens", "audit"} {
		if raw := string(adminGet[json.RawMessage](t, c, path)); strings.Contains(raw, access.Token) || strings.Contains(strings.ToLower(raw), "secret") {
			t.Errorf("%s shows a secret: %s", path, raw)
		}
	}

	if _, err := create(api.CreateTokenRequest{Name: "deploy", Role: api.RoleViewer}); !httpjson.IsCode(err, api.CodeConflict) {
		t.Errorf("same name again: %v", err)
	}
	if _, err := create(api.CreateTokenRequest{Name: "lab", Role: api.RoleGitLab, TTLSeconds: 3600}); err != nil {
		t.Errorf("for GitLab: %v", err)
	}
	for _, bad := range []api.CreateTokenRequest{
		{Role: api.RoleViewer}, {Name: "a b", Role: api.RoleViewer}, {Name: "x"}, {Name: "x", Role: "root"},
		{Name: "x", Role: api.RoleViewer, TTLSeconds: 366 * 24 * 3600}, {Name: "x", Role: api.RoleViewer, TTLSeconds: -1},
		{Name: "x", Role: api.RoleViewer, Targets: []string{" "}},
	} {
		if _, err := create(bad); !httpjson.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%+v = %v", bad, err)
		}
	}

	adminCheck(t, adminDo(t, c, "DELETE", "tokens/deploy", nil))
	if err := adminDo(t, d, "GET", "whoami", nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("a deleted token: %v", err)
	}
	rows, err := s.db.Tokens(t.Context())
	adminCheck(t, err)
	for _, row := range rows {
		if row.Name == "lab" {
			row.ExpiresAt = time.Now().Add(-time.Second)
			adminCheck(t, s.db.PutToken(t.Context(), row))
		}
	}
	adminCheck(t, adminDo(t, c, "DELETE", "tokens/lab", nil))
}

func TestAdminExpiredToken(t *testing.T) {
	s := startServer(t)
	c := s.person(api.RoleViewer)
	adminCheck(t, adminDo(t, c, "GET", "whoami", nil))
	rows, err := s.db.Tokens(t.Context())
	adminCheck(t, err)
	rows[0].ExpiresAt = time.Now().Add(-time.Second)
	adminCheck(t, s.db.PutToken(t.Context(), rows[0]))
	if err := adminDo(t, c, "GET", "whoami", nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("an expired token: %v", err)
	}
}

func TestAdminActionReasons(t *testing.T) {
	s := adminWorld(t)
	c := s.person(api.RoleAdmin)
	for _, op := range []struct{ method, path string }{
		{"PATCH", "targets/acme"},
		{"DELETE", "cache/entries?repo=acme/app"},
		{"POST", "images/linux-x64/build"},
		{"POST", "images/old/activate"},
	} {
		err := adminDo(t, c, op.method, op.path, api.UpdateTargetRequest{Paused: new(true), Reason: "two\nlines"})
		if !httpjson.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%s %s accepted a multiline reason: %v", op.method, op.path, err)
		}
	}
	if trail := adminTrail(t, s); len(trail) != 0 {
		t.Fatalf("rejected updates changed the audit trail: %q", trail)
	}
	adminCheck(t, adminDo(t, c, "PATCH", "targets/acme", api.UpdateTargetRequest{Paused: new(true), Reason: " maintenance "}))
	adminCheck(t, adminDo(t, c, "DELETE", "cache/entries?repo=acme/app&prefix=deps-", api.ReasonRequest{Reason: "refresh dependencies"}))
	trail := adminTrail(t, s)
	if len(trail) != 2 || !strings.Contains(trail[0], `"paused":true,"reason":"maintenance"`) ||
		!strings.Contains(trail[1], `"prefix":"deps-","reason":"refresh dependencies"`) {
		t.Errorf("audit = %q", trail)
	}
}

func TestAdminCache(t *testing.T) {
	s := adminWorld(t)
	c := s.person(api.RoleOperator)
	if got := adminGet[[]api.CacheEntry](t, c, "cache/entries?repo=acme/app&limit=1"); len(got) != 1 {
		t.Errorf("entries = %+v", got)
	}
	var out api.PurgeResponse
	_, err := c.Do(t.Context(), "DELETE", "/api/v1/cache/entries?repo=acme/app&prefix=deps-a", nil, &out)
	if err != nil || out.Entries != 1 {
		t.Errorf("purged %+v, %v", out, err)
	}
	if got := adminGet[api.CacheSummary](t, c, "cache"); got.Entries != 2 || got.Bytes != 200 || len(got.Repos) != 2 {
		t.Errorf("left = %+v", got)
	}
}

func TestAdminProblems(t *testing.T) {
	s := startServer(t)
	c := s.person(api.RoleViewer)
	find := func(subject string) string {
		for _, p := range adminGet[api.Overview](t, c, "overview").Problems {
			if p.Subject == subject {
				if p.Fix == "" || p.Since.IsZero() {
					t.Errorf("problem %+v", p)
				}
				return p.Message
			}
		}
		return ""
	}
	if find("machines") == "" || find("targets") == "" {
		t.Error("an empty installation has no problems")
	}
	s.person(api.RoleGitLab)
	if got := find("targets"); got != "" {
		t.Errorf("with GitLab only: %s", got)
	}
	adminCheck(t, s.db.PutApp(t.Context(), &store.App{ID: "app", Name: "ours", URL: "https://github.com", ClientID: "Iv1"}))
	s.github.Refresh()
	eventually(t, "the problem of an App without a key", func() bool { return strings.Contains(find("ours"), "cannot be used") })

	s = adminWorld(t)
	c = s.person(api.RoleViewer)
	if got, want := find("me/site"), "1 job waits for runherd-macos, which no machine can run: big cannot run macos/arm64"; got != want {
		t.Errorf("stuck job: %s", got)
	}
	if find("machines") != "" || find("targets") != "" || find("acme") != "" || find("big") != "" {
		t.Errorf("too many problems: %+v", adminGet[api.Overview](t, c, "overview").Problems)
	}
	_, err := s.db.UpdateTarget(t.Context(), "tgt_acme", func(row *store.Target) error {
		row.Error, row.ErrorAt = "the App may not read this", time.Now()
		return nil
	})
	adminCheck(t, err)
	if got := find("acme"); got != "the App may not read this" {
		t.Errorf("target: %s", got)
	}
	adminCheck(t, s.db.PutScaleSet(t.Context(), &store.ScaleSet{ID: "set_old", TargetID: "tgt_site", Label: "runherd-old"}))
	for n := range int64(2) {
		adminCheck(t, s.db.PutJob(t.Context(), &store.Job{ID: "job_old" + strconv.FormatInt(n, 10), RequestID: 10 + n, ScaleSetID: "set_old", TargetID: "tgt_site",
			Label: "runherd-old", State: api.JobQueued, QueuedAt: time.Now().Add(-24 * time.Hour)}))
	}
	if got := find("me/site"); got != "2 jobs wait for runherd-old, which is not in the configuration any more" {
		t.Errorf("a size that is gone: %s", got)
	}

	const day = 24 * time.Hour
	for name, tt := range map[string]struct {
		role       api.Role
		used, ends time.Duration // from now
		want       string
	}{
		"soon":    {api.RoleGitLab, -time.Minute, 20 * day, "The access token of gitlab-runner ends on "},
		"over":    {api.RoleGitLab, -10*day - time.Hour, -10 * day, "The access token of gitlab-runner has ended on "},
		"later":   {api.RoleGitLab, -time.Minute, 40 * day, ""},
		"unused":  {api.RoleGitLab, -5 * day, 20 * day, ""},
		"swapped": {api.RoleGitLab, -20 * day, -10 * day, ""},
		"script":  {api.RoleOperator, -time.Minute, 20 * day, ""},
	} {
		now := time.Now().UTC()
		adminCheck(t, s.db.PutToken(t.Context(), &store.Token{Hash: name, Token: api.Token{ID: name, Name: name, Role: tt.role, UsedAt: now.Add(tt.used), ExpiresAt: now.Add(tt.ends)}}))
		if got := find(name); !strings.HasPrefix(got, tt.want) || (got == "") != (tt.want == "") {
			t.Errorf("token %s: %q, want %q", name, got, tt.want)
		}
	}
}

func TestAdminMachineProblems(t *testing.T) {
	now := time.Now()
	dedicated := api.AgentState{Mode: "dedicated"}
	for _, tt := range []struct {
		m    api.Machine
		want string
	}{
		{api.Machine{Name: "well", Online: true, State: dedicated}, ""},
		{api.Machine{Name: "gone", LastSeen: now, State: dedicated}, "The machine is offline."},
		{api.Machine{Name: "someone's laptop", LastSeen: now, State: api.AgentState{Mode: "shared"}}, ""},
		{api.Machine{Name: "drained", Drained: true, State: dedicated}, ""},
		{api.Machine{Name: "broken", Online: true, RestingSince: now, RestingUntil: now, RestReason: "the disk is full", State: dedicated},
			"VMs fail there before they get a job: the disk is full"},
		{api.Machine{Name: "cut off", Online: true, RestingSince: now, RestingUntil: now, RestReason: "no GitHub", NoGitHubSince: now, State: dedicated},
			"VMs there do not get through to GitHub, so they get no jobs."},
	} {
		got := ""
		for _, p := range machineProblems([]api.Machine{tt.m}) {
			got += p.Message
			if p.Subject != tt.m.Name || p.Since.IsZero() || p.Fix == "" {
				t.Errorf("problem = %+v", p)
			}
		}
		if got != tt.want {
			t.Errorf("%s: %q, want %q", tt.m.Name, got, tt.want)
		}
	}
}

func TestAdminAudit(t *testing.T) {
	file := filepath.Join(t.TempDir(), "audit.jsonl")
	s := startServer(t, func(c *config.Server) { c.Audit.File = file })
	c := s.person(api.RoleAdmin)
	copied := func(name string) (out []string) {
		b, _ := os.ReadFile(name)
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var e api.AuditEvent
			if json.Unmarshal([]byte(line), &e) == nil {
				out = append(out, e.Detail["reason"].(string))
			}
		}
		return out
	}
	pause := func(reason string) {
		t.Helper()
		adminCheck(t, adminDo(t, c, "POST", "pause", api.ReasonRequest{Reason: reason}))
	}
	pause("1")
	pause("2")
	eventually(t, "the copy", func() bool { return slices.Equal(copied(file), []string{"1", "2"}) })

	// Somebody rotates the file. Windows refuses that while it is open.
	eventually(t, "the file to be moved", func() bool { return os.Rename(file, file+".1") == nil })
	pause("3")
	eventually(t, "a new file", func() bool { return slices.Equal(copied(file), []string{"3"}) })

	// While it cannot be written, events wait and somebody is told.
	eventually(t, "the file to be removed", func() bool { return os.Remove(file) == nil })
	adminCheck(t, os.Mkdir(file, 0o700))
	pause("4")
	problem := func() string {
		for _, p := range adminGet[api.Overview](t, c, "overview").Problems {
			if p.Subject == "audit log" {
				return p.Message
			}
		}
		return ""
	}
	eventually(t, "the problem", func() bool { return strings.Contains(problem(), "audit.file") })
	adminCheck(t, os.Remove(file))
	adminCheck(t, os.WriteFile(file, []byte(`{"half":`), 0o600))
	pause("5")
	eventually(t, "the rest", func() bool { return slices.Equal(copied(file), []string{"4", "5"}) && problem() == "" })

	if got := adminGet[[]api.AuditEvent](t, c, "audit?after=1&limit=2"); len(got) != 2 || got[0].Seq != 2 {
		t.Errorf("events after 1 = %+v", got)
	}
	if got := adminGet[[]api.AuditEvent](t, c, "audit?limit=2"); len(got) != 2 || got[1].Seq != 5 {
		t.Errorf("newest events = %+v", got)
	}
	if got := adminGet[api.AuditVerifyResponse](t, c, "audit/verify"); got.Checked != 5 || got.Problem != "" {
		t.Errorf("verify = %+v", got)
	}
}

// TestAdminUnaudited has an audit log that takes no more events. Nothing may
// happen then.
func TestAdminUnaudited(t *testing.T) {
	s := adminWorld(t, uiOn(t))
	c := s.person(api.RoleAdmin)
	s.person(api.RoleViewer)
	b, link := uiOpen(s), uiLink(s, c)
	state := func() (out []string) {
		for _, path := range []string{"overview", "machines", "targets", "jobs", "vms", "tokens", "cache/entries?repo=acme/app"} {
			out = append(out, string(adminGet[json.RawMessage](t, c, path)))
		}
		return out
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(s.cfg.DataDir, "runherd.db")+"?_pragma=busy_timeout(5000)")
	adminCheck(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), "CREATE TRIGGER no_more BEFORE INSERT ON audit BEGIN SELECT RAISE(ABORT, 'no more'); END")
	adminCheck(t, err)

	before, yes := state(), true
	for _, tt := range []struct {
		method, path string
		in           any
	}{
		{"PATCH", "machines/big", api.UpdateMachineRequest{Drained: &yes, Labels: map[string]string{"site": "lab"}}},
		{"DELETE", "machines/big", nil},
		{"POST", "join", api.CreateJoinRequest{}},
		{"PATCH", "targets/acme", api.UpdateTargetRequest{Paused: &yes}},
		{"POST", "jobs/job_run/stop", nil},
		{"POST", "vms/" + s.fleet.Instances(nil)[0].ID + "/stop", nil},
		{"POST", "pause", nil},
		{"POST", "resume", nil},
		{"DELETE", "cache/entries?repo=acme/app", nil},
		{"POST", "tokens", api.CreateTokenRequest{Name: "new", Role: api.RoleViewer}},
		{"DELETE", "tokens/viewer", nil},
		{"POST", "login-link", nil},
	} {
		if err := adminDo(t, c, tt.method, tt.path, tt.in); !httpjson.IsCode(err, api.CodeInternal) {
			t.Errorf("%s %s = %v", tt.method, tt.path, err)
		}
	}
	if resp, _ := b.use(link); resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("signing in: %d", resp.StatusCode)
	}
	if _, code := b.who(); code != http.StatusUnauthorized {
		t.Errorf("signed in all the same: %d", code)
	}
	if diff := cmp.Diff(before, state()); diff != "" {
		t.Error(diff)
	}
}

// TestAdminTampering changes the audit log behind the server's back, as somebody
// with access to the database could.
func TestAdminTampering(t *testing.T) {
	forge := func(t *testing.T, s *testServer) {
		db, err := store.Open(t.Context(), "", filepath.Join(s.cfg.DataDir, "runherd.db"))
		adminCheck(t, err)
		defer db.Close()
		for range 4 {
			adminCheck(t, db.AppendAudit(t.Context(), &api.AuditEvent{Actor: "token:admin", Action: "nothing"}))
		}
	}
	for name, tt := range map[string]struct {
		statement string
		then      func(t *testing.T, s *testServer)
		want      string
	}{
		"changed":     {"UPDATE audit SET actor = 'nobody' WHERE seq = 2", nil, "the audit log was changed at or before event 2"},
		"no JSON":     {"UPDATE audit SET detail = 'x' WHERE seq = 4", nil, "the audit log was changed at or before event 4"},
		"removed":     {"DELETE FROM audit WHERE seq = 2", nil, "the audit log was changed at or before event 3"},
		"old ones":    {"DELETE FROM audit WHERE seq <= 2", nil, "the audit log was changed at or before event 3"},
		"cut off":     {"DELETE FROM audit WHERE seq > 2", nil, "event 4, and maybe some before it, was removed or replaced"},
		"all new":     {"DELETE FROM audit", forge, "event 4, and maybe some before it, was removed or replaced"},
		"no mark":     {"DELETE FROM kv WHERE id = 'audit.mark'", nil, "mark at the end of the audit log was removed"},
		"nothing":     {"DELETE FROM audit; DELETE FROM kv WHERE id = 'audit.mark'", nil, "mark at the end of the audit log was removed"},
		"forged mark": {"UPDATE kv SET value = 'x' WHERE id = 'audit.mark'", nil, "mark at the end of the audit log was replaced"},
	} {
		t.Run(name, func(t *testing.T) {
			data, file := t.TempDir(), filepath.Join(t.TempDir(), "audit.jsonl")
			here := func(c *config.Server) { c.DataDir, c.Audit.File = data, file }
			t.Run("first", func(t *testing.T) {
				s := startServer(t, here)
				c := s.person(api.RoleAdmin)
				for range 4 {
					adminCheck(t, adminDo(t, c, "POST", "resume", nil))
				}
				eventually(t, "the copy", func() bool { b, _ := os.ReadFile(file); return strings.Count(string(b), "\n") == 4 })
				eventually(t, "the mark", func() bool {
					m, _, err := s.admin.audit.mark(t.Context(), s.Server)
					return err == nil && m.Seq == 4
				})
				db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "runherd.db")+"?_pragma=busy_timeout(5000)")
				adminCheck(t, err)
				_, err = db.ExecContext(t.Context(), tt.statement)
				adminCheck(t, err)
				db.Close()
				if tt.then != nil {
					tt.then(t, s)
				}
				if got := adminGet[api.AuditVerifyResponse](t, c, "audit/verify"); !strings.Contains(got.Problem, tt.want) {
					t.Errorf("verify = %+v", got)
				}
			})
			// It is not forgotten, and everybody who opens the overview sees it. New
			// events are copied all the same.
			s := startServer(t, here)
			c := s.person(api.RoleAdmin)
			eventually(t, "the problem", func() bool {
				return slices.ContainsFunc(adminGet[api.Overview](t, c, "overview").Problems, func(p api.Problem) bool { return strings.Contains(p.Message, tt.want) })
			})
			adminCheck(t, adminDo(t, c, "POST", "pause", api.ReasonRequest{Reason: "afterwards"}))
			eventually(t, "the copy", func() bool { b, _ := os.ReadFile(file); return strings.Contains(string(b), "afterwards") })
			if got := adminGet[api.AuditVerifyResponse](t, c, "audit/verify"); !strings.Contains(got.Problem, tt.want) {
				t.Errorf("later, verify = %+v", got)
			}
		})
	}
}

// TestAdminRetention drops old events, but none that were not copied yet.
func TestAdminRetention(t *testing.T) {
	data, file := t.TempDir(), filepath.Join(t.TempDir(), "audit.jsonl")
	adminCheck(t, os.Mkdir(file, 0o700)) // nothing can be copied
	here := func(c *config.Server) {
		c.DataDir, c.Audit.File, c.Audit.Retention = data, file, config.Duration(time.Millisecond)
	}
	t.Run("copy fails", func(t *testing.T) {
		s := startServer(t, here)
		c := s.person(api.RoleAdmin)
		for range 3 {
			adminCheck(t, adminDo(t, c, "POST", "resume", nil))
		}
		// Old enough, but they came after the last attempt to copy.
		time.Sleep(5 * time.Millisecond)
		adminCheck(t, s.admin.audit.tidy(t.Context(), s.Server, time.Now()))
		if got := adminGet[api.AuditVerifyResponse](t, c, "audit/verify"); got.Checked != 3 || got.Problem != "" {
			t.Errorf("verify = %+v", got)
		}
	})
	t.Run("copy still fails", func(t *testing.T) {
		s := startServer(t, here)
		c := s.person(api.RoleAdmin)
		eventually(t, "the problem", func() bool {
			return slices.ContainsFunc(adminGet[api.Overview](t, c, "overview").Problems, func(p api.Problem) bool { return p.Subject == "audit log" })
		})
		if got := adminGet[api.AuditVerifyResponse](t, c, "audit/verify"); got.Checked != 3 || got.Problem != "" {
			t.Errorf("verify = %+v", got)
		}
	})
	adminCheck(t, os.Remove(file))
	s := startServer(t, here)
	c := s.person(api.RoleAdmin)
	eventually(t, "old events to go", func() bool { return adminGet[api.AuditVerifyResponse](t, c, "audit/verify").Checked == 1 })
	if b, _ := os.ReadFile(file); strings.Count(string(b), "\n") != 3 {
		t.Errorf("the copy has %q", b)
	}
	adminCheck(t, adminDo(t, c, "POST", "resume", nil))
	if got := adminGet[api.AuditVerifyResponse](t, c, "audit/verify"); got.Checked != 2 || got.Problem != "" {
		t.Errorf("verify = %+v", got)
	}
}
