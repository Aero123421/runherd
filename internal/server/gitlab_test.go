package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/connector"
	"gitlab.com/gitlab-org/fleeting/fleeting/integration"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
	"golang.org/x/crypto/ssh"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/gitlab"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/vm/vmtest"
)

// gitlabVMs plays the helper inside of every VM, and the SSH server as well. All
// VMs share one, which lets in the keys that any helper was given.
type gitlabVMs struct {
	*vmtest.Backend
	recordDir string

	mu   sync.Mutex
	keys map[string]bool
}

// gitlabStart starts a server and a machine whose VMs GitLab may use.
func gitlabStart(t *testing.T, edit ...func(*config.Server)) (*testServer, *gitlabVMs) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip(err) // on Windows it comes with Git
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	guest, err := os.Executable() // see TestMain
	if err != nil {
		t.Fatal(err)
	}
	v := &gitlabVMs{Backend: &vmtest.Backend{Dir: t.TempDir(), Guest: guest}, keys: map[string]bool{}}
	ctx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	port := gitlabPort
	gitlabPort = l.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() { // the server stops before
		gitlabPort = port
		stop()
		l.Close()
		wg.Wait()
		vms, _ := v.List(context.Background())
		for _, vm := range vms {
			_ = v.Destroy(context.Background(), vm.ID)
		}
	})
	s := startServer(t, edit...)

	facts := func(ctx context.Context) (api.Facts, error) {
		f, err := v.Probe(ctx)
		return api.Facts{Hostname: "one", Platform: api.HostPlatform(), Backends: []api.BackendFacts{f}}, err
	}
	f, _ := facts(t.Context())
	v.recordDir = t.TempDir()
	a, err := agent.New(ctx, agent.Options{
		Link: s.machine("one", f), VMDir: v.recordDir, Backend: v.Backend, Facts: facts, Log: s.log,
		GuestBinary: func(api.Platform) (string, error) { return guest, nil },
		State: func() api.AgentState {
			return api.AgentState{Accepting: true, Room: api.Resources{CPU: 64, MemoryMiB: 256 << 10, DiskGiB: 5000}, CPURatio: 1}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	wg.Go(func() { _ = a.Run(ctx) })
	wg.Go(func() { v.boot(ctx) })
	wg.Go(func() { v.serve(t, l) })
	eventually(t, "the machine", s.room)
	return s, v
}

// boot runs the helpers.
func (v *gitlabVMs) boot(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	seen := map[string]bool{}
	for ; ctx.Err() == nil; time.Sleep(10 * time.Millisecond) {
		files, _ := filepath.Glob(filepath.Join(v.Dir, "*", "bootstrap.json"))
		for _, file := range files {
			var b api.Bootstrap
			text, _ := os.ReadFile(file)
			if seen[file] || json.Unmarshal(text, &b) != nil {
				continue
			}
			seen[file] = true
			wg.Go(func() { v.help(ctx, b) })
		}
	}
}

func (v *gitlabVMs) help(ctx context.Context, b api.Bootstrap) {
	c := &httpjson.Client{HTTP: http.DefaultClient, Base: b.AgentURL, Token: b.Token}
	_, err := c.Do(ctx, http.MethodPost, "/guest/v1/hello", api.HelloRequest{Platform: api.Platform{OS: api.Linux, Arch: api.X64}}, nil)
	for err == nil {
		var a api.GuestAssignment
		var got bool
		if got, err = c.Do(ctx, http.MethodGet, "/guest/v1/assignment", nil, &a); got && a.Assignment.GitLab != nil {
			v.mu.Lock()
			v.keys[a.Assignment.GitLab.AuthorizedKey] = true
			v.mu.Unlock()
			_, _ = c.Do(ctx, http.MethodPost, "/guest/v1/listening", nil, nil)
			return
		}
	}
}

// serve is a small SSH server that runs commands on this machine.
func (v *gitlabVMs) serve(t *testing.T, l net.Listener) {
	_, private, _ := ed25519.GenerateKey(nil)
	host, err := ssh.NewSignerFromSigner(private)
	if err != nil {
		t.Error(err)
		return
	}
	conf := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		v.mu.Lock()
		defer v.mu.Unlock()
		if c.User() != "runner" || !v.keys[strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))] {
			return nil, errors.New("go away")
		}
		return nil, nil
	}}
	conf.AddHostKey(host)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		wg.Go(func() {
			defer c.Close()
			_, chans, reqs, err := ssh.NewServerConn(c, conf)
			if err != nil {
				return
			}
			wg.Go(func() { ssh.DiscardRequests(reqs) })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			for n := range chans {
				ch, reqs, err := n.Accept()
				if err != nil {
					return
				}
				wg.Go(func() { gitlabSession(ctx, ch, reqs) })
			}
		})
	}
}

