// Package gitlab connects gitlab-runner to Runherd: a plugin for GitLab's fleeting,
// which gitlab-runner asks for machines, and the configuration that goes with it.
package gitlab

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
	"golang.org/x/crypto/ssh"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/version"
)

// InstanceGroup makes VMs for gitlab-runner. Its exported fields are the
// plugin_config in config.toml.
//
// It makes an SSH key when it starts and keeps it in memory. So its VMs are of no
// use to anybody else, and a group belongs to one plugin at a time: it ends its VMs
// when it stops, and those that a crashed predecessor left when it starts.
//
// VMs have no address in the LAN. Each gets a port on 127.0.0.1 here, for as long as
// it lives, from which connections go through the server and the VM's machine to
// port 22. gitlab-runner does not check host keys, which VMs make anew at every
// boot. It does not have to: the server is known by its fingerprint, and it knows
// its machines and their VMs, so nobody else can answer in a VM's place.
type InstanceGroup struct {
	Access     string `json:"access"`      // of a token with the role gitlab
	AccessFile string `json:"access_file"` // or the file that has it
	Group      string `json:"group"`       // each [[runners]] section needs its own
	Size       string `json:"size"`

	log        hclog.Logger
	connector  provider.ConnectorConfig
	server     *server
	key        []byte // PEM
	authorized string // the public half
	ctx        context.Context
	stop       context.CancelFunc
	wg         sync.WaitGroup

	mu  sync.Mutex
	vms map[string]*machine
}

type machine struct {
	platform api.Platform
	// found is set while gitlab-runner has not asked for the VM, as far as we know.
	found    bool
	ctx      context.Context
	cancel   context.CancelFunc
	listener net.Listener // from the first ConnectInfo on
}

func (g *InstanceGroup) newMachine(platform api.Platform, found bool) *machine {
	ctx, cancel := context.WithCancel(g.ctx)
	return &machine{platform: platform, found: found, ctx: ctx, cancel: cancel}
}

func (m *machine) close() {
	if m.listener != nil {
		m.listener.Close()
	}
	if m.cancel != nil {
		m.cancel()
	}
}

const maxAccessFileSize = 64 << 10

func readBoundedAccess(f *os.File, path string, size int64) (string, error) {
	if size > maxAccessFileSize {
		return "", fmt.Errorf("%s is too large (%d bytes)", path, size)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxAccessFileSize+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxAccessFileSize {
		return "", fmt.Errorf("%s is too large", path)
	}
	return string(b), nil
}

var _ provider.InstanceGroup = (*InstanceGroup)(nil)

func (g *InstanceGroup) Init(ctx context.Context, log hclog.Logger, settings provider.Settings) (provider.ProviderInfo, error) {
	none := provider.ProviderInfo{}
	if (g.Access == "") == (g.AccessFile == "") || g.Group == "" || g.Size == "" {
		return none, errors.New("plugin_config needs group, size, and either access_file or access")
	}
	text := g.Access
	if g.AccessFile != "" {
		var err error
		text, err = readAccessFile(g.AccessFile)
		if err != nil {
			return none, fmt.Errorf("access_file: %w", err)
		}
	}
	access, err := pki.ParseAccess(text)
	if err != nil {
		return none, fmt.Errorf("plugin_config: %w", err)
	}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		return none, err
	}
	block, err := ssh.MarshalPrivateKey(private, "runherd")
	if err != nil {
		return none, err
	}
	authorized, err := ssh.NewPublicKey(public)
	if err != nil {
		return none, err
	}
	g.log, g.connector, g.server = log, settings.ConnectorConfig, newServer(access)
	g.key, g.authorized = pem.EncodeToMemory(block), string(ssh.MarshalAuthorizedKey(authorized))
	g.ctx, g.stop = context.WithCancel(context.Background()) // ctx is only for this call
	g.vms = map[string]*machine{}
	if err := g.server.takeOver(ctx, api.GitLabInstancesRequest{Group: g.Group, Size: g.Size, AuthorizedKey: g.authorized}); err != nil {
		return none, fmt.Errorf("the Runherd server: %w", err)
	}
	return provider.ProviderInfo{
		ID: "runherd/" + g.Group, Version: version.Version,
		MaxSize:      math.MaxInt32, // that is up to max_instances here and gitlab.max_vms there
		Capabilities: []provider.Capability{provider.CapabilityDeletingFreesCapacity},
	}, nil
}

// Update reports the VMs of the group. The server takes the question as a sign
// that this plugin is alive.
func (g *InstanceGroup) Update(ctx context.Context, report func(id string, state provider.State)) error {
	list, err := g.server.list(ctx, g.Group)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	listed := map[string]bool{}
	for _, i := range list {
		listed[i.ID] = true
		vm := g.vms[i.ID]
		if vm == nil {
			// Its request succeeded but the answer got lost, so gitlab-runner is
			// about to ask again. Increase then counts this one. When it does not
			// ask, the next Update offers it nevertheless.
			if i.State != api.InstanceEnding {
				g.vms[i.ID] = g.newMachine(i.Platform, true)
			}
			continue
		}
		vm.found = false
		switch {
		case i.State == api.InstanceEnding:
			// Report StateDeleting once, then drop the VM so the next Update
			// omits it and fleeting prunes it even when no Decrease was sent.
			vm.close()
			delete(g.vms, i.ID)
			report(i.ID, provider.StateDeleting)
		case i.Usable:
			report(i.ID, provider.StateRunning)
		default:
			report(i.ID, provider.StateCreating)
		}
	}
	for id, vm := range g.vms {
		if !listed[id] {
			vm.close()
			delete(g.vms, id)
			// Not StateDeleted: gitlab-runner ignores that for a VM that it has
			// not heard of yet, and would then wait for it forever. It strikes a
			// VM that is deleting off its list with the next update.
			report(id, provider.StateDeleting)
		}
	}
	return nil
}

