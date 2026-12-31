package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
	"golang.org/x/crypto/ssh"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

// fake is a Runherd installation with a few servers, one of which leads. VMs only
// change when a test changes them.
type fake struct {
	t       *testing.T
	access  pki.Access
	servers []*httptest.Server

	mu      sync.Mutex
	leader  int
	vms     map[string]*api.GitLabInstance
	size    api.Platform // of the VMs it makes
	made    int
	most    int             // VMs that one request makes, 0 for all
	lose    bool            // the answers to launches
	forget  bool            // new VMs, as when the server starts anew
	begun   []string        // keys of the plugins that took over
	refused map[string]bool // VMs that cannot be reached
}

func newFake(t *testing.T, servers int) *fake {
	dir := t.TempDir()
	s, err := store.Open(t.Context(), "", filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(dir, "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Open(t.Context(), s, box)
	if err != nil {
		t.Fatal(err)
	}
	f := &fake{t: t, vms: map[string]*api.GitLabInstance{}, size: api.Platform{OS: api.Linux, Arch: api.X64}, refused: map[string]bool{}}
	f.access = pki.Access{Fingerprint: ca.Fingerprint(), Token: "secret"}
	for n := range servers {
		srv := httptest.NewUnstartedServer(f.handler(n))
		srv.TLS = ca.ServerTLS()
		srv.Config.ErrorLog = hclog.NewNullLogger().StandardLogger(nil)
		srv.StartTLS()
		t.Cleanup(srv.Close)
		f.servers = append(f.servers, srv)
		f.access.Servers = append(f.access.Servers, srv.URL)
	}
	return f
}

func (f *fake) handler(n int) http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, fn func(w http.ResponseWriter, r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			defer f.mu.Unlock()
			var out any
			err := error(httpjson.Errorf(api.CodeNotLeader, "server %d does not lead", n))
			if r.Header.Get("Authorization") != "Bearer secret" {
				err = httpjson.Errorf(api.CodeUnauthorized, "who are you?")
			} else if n == f.leader {
				out, err = fn(w, r)
			}
			if err != nil {
				httpjson.WriteError(nil, w, r, err)
			} else if out != nil {
				_ = json.NewEncoder(w).Encode(out)
			}
		})
	}
	const path = "/api/v1/gitlab/instances"
	handle("GET "+path, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		out := []api.GitLabInstance{}
		for _, id := range slices.Sorted(maps.Keys(f.vms)) {
			out = append(out, *f.vms[id])
		}
		return out, nil
	})
	handle("POST "+path, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		var in api.GitLabInstancesRequest
		if err := httpjson.Read(r, &in); err != nil {
			return nil, err
		}
		if in.Group != "group" || in.Size != "size" {
			f.t.Errorf("unexpected request %+v", in)
		}
		out := []api.GitLabInstance{}
		if in.Count == 0 {
			f.begun = append(f.begun, in.AuthorizedKey)
			clear(f.vms)
			return out, nil
		}
		if f.most > 0 {
			in.Count = min(in.Count, f.most)
		}
		for range in.Count {
			f.made++
			vm := api.GitLabInstance{ID: fmt.Sprintf("vm%d", f.made), State: api.InstancePending, Platform: f.size}
			f.vms[vm.ID] = &vm
			out = append(out, vm)
		}
		if f.forget {
			clear(f.vms)
		}
		if f.lose {
			panic(http.ErrAbortHandler)
		}
		return out, nil
	})
	handle("DELETE "+path+"/{id}", func(w http.ResponseWriter, r *http.Request) (any, error) {
		vm := f.vms[r.PathValue("id")]
		if vm == nil {
			return nil, httpjson.Errorf(api.CodeNotFound, "no such VM")
		}
		vm.State, vm.Usable = api.InstanceEnding, false
		w.WriteHeader(http.StatusNoContent)
		return nil, nil
	})
	handle("GET "+path+"/{id}/ssh", func(w http.ResponseWriter, r *http.Request) (any, error) {
		id := r.PathValue("id")
		if f.vms[id] == nil || f.refused[id] {
			return nil, httpjson.Errorf(api.CodeConflict, "the VM is not ready")
		}
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return nil, err
		}
		_ = c.SetDeadline(time.Time{})
		f.t.Cleanup(func() { c.Close() })
		go func() { // the VM says its name, and then what it hears
			defer c.Close()
			_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+api.TunnelProtocol+"\r\n\r\n"+id+"\n")
			_, _ = io.Copy(c, rw)
		}()
		return nil, nil
	})
	return mux
}

