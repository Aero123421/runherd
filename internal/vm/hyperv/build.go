package hyperv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/vm"
)

// maxConsole bounds what a build can print into its file.
const maxConsole = vm.DefaultConsoleLimit

// Build implements vm.Builder. Hyper-V does not know QCOW2, so the VM works on a
// VHDX copy of the disk, which replaces it in the end.
func (b *Backend) Build(ctx context.Context, v vm.Build) (err error) {
	if v.Platform.OS != api.Linux || templates[v.Platform] == "" {
		return fmt.Errorf("Hyper-V cannot build %s/%s images on this machine", v.Platform.OS, v.Platform.Arch)
	}
	if err := b.connect(ctx); err != nil {
		return err
	}
	r, err := b.create(v.ID, "")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var background sync.WaitGroup
	defer func() {
		cancel()
		background.Wait()
		err = errors.Join(err, b.Destroy(context.WithoutCancel(ctx), v.ID))
	}()
	vhdx := b.path("vms", v.ID, "disk.vhdx")
	if err := disk.Convert(ctx, vhdx, disk.VHDX, v.Disk); err != nil {
		return err
	}
	if err := b.boot(ctx, &background, v, r); err != nil {
		return err
	}
	if err := b.poweredOff(ctx, v.ID); err != nil {
		return err
	}
	if err := b.remove(ctx, v.ID); err != nil {
		return err
	}
	if err := retry(ctx, func() error { return flush(vhdx) }); err != nil {
		return err
	}
	part := v.Disk + ".part"
	if err := os.Remove(part); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	defer os.Remove(part)
	if err := disk.Convert(ctx, part, disk.QCOW2, vhdx); err != nil {
		return err
	}
	return retry(ctx, func() error { return os.Rename(part, v.Disk) })
}

// boot starts the VM of a build and what serves it until ctx ends.
func (b *Backend) boot(ctx context.Context, background *sync.WaitGroup, v vm.Build, r record) error {
	b.starting.RLock()
	defer b.starting.RUnlock()
	m, p, mtu, err := b.describe(v.ID, r, v.Platform, v.Resources)
	if err != nil {
		return err
	}
	m.Console = `\\.\pipe\` + m.Name
	if err := copyFile(ctx, m.Medium, v.Seed); err != nil {
		return err
	}
	conn, err := (&net.ListenConfig{}).ListenPacket(ctx, "udp4", netip.AddrPortFrom(b.host, 67).String())
	if err != nil {
		return fmt.Errorf("cannot answer DHCP requests: %w", err)
	}
	background.Go(func() {
		serveDHCP(ctx, conn, lease{hardware(r.Address), netip.PrefixFrom(r.Address, b.subnet.Bits()), b.host, p.dns, mtu})
	})
	console, err := os.Create(v.Console)
	if err != nil {
		return err
	}
	background.Go(func() { b.follow(ctx, m.Console, console) })
	return b.launch(ctx, v.ID, m)
}

// follow writes what a VM prints on its serial console to out. The pipe exists as
// long as the VM runs. Once out reaches maxConsole, the head and the last
// vm.DefaultConsoleTail bytes are kept and the rest is still read, because the
// guest would wait for that.
func (b *Backend) follow(ctx context.Context, pipe string, out *os.File) {
	log := vm.NewConsoleLog(out, maxConsole, vm.DefaultConsoleTail)
	defer func() {
		_ = log.Flush()
		_ = out.Close()
	}()
	for ctx.Err() == nil {
		in, err := b.sys.pipe(pipe)
		if err == nil {
			if ctx.Err() != nil {
				_ = in.Close()
				return
			}
			stop := context.AfterFunc(ctx, func() { in.Close() })
			if _, err := io.Copy(log, in); err != nil && ctx.Err() == nil {
				_, _ = io.Copy(io.Discard, in)
			}
			stop()
			in.Close()
		}
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// poweredOff waits until a VM powers off. A saved VM is treated as an error so
// build does not convert a hibernated disk image as if shutdown succeeded.
func (b *Backend) poweredOff(ctx context.Context, id string) error {
	for failures := 0; ; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
		states, err := b.vmPowerStates(ctx)
		if err != nil {
			if failures++; failures > 10 {
				return err
			}
			continue
		}
		failures = 0
		state, ok := states[id]
		if !ok {
			return fmt.Errorf("the VM %s was removed while it ran", id)
		}
		switch state {
		case powerOff:
			return nil
		case powerSaved:
			return fmt.Errorf("the VM %s was saved instead of powering off", id)
		}
	}
}