func gitlabSession(ctx context.Context, ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for r := range reqs {
		var exe struct{ Command string }
		ok := r.Type == "exec" && ssh.Unmarshal(r.Payload, &exe) == nil
		_ = r.Reply(ok, nil)
		if !ok {
			continue
		}
		cmd := exec.CommandContext(ctx, "sh", "-c", exe.Command)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = ch, ch, ch.Stderr()
		cmd.WaitDelay = time.Second // on Windows what the shell has started outlives it
		_ = cmd.Run()
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(cmd.ProcessState.ExitCode())}))
		return
	}
}

// gitlabKey makes an SSH key as gitlab-runner's side sends it.
func gitlabKey(t *testing.T) string {
	t.Helper()
	public, _, _ := ed25519.GenerateKey(nil)
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return string(ssh.MarshalAuthorizedKey(key))
}

// gitlabAsk launches VMs and wants an error of the code, or none.
func gitlabAsk(t *testing.T, c *httpjson.Client, in api.GitLabInstancesRequest, code string) []api.GitLabInstance {
	t.Helper()
	in.Size = cmp.Or(in.Size, "runherd-linux")
	var out []api.GitLabInstance
	_, err := c.Do(t.Context(), http.MethodPost, "/api/v1/gitlab/instances", in, &out)
	if (code == "") != (err == nil) || err != nil && !httpjson.IsCode(err, code) {
		t.Fatalf("launching %+v: got %v, want %q", in, err, code)
	}
	return out
}