// Increase asks for n more VMs and returns how many come.
func (g *InstanceGroup) Increase(ctx context.Context, n int) (int, error) {
	got := 0
	g.mu.Lock()
	for _, vm := range g.vms {
		if vm.found && got < n {
			vm.found = false
			got++
		}
	}
	g.mu.Unlock()
	if got == n {
		return got, nil
	}
	list, err := g.server.launch(ctx, api.GitLabInstancesRequest{Group: g.Group, Size: g.Size, Count: n - got, AuthorizedKey: g.authorized})
	if err != nil {
		if got == 0 {
			return 0, err
		}
		g.log.Error("not all VMs could be made", "error", err)
		return got, nil // with an error the number would not count
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, i := range list {
		if vm := g.vms[i.ID]; vm != nil {
			vm.found = false
			continue
		}
		g.vms[i.ID] = g.newMachine(i.Platform, false)
	}
	if got += len(list); got < n {
		g.log.Warn("the server makes fewer VMs than asked for, see gitlab.max_vms in its configuration", "asked", n, "made", got)
	}
	return got, nil
}

// Decrease ends VMs. After a failure fleeting asks again for the rest.
func (g *InstanceGroup) Decrease(ctx context.Context, ids []string) ([]string, error) {
	for n, id := range ids {
		if err := g.server.end(ctx, id); err != nil {
			if n == 0 {
				return nil, err
			}
			g.log.Error("not all VMs could be ended", "error", err)
			return ids[:n], nil // with an error these would not count
		}
	}
	return ids, nil
}

// ConnectInfo tells gitlab-runner how to reach a VM. The answer stays the same for
// as long as the VM lives, because it is kept.
func (g *InstanceGroup) ConnectInfo(ctx context.Context, id string) (provider.ConnectInfo, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	vm := g.vms[id]
	if vm == nil {
		return provider.ConnectInfo{}, fmt.Errorf("there is no VM %s any more", id)
	}
	if vm.listener == nil {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return provider.ConnectInfo{}, err
		}
		vm.listener = l
		vmCtx := vm.ctx
		if vmCtx == nil {
			vmCtx = g.ctx
		}
		g.wg.Go(func() { g.carry(vmCtx, l, id) })
	}
	address := vm.listener.Addr().String()
	info := provider.ConnectInfo{ConnectorConfig: g.connector, ID: id, InternalAddr: address, ExternalAddr: address}
	system, user := string(vm.platform.OS), "runner"
	if vm.platform.OS == api.MacOS {
		system, user = "darwin", "admin" // whoever is logged in on the usual images
	}
	arch := map[api.Arch]string{api.X64: "amd64", api.ARM64: "arm64"}[vm.platform.Arch]
	info.OS, info.Arch, info.Username = cmp.Or(info.OS, system), cmp.Or(info.Arch, arch), cmp.Or(info.Username, user)
	// The guest lets in nothing but our key, and Windows has SSH as well.
	info.Protocol, info.Key, info.Password, info.UseStaticCredentials = provider.ProtocolSSH, g.key, "", false
	return info, nil
}

// carry takes connections for a VM until its listener is closed or vmCtx ends.
// One that does not get through is closed, which makes gitlab-runner try again.
func (g *InstanceGroup) carry(vmCtx context.Context, l net.Listener, id string) {
	for {
		c, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // such as too many open files
			g.log.Error("cannot take connections for a VM", "vm", id, "error", err)
			timer := time.NewTimer(time.Second)
			select {
			case <-timer.C:
			case <-vmCtx.Done():
				timer.Stop()
				return
			}
			continue
		}
		g.wg.Go(func() {
			defer c.Close()
			timeout := time.Duration(max(len(g.server.access.Servers), 1)) * g.server.attemptTimeout()
			ctx, cancel := context.WithTimeout(vmCtx, max(time.Minute, timeout))
			defer cancel()
			vm, err := g.server.dial(ctx, id)
			if err != nil {
				g.log.Error("cannot connect to a VM", "vm", id, "error", err)
				return
			}
			Join(vmCtx, c, vm)
		})
	}
}

// Heartbeat runs before every job, so that none is sent to a VM that has just
// gone.
func (g *InstanceGroup) Heartbeat(ctx context.Context, id string) error {
	list, err := g.server.list(ctx, g.Group)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(list, func(i api.GitLabInstance) bool { return i.ID == id && i.Usable }) {
		return provider.ErrInstanceUnhealthy
	}
	return nil
}

func (g *InstanceGroup) Suspend(context.Context, []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

func (g *InstanceGroup) Resume(context.Context, []string) ([]string, error) {
	return nil, provider.ErrSuspendResumeNotSupported
}

// Shutdown ends all VMs, because the key ends with this process. If the server
// cannot be reached, it ends them by itself after some minutes of silence.
func (g *InstanceGroup) Shutdown(ctx context.Context) error {
	g.stop()
	g.mu.Lock()
	ids := slices.Sorted(maps.Keys(g.vms))
	for _, vm := range g.vms {
		vm.close()
	}
	clear(g.vms)
	g.mu.Unlock()
	g.wg.Wait()
	var errs []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := g.server.end(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("end VM %s: %w", id, err))
			if ctx.Err() != nil {
				break
			}
		}
	}
	return errors.Join(errs...)
}
