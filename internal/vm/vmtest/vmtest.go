// Package vmtest is a backend without a hypervisor: a "VM" is a runherd-guest
// process with GitHub's runner replaced by a fake. It exists for tests and gives
// no isolation whatsoever.
package vmtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm"
)

// Backend runs guests as processes.
type Backend struct {
	Dir    string // one directory per VM
	Guest  string // the runherd-guest binary
	Runner string // directory with a run.sh, of which every VM gets a copy
	// StartDelay and StartError make starts slow or fail.
	StartDelay time.Duration
	StartError func(vm.Spec) error
	Platforms  []api.Platform // default: Linux on x64

	mu    sync.Mutex
	addr  string
	procs map[string]*proc
	specs []vm.Spec // everything that was started
	Disks map[string][]vm.Disk
	want  []api.ImageSpec
	Slow  bool // what Yield was last told
}

type proc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (b *Backend) Name() string { return "test" }

func (b *Backend) Probe(context.Context) (api.BackendFacts, error) {
	p := b.Platforms
	if p == nil {
		p = []api.Platform{{OS: api.Linux, Arch: api.X64}}
	}
	return api.BackendFacts{Name: b.Name(), Guests: p, AttachDisk: true}, nil
}

func (b *Backend) Listen(ctx context.Context, _ int) (net.Listener, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.addr == "" {
		b.addr = "127.0.0.1:0"
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", b.addr)
	if err != nil {
		return nil, "", err
	}
	b.addr = l.Addr().String() // guests keep it when the agent restarts
	return l, "http://" + b.addr, nil
}

func (b *Backend) Configure(context.Context, api.Reach) error { return nil }

func (b *Backend) Start(ctx context.Context, s vm.Spec) error {
	if b.StartDelay > 0 {
		time.Sleep(b.StartDelay)
	}
	if b.StartError != nil {
		if err := b.StartError(s); err != nil {
			return err
		}
	}
	b.mu.Lock() // so that List, at the end of a test, waits for it
	defer b.mu.Unlock()
	dir := filepath.Join(b.Dir, s.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	boot, err := json.Marshal(s.Bootstrap)
	if err != nil {
		return err
	}
	file := filepath.Join(dir, "bootstrap.json")
	if err := os.WriteFile(file, boot, 0o600); err != nil {
		return err
	}
	log, err := os.Create(filepath.Join(dir, "console.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	runner := b.Runner
	if runner != "" {
		runner = filepath.Join(dir, "runner")
		if err := copyTree(b.Runner, runner); err != nil {
			return err
		}
	}
	cmd := exec.Command(b.Guest, "run", "--bootstrap", file, "--runner", runner, "--state", filepath.Join(dir, "state"))
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
	ownGroup(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	p := &proc{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(p.done) }()
	if b.procs == nil {
		b.procs = map[string]*proc{}
	}
	b.procs[s.ID] = p
	b.specs = append(b.specs, s)
	return nil
}

// copyTree makes links instead of copies, which is enough because guests replace the
// files of their runner and never write to them.
func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		copied := filepath.Join(to, strings.TrimPrefix(path, from))
		switch {
		case err != nil:
			return err
		case d.IsDir():
			return os.MkdirAll(copied, 0o700)
		}
		return os.Link(path, copied)
	})
}

func (b *Backend) List(context.Context) ([]vm.State, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []vm.State
	for id, p := range b.procs {
		running := true
		select {
		case <-p.done:
			running = false
		default:
		}
		out = append(out, vm.State{ID: id, Running: running})
	}
	return out, nil
}

// Kill ends a VM as if it had crashed.
func (b *Backend) Kill(id string) {
	b.mu.Lock()
	p := b.procs[id]
	b.mu.Unlock()
	if p != nil {
		killGroup(p.cmd)
		<-p.done
	}
}

func (b *Backend) Destroy(_ context.Context, id string) error {
	b.Kill(id)
	b.mu.Lock()
	delete(b.procs, id)
	b.mu.Unlock()
	return os.RemoveAll(filepath.Join(b.Dir, id))
}

// Started lists all VMs that there ever were, in the order of their starts.
func (b *Backend) Started() []vm.Spec {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.specs)
}

// Count returns how many VMs exist.
func (b *Backend) Count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.procs)
}

func (b *Backend) Attach(_ context.Context, id string, d vm.Disk) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.procs[id] == nil {
		return fmt.Errorf("there is no VM %s", id)
	}
	if b.Disks == nil {
		b.Disks = map[string][]vm.Disk{}
	}
	b.Disks[id] = append(b.Disks[id], d)
	return nil
}

func (b *Backend) Dial(ctx context.Context, id string, port int) (net.Conn, error) {
	if b.Count() == 0 {
		return nil, errors.New("there is no VM")
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", port))
}

func (b *Backend) Yield(_ context.Context, yield bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Slow = yield
	return nil
}

func (b *Backend) Images() vm.Images { return images{b} }

// images are ready the moment someone wants them.
type images struct{ b *Backend }

func (i images) Want(s api.AgentSettings) {
	i.b.mu.Lock()
	defer i.b.mu.Unlock()
	i.b.want = s.Images
}

func (i images) States() []api.ImageState {
	i.b.mu.Lock()
	defer i.b.mu.Unlock()
	var out []api.ImageState
	for _, s := range i.b.want {
		out = append(out, api.ImageState{Name: s.Name, Digest: s.Digest, Phase: "ready"})
	}
	return out
}