// change does something to the VMs of the server.
func (f *fake) change(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fake) plugin(settings provider.Settings) *InstanceGroup {
	f.t.Helper()
	g := &InstanceGroup{Access: f.access.String(), Group: "group", Size: "size"}
	if _, err := g.Init(f.t.Context(), hclog.NewNullLogger(), settings); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = g.Shutdown(context.Background()) })
	return g
}

// sees checks what the plugin tells gitlab-runner about the VMs.
func (f *fake) sees(g *InstanceGroup, want ...string) {
	f.t.Helper()
	got := []string{}
	if err := g.Update(f.t.Context(), func(id string, s provider.State) { got = append(got, id+" "+string(s)) }); err != nil {
		f.t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		f.t.Fatalf("gitlab-runner sees %q, want %q", got, want)
	}
}

// increases asks for n VMs and wants some of them.
func (f *fake) increases(g *InstanceGroup, n, want int) {
	f.t.Helper()
	if got, err := g.Increase(f.t.Context(), n); got != want || err != nil {
		f.t.Fatalf("asked for %d VMs and got %d, %v, want %d", n, got, err, want)
	}
}

func TestScale(t *testing.T) {
	t.Parallel()
	f := newFake(t, 1)
	f.vms["old"] = &api.GitLabInstance{ID: "old", State: api.InstanceReady}
	g := f.plugin(provider.Settings{})
	if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(f.begun[0])); err != nil {
		t.Error("not an SSH key:", err)
	}
	f.sees(g)
	f.increases(g, 3, 3)
	f.sees(g, "vm1 creating", "vm2 creating", "vm3 creating")
	f.change(func() {
		f.most = 1
		f.vms["vm1"].Usable, f.vms["vm2"].State = true, api.InstanceBooting
		delete(f.vms, "vm3")
	})
	f.increases(g, 2, 1)
	f.sees(g, "vm1 running", "vm2 creating", "vm3 deleting", "vm4 creating")
	if done, err := g.Decrease(t.Context(), []string{"vm1", "vm3"}); err != nil || len(done) != 2 {
		t.Error("ended only", done, err)
	}
	f.sees(g, "vm1 deleting", "vm2 creating", "vm4 creating")
	if err := g.Shutdown(t.Context()); err != nil {
		t.Error(err)
	}
	for _, vm := range f.vms {
		if vm.State != api.InstanceEnding {
			t.Errorf("%s has been forgotten", vm.ID)
		}
	}
}

func TestLostAnswer(t *testing.T) {
	t.Parallel()
	f := newFake(t, 1)
	g := f.plugin(provider.Settings{})
	f.change(func() { f.lose = true })
	if n, err := g.Increase(t.Context(), 2); n != 0 || err == nil {
		t.Fatal("got", n, err)
	}
	f.change(func() { f.lose = false })
	f.sees(g)
	f.increases(g, 1, 1)
	f.increases(g, 2, 2)
	if f.made != 3 {
		t.Errorf("there are %d VMs for 3 requests", f.made)
	}
	f.sees(g, "vm1 creating", "vm2 creating", "vm3 creating")

	// gitlab-runner has changed its mind in between, but gets to know of the VM.
	f.change(func() { f.lose = true })
	if n, err := g.Increase(t.Context(), 1); n != 0 || err == nil {
		t.Fatal("got", n, err)
	}
	f.sees(g, "vm1 creating", "vm2 creating", "vm3 creating")
	f.sees(g, "vm1 creating", "vm2 creating", "vm3 creating", "vm4 creating")
}