func gitlabList(t *testing.T, c *httpjson.Client, group string) []api.GitLabInstance {
	t.Helper()
	var out []api.GitLabInstance
	if _, err := c.Do(t.Context(), http.MethodGet, "/api/v1/gitlab/instances?group="+group, nil, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func gitlabEnd(t *testing.T, c *httpjson.Client, id string) error {
	t.Helper()
	_, err := c.Do(t.Context(), http.MethodDelete, "/api/v1/gitlab/instances/"+id, nil, nil)
	return err
}

// gitlabPlugin starts a plugin of its own for a group.
func gitlabPlugin(s *testServer, group string) (*gitlab.InstanceGroup, error) {
	s.t.Helper()
	c := s.person(api.RoleGitLab)
	g := &gitlab.InstanceGroup{Group: group, Size: "runherd-linux"}
	g.Access = pki.Access{Servers: []string{s.base}, Fingerprint: s.ca.Fingerprint(), Token: c.Token.Reveal()}.String()
	_, err := g.Init(s.t.Context(), hclog.NewNullLogger(), provider.Settings{ConnectorConfig: provider.ConnectorConfig{Timeout: 10 * time.Second}})
	return g, err
}

// gitlabUsable waits until gitlab-runner may use so many VMs.
func gitlabUsable(t *testing.T, g *gitlab.InstanceGroup, n int) (ids []string) {
	t.Helper()
	eventually(t, "usable VMs", func() bool {
		ids = nil
		err := g.Update(t.Context(), func(id string, state provider.State) {
			if state == provider.StateRunning {
				ids = append(ids, id)
			}
		})
		return err == nil && len(ids) == n
	})
	return ids
}

func gitlabDial(t *testing.T, g *gitlab.InstanceGroup, id string) connector.Client {
	t.Helper()
	info, err := g.ConnectInfo(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	c, err := connector.Dial(t.Context(), info, connector.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// TestGitLab goes the whole way of a job: plugin, server, agent, port 22.
func TestGitLab(t *testing.T) {
	s, v := gitlabStart(t, func(c *config.Server) { c.GitLab.MaxVMs = 2 })
	g, err := gitlabPlugin(s, "g")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := g.Increase(t.Context(), 3); n != 2 || err != nil {
		t.Fatalf("got %d VMs, %v, but gitlab.max_vms is 2", n, err)
	}
	ids := gitlabUsable(t, g, 2)
	c := gitlabDial(t, g, ids[0])
	in, out := make([]byte, 8<<20), &bytes.Buffer{}
	_, _ = rand.Read(in)
	if err := c.Run(t.Context(), connector.RunOptions{Command: "cat", Stdin: bytes.NewReader(in), Stdout: out}); err != nil || !bytes.Equal(in, out.Bytes()) {
		t.Errorf("%d of %d bytes came back, %v", out.Len(), len(in), err)
	}
	var exit *connector.ExitError
	if err := c.Run(t.Context(), connector.RunOptions{Command: "exit 3"}); !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Errorf("the job's failure became %v", err)
	}
	if i, _ := s.fleet.Instance(ids[0]); i.StartedAt.IsZero() || i.State != api.InstanceRunning {
		t.Errorf("a VM with a job is %s, started %s", i.State, i.StartedAt)
	}
	if i, _ := s.fleet.Instance(ids[1]); !i.StartedAt.IsZero() {
		t.Error("a VM that waits for a job counts as started")
	}

	// A VM that crashes takes its connections along, and room for another is there.
	v.Kill(ids[0])
	gitlabUsable(t, g, 1)
	if n, err := g.Increase(t.Context(), 1); n != 1 || err != nil {
		t.Fatal("got", n, err)
	}
	ids = gitlabUsable(t, g, 2)
	if done, err := g.Decrease(t.Context(), ids[:1]); err != nil || len(done) != 1 {
		t.Error("ended", done, err)
	}
	eventually(t, "the end of a VM", func() bool { return v.Count() == 1 })
	if err := g.Shutdown(t.Context()); err != nil {
		t.Error(err)
	}
	eventually(t, "the end of all VMs", func() bool { return v.Count() == 0 })
}

// TestGitLabTakeOver starts a second plugin for a group.
func TestGitLabTakeOver(t *testing.T) {
	s, _ := gitlabStart(t)
	first, err := gitlabPlugin(s, "g")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Increase(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	ids := gitlabUsable(t, first, 2)
	c := gitlabDial(t, first, ids[0])
	if _, err := gitlabPlugin(s, "g"); err == nil || !strings.Contains(err.Error(), "a group of its own") {
		t.Fatalf("took VMs from a gitlab-runner that has jobs: %v", err)
	}
	if other, err := gitlabPlugin(s, "h"); err != nil {
		t.Error("groups are in each other's way:", err)
	} else if err := other.Shutdown(t.Context()); err != nil {
		t.Error(err)
	}
	gitlabAsk(t, s.person(api.RoleGitLab), api.GitLabInstancesRequest{Group: "g", Count: 1, AuthorizedKey: gitlabKey(t)}, api.CodeConflict)
	gitlabUsable(t, first, 2)

	c.Close()
	var second *gitlab.InstanceGroup
	eventually(t, "the group", func() bool { second, err = gitlabPlugin(s, "g"); return err == nil })
	gitlabUsable(t, first, 0)
	if n, err := second.Increase(t.Context(), 1); n != 1 || err != nil {
		t.Error("got", n, err)
	}
	gitlabUsable(t, second, 1)
	if n, err := first.Increase(t.Context(), 1); n != 0 || err == nil {
		t.Error("two plugins share a group:", n, err)
	}
	_ = first.Shutdown(t.Context())
	if err := second.Shutdown(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestGitLabRules(t *testing.T) {
	s, v := gitlabStart(t, func(c *config.Server) { c.GitLab.MaxVMs = 3 })
	c, key := s.person(api.RoleGitLab), gitlabKey(t)
	want := func(code string, in api.GitLabInstancesRequest) []api.GitLabInstance {
		t.Helper()
		in.Group, in.AuthorizedKey = cmp.Or(in.Group, "g"), cmp.Or(in.AuthorizedKey, key)
		return gitlabAsk(t, c, in, code)
	}
	for _, role := range []api.Role{api.RoleViewer, api.RoleAdmin} {
		gitlabAsk(t, s.person(role), api.GitLabInstancesRequest{Group: "g", Count: 1, AuthorizedKey: key}, api.CodeForbidden)
	}
	want(api.CodeBadRequest, api.GitLabInstancesRequest{Count: -1})
	want(api.CodeBadRequest, api.GitLabInstancesRequest{Count: 1, Size: "huge"})
	want(api.CodeBadRequest, api.GitLabInstancesRequest{Count: 1, Group: "a\nb"})
	want(api.CodeBadRequest, api.GitLabInstancesRequest{Count: 1, AuthorizedKey: "ssh-rsa x"})
	want(api.CodeUnavailable, api.GitLabInstancesRequest{Count: 1, Size: "runherd-windows"})

	// Options in front of the key do not reach the guest.
	out := want("", api.GitLabInstancesRequest{Count: 1, AuthorizedKey: `command="rm -rf /" ` + key})
	if i, _ := s.fleet.Instance(out[0].ID); i.SSHKey != strings.TrimSpace(key) {
		t.Errorf("the key became %q", i.SSHKey)
	}
	if out = want("", api.GitLabInstancesRequest{Count: 5, Group: "h"}); len(out) != 2 {
		t.Errorf("got %d VMs, but only 2 were left", len(out))
	}
	want(api.CodeUnavailable, api.GitLabInstancesRequest{Count: 1})
	if got := gitlabList(t, c, "h"); len(got) != 2 {
		t.Errorf("the group has %+v", got)
	}

	// A token for one group sees nothing of the other.
	limited := s.person(api.RoleGitLab, "g")
	if got := gitlabList(t, limited, "g"); len(got) != 1 {
		t.Errorf("the group has %+v", got)
	}
	if _, err := limited.Do(t.Context(), http.MethodGet, "/api/v1/gitlab/instances?group=h", nil, nil); !httpjson.IsCode(err, api.CodeForbidden) {
		t.Error("saw another group:", err)
	}
	gitlabAsk(t, limited, api.GitLabInstancesRequest{Group: "h", Count: 1, AuthorizedKey: key}, api.CodeForbidden)
	if err := gitlabEnd(t, limited, out[0].ID); !httpjson.IsCode(err, api.CodeNotFound) {
		t.Error("ended a VM of another group:", err)
	}
	// GitHub's VMs are none of its business.
	i, err := s.fleet.Launch(t.Context(), fleet.Launch{Purpose: api.PurposeGitHub, Size: "runherd-linux"})
	if err != nil {
		t.Fatal(err)
	}
	if err := gitlabEnd(t, c, i.ID); !httpjson.IsCode(err, api.CodeNotFound) {
		t.Error("ended a VM of GitHub's:", err)
	}
	if err := s.fleet.End(t.Context(), i.ID, "test"); err != nil {
		t.Error(err)
	}

	// A VM that ends no longer counts.
	if err := gitlabEnd(t, c, out[0].ID); err != nil {
		t.Error(err)
	}
	want("", api.GitLabInstancesRequest{Count: 1})
	eventually(t, "the VM's end", func() bool { return httpjson.IsCode(gitlabEnd(t, c, out[0].ID), api.CodeNotFound) })

	if err := gitlabEnd(t, c, out[1].ID); err != nil {
		t.Error(err)
	}

	// Those that wait for a machine do not count, but only one more gets it.
	drain := func(yes bool) {
		t.Helper()
		if _, err := s.fleet.UpdateAgent(t.Context(), s.fleet.Machines()[0].ID, func(a *store.Agent) error { a.Drained = yes; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	placed := func() int {
		return len(s.fleet.Instances(func(i *store.Instance) bool { return i.Purpose == api.PurposeGitLab && i.Placed() }))
	}
	drain(true)
	want("", api.GitLabInstancesRequest{Count: 1})
	want("", api.GitLabInstancesRequest{Count: 1})
	drain(false)
	eventually(t, "a VM to get the machine", func() bool { return placed() > 2 })
	if n := placed(); n != 3 {
		t.Errorf("%d VMs have a machine, want 3", n)
	}
	if err := s.fleet.Pause(t.Context(), &api.Pause{Reason: "lunch"}); err != nil {
		t.Fatal(err)
	}
	want(api.CodeUnavailable, api.GitLabInstancesRequest{Count: 1})
	want("", api.GitLabInstancesRequest{Group: "new"})
	events, err := s.db.Audit(t.Context(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var did []string
	for _, e := range events {
		if strings.HasPrefix(e.Action, "gitlab.") {
			did = append(did, e.Actor+" "+e.Action+" "+e.Object)
		}
	}
	if len(did) > 0 {
		t.Errorf("the audit log is filled with daily work: %q", did)
	}
	// The pause ends the idle VMs. Keep the server and agent running until
	// the last asynchronous record write and removal have finished.
	eventually(t, "paused VMs and their records to disappear", func() bool {
		records, err := os.ReadDir(v.recordDir)
		return err == nil && len(records) == 0 && v.Count() == 0 && len(s.fleet.Instances(nil)) == 0
	})
}

func TestGitLabUpkeep(t *testing.T) {
	s, v := gitlabStart(t)
	later := func(d time.Duration) {
		t.Helper()
		if err := s.gitlab.upkeep(t.Context(), time.Now().Add(d)); err != nil {
			t.Error(err)
		}
	}
	g, err := gitlabPlugin(s, "g")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Increase(t.Context(), 2); err != nil {
		t.Fatal(err)
	}
	ids := gitlabUsable(t, g, 2)
	later(gitlabSilence - time.Minute)
	s.gitlab.mu.Lock()
	clear(s.gitlab.heard) // as after a restart of the server
	s.gitlab.mu.Unlock()
	later(gitlabSilence - time.Minute)
	c := gitlabDial(t, g, ids[0])
	later(gitlabSilence + time.Minute) // but a job runs
	gitlabUsable(t, g, 2)
	if err := c.Run(t.Context(), connector.RunOptions{Command: "true"}); err != nil {
		t.Error(err)
	}

	// Only a job goes on during a pause.
	if err := s.fleet.Pause(t.Context(), &api.Pause{}); err != nil {
		t.Fatal(err)
	}
	later(0)
	if got := gitlabUsable(t, g, 1); got[0] != ids[0] {
		t.Error("the pause has ended the VM with the job")
	}

	// The connections of a plugin that crashes break.
	c.Close()
	eventually(t, "the connection's end", func() bool {
		s.gitlab.mu.Lock()
		defer s.gitlab.mu.Unlock()
		return len(s.gitlab.conns) == 0
	})
	// A concurrent heartbeat check can defer an end to the next pass.
	// Keep running upkeep at the simulated time, just as the server does.
	expired := time.Now().Add(2*gitlabSilence + 2*time.Minute)
	eventually(t, "the end of the VMs", func() bool {
		if err := s.gitlab.upkeep(t.Context(), expired); err != nil {
			t.Fatal(err)
		}
		return v.Count() == 0
	})
}

// TestGitLabStop stops the server while a job is connected.
func TestGitLabStop(t *testing.T) {
	job := make(chan error, 1)
	s, _ := gitlabStart(t, func(*config.Server) {
		t.Cleanup(func() { // the server has stopped, and the machine has not
			select {
			case err := <-job:
				if err == nil {
					t.Error("the job ended well")
				}
			case <-time.After(5 * time.Second):
				t.Error("the job does not notice")
			}
		})
	})
	g, err := gitlabPlugin(s, "g")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Increase(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	info, err := g.ConnectInfo(t.Context(), gitlabUsable(t, g, 1)[0])
	if err != nil {
		t.Fatal(err)
	}
	out, in := io.Pipe()
	go func() {
		job <- connector.Run(context.Background(), info, connector.ConnectorOptions{
			RunOptions: connector.RunOptions{Command: "echo started; exec sleep 60", Stdout: in},
		})
		in.Close()
	}()
	if _, err := io.ReadFull(out, make([]byte, len("started\n"))); err != nil {
		t.Error(err)
	}
}

// TestGitLabProvisioning runs the plugin's binary the way gitlab-runner does.
func TestGitLabProvisioning(t *testing.T) {
	if os.Getenv("RUNHERD_TEST_SLOW") == "" {
		t.Skip("takes 20 seconds, set RUNHERD_TEST_SLOW=1 to run it")
	}
	s, v := gitlabStart(t)
	c := s.person(api.RoleGitLab)
	file := filepath.Join(t.TempDir(), "access")
	if err := os.WriteFile(file, []byte(pki.Access{Servers: []string{s.base}, Fingerprint: s.ca.Fingerprint(), Token: c.Token.Reveal()}.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	integration.TestProvisioning(t, integration.BuildPluginBinary(t, "../../cmd/fleeting-plugin-runherd", "fleeting-plugin-runherd"), integration.Config{
		PluginConfig: map[string]string{"access_file": file, "group": "g", "size": "runherd-linux"},
		MaxInstances: 3,
	})
	eventually(t, "the end of all VMs", func() bool { return v.Count() == 0 })
}