// VMs that are gone before gitlab-runner has heard of them do not keep their
// place in its books.
func TestForgotten(t *testing.T) {
	t.Parallel()
	f := newFake(t, 1)
	f.forget = true
	const often = 10 * time.Millisecond
	p, err := fleeting.Init(t.Context(), hclog.NewNullLogger(), &InstanceGroup{Access: f.access.String(), Group: "group", Size: "size"},
		fleeting.WithMaxSize(1), fleeting.WithUpdateInterval(often), fleeting.WithUpdateIntervalWhenExpecting(often))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Shutdown(context.Background())
	p.Request(2)
	made := 0
	for deadline := time.Now().Add(10 * time.Second); made < 2; time.Sleep(often) {
		if time.Now().After(deadline) {
			t.Fatal("gitlab-runner waits for a VM that is gone")
		}
		f.change(func() { made = f.made })
	}
}

func TestFailover(t *testing.T) {
	t.Parallel()
	f := newFake(t, 3)
	f.leader = 1
	g := f.plugin(provider.Settings{})
	f.increases(g, 1, 1)
	f.change(func() { f.leader = 2 })
	if _, err := g.Increase(t.Context(), 1); !httpjson.IsCode(err, api.CodeNotLeader) {
		t.Error("asked for VMs twice, perhaps:", err)
	}
	f.sees(g, "vm1 creating")
	f.increases(g, 1, 1)
	f.servers[2].CloseClientConnections()
	f.servers[2].Close()
	f.change(func() { f.leader = 0 })
	f.sees(g, "vm1 creating", "vm2 creating")
	f.increases(g, 1, 1)
	f.servers[0].CloseClientConnections()
	f.servers[0].Close()
	if err := g.Update(t.Context(), func(string, provider.State) { t.Error("made something up") }); err == nil {
		t.Error("nobody leads, and nobody notices")
	}
}

func TestConnect(t *testing.T) {
	t.Parallel()
	f := newFake(t, 2)
	g := f.plugin(provider.Settings{})
	f.increases(g, 2, 2)
	addresses := map[string]string{}
	address := func(id string) string {
		t.Helper()
		info, err := g.ConnectInfo(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if a := addresses[id]; a != "" && a != info.InternalAddr {
			t.Errorf("%s has moved from %s to %s", id, a, info.InternalAddr)
		}
		addresses[id] = info.InternalAddr
		return info.InternalAddr
	}
	reach := func(id string) (net.Conn, error) {
		t.Helper()
		c, err := net.Dial("tcp", address(id))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		const words = "over there"
		_, _ = io.WriteString(c, words)
		got := make([]byte, len(id)+1+len(words))
		if _, err := io.ReadFull(c, got); err != nil {
			return nil, err
		}
		if string(got) != id+"\n"+words {
			t.Errorf("%s answers %q", id, got)
		}
		return c, nil
	}
	first, err := reach("vm1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reach("vm2"); err != nil {
		t.Fatal(err)
	}
	f.change(func() { f.refused["vm1"] = true })
	if _, err := reach("vm1"); !errors.Is(err, io.EOF) && !strings.Contains(fmt.Sprint(err), "reset") && !strings.Contains(fmt.Sprint(err), "forcibly closed") {
		t.Error("a VM that cannot be reached answers", err)
	}
	f.change(func() { f.refused["vm1"], f.leader = false, 1 })
	if _, err := reach("vm1"); err != nil {
		t.Error("does not try again:", err)
	}
	if _, err := io.WriteString(first, "x"); err != nil {
		t.Error("lost an old connection:", err)
	}

	f.change(func() { delete(f.vms, "vm1") })
	f.sees(g, "vm1 deleting", "vm2 creating")
	if c, err := net.Dial("tcp", addresses["vm1"]); err == nil {
		c.Close()
		t.Error("still takes connections for a VM that is gone")
	}
	if _, err := g.ConnectInfo(t.Context(), "vm1"); err == nil {
		t.Error("made up an address")
	}
	second, err := reach("vm2")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Shutdown(t.Context()); err != nil {
		t.Error(err)
	}
	if n, err := second.Read(make([]byte, 1)); err == nil {
		t.Error("a connection survived the end and brought", n)
	}
}

func TestConnectInfo(t *testing.T) {
	t.Parallel()
	f := newFake(t, 1)
	info := func(p api.Platform, c provider.ConnectorConfig) provider.ConnectInfo {
		t.Helper()
		f.change(func() { f.size = p })
		g := f.plugin(provider.Settings{ConnectorConfig: c})
		f.increases(g, 1, 1)
		info, err := g.ConnectInfo(t.Context(), slices.Collect(maps.Keys(g.vms))[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ssh.ParsePrivateKey(info.Key); err != nil {
			t.Error("the key is of no use:", err)
		}
		return info
	}
	for _, test := range []struct {
		platform api.Platform
		want     string
	}{
		{api.Platform{OS: api.Linux, Arch: api.X64}, "linux amd64 runner ssh"},
		{api.Platform{OS: api.MacOS, Arch: api.ARM64}, "darwin arm64 admin ssh"},
		{api.Platform{OS: api.Windows, Arch: api.X64}, "windows amd64 runner ssh"},
	} {
		i := info(test.platform, provider.ConnectorConfig{})
		if got := fmt.Sprint(i.OS, " ", i.Arch, " ", i.Username, " ", i.Protocol); got != test.want {
			t.Errorf("%s: %s, want %s", test.platform, got, test.want)
		}
	}
	i := info(api.Platform{OS: api.MacOS, Arch: api.ARM64}, provider.ConnectorConfig{Username: "me", Timeout: time.Hour})
	if i.Username != "me" || i.Timeout != time.Hour {
		t.Errorf("ignores connector_config: %+v", i.ConnectorConfig)
	}
}

func TestInit(t *testing.T) {
	t.Parallel()
	f := newFake(t, 1)
	file := filepath.Join(t.TempDir(), "access")
	if err := os.WriteFile(file, []byte(f.access.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wrong := f.access
	wrong.Token = "x"
	gone := f.access
	gone.Servers = []string{"https://127.0.0.1:1"}
	for _, test := range []struct {
		g    *InstanceGroup
		want string
	}{
		{&InstanceGroup{AccessFile: file, Group: "group", Size: "size"}, ""},
		{&InstanceGroup{AccessFile: file, Group: "group"}, "needs group, size"},
		{&InstanceGroup{Group: "group", Size: "size"}, "access_file or access"},
		{&InstanceGroup{AccessFile: file, Access: "x", Group: "group", Size: "size"}, "either"},
		{&InstanceGroup{AccessFile: file + "x", Group: "group", Size: "size"}, "access_file: open"},
		{&InstanceGroup{Access: "x", Group: "group", Size: "size"}, "plugin_config: "},
		{&InstanceGroup{Access: wrong.String(), Group: "group", Size: "size"}, "who are you?"},
		{&InstanceGroup{Access: gone.String(), Group: "group", Size: "size"}, "refused"},
	} {
		info, err := test.g.Init(t.Context(), hclog.NewNullLogger(), provider.Settings{})
		if (err == nil) != (test.want == "") || !strings.Contains(fmt.Sprint(err), test.want) {
			t.Errorf("got %v, want %q", err, test.want)
		}
		if err == nil && (info.ID != "runherd/group" || info.MaxSize < 1000) {
			t.Errorf("got %+v", info)
		}
	}
}
