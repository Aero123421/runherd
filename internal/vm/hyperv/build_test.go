package hyperv

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/vm"
)

func testBuild(t *testing.T) vm.Build {
	t.Helper()
	dir := t.TempDir()
	v := vm.Build{
		ID: "build-1", Platform: linux, Resources: api.Resources{CPU: 2, MemoryMiB: 2048},
		Disk: filepath.Join(dir, "disk"), Seed: filepath.Join(dir, "seed"), Console: filepath.Join(dir, "console"),
	}
	blank(t, v.Disk, disk.QCOW2, 1<<20)
	if err := os.WriteFile(v.Seed, []byte("the seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	return v
}

// skipWithoutPort leaves a test out where the port for DHCP is not to be had. It
// takes a privileged user, Windows may use it itself, and Macs only have 127.0.0.1.
func skipWithoutPort(t *testing.T, err error) {
	t.Helper()
	if _, ok := errors.AsType[*net.OpError](err); ok && (runtime.GOOS != "linux" || errors.Is(err, os.ErrPermission)) {
		t.Skip(err)
	}
}

func TestBuild(t *testing.T) {
	b, m := testBackend(t)
	m.console = "login: "
	v := testBuild(t)
	done := make(chan error, 1)
	go func() { done <- b.Build(t.Context(), v) }()
	waitFor(t, "the VM starts", func() bool {
		select {
		case err := <-done:
			skipWithoutPort(t, err)
			t.Fatalf("build returned before the VM started: %v", err)
		default:
		}
		return len(m.requests(t, "start")) == 1
	})
	var got machine
	if err := json.Unmarshal(m.requests(t, "start")[0], &got); err != nil {
		t.Fatal(err)
	}
	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{{
			ID: testGUID1, Name: "runherd-build-1", State: 2,
			Path: filepath.Join(got.Directory, got.Name), Notes: got.Notes, Disks: []string{got.Disk},
		}},
	}))
	if got.Console != `\\.\pipe\runherd-build-1` || got.Parent != "" || got.Unprotected || got.Template != "MicrosoftUEFICertificateAuthority" || got.Notes == "" {
		t.Errorf("%+v", got)
	}
	if text, err := os.ReadFile(got.Medium); err != nil || string(text) != "the seed" {
		t.Errorf("the seed is %q, %v", text, err)
	}

	// The guest asks for its address.
	guest := netip.MustParseAddr(got.Address)
	c, err := net.DialUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(guest, 68)), net.UDPAddrFromAddrPort(netip.AddrPortFrom(b.host, 67)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	answer := make([]byte, 1500)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write(question(hardware(guest), dhcpDiscover)); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Read(answer); err != nil || optionsOf(t, answer[:n])[optionType][0] != dhcpOffer {
		t.Errorf("no offer: %v", err)
	}

	// It works on its disk and powers off.
	if err := os.Remove(got.Disk); err != nil {
		t.Fatal(err)
	}
	blank(t, got.Disk, disk.VHDX, 3<<20)
	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{{
			ID: testGUID1, Name: "runherd-build-1", State: 3,
			Path: filepath.Join(got.Directory, got.Name), Notes: got.Notes, Disks: []string{got.Disk},
		}},
	}))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if i, err := disk.Stat(v.Disk); err != nil || i.Format != disk.QCOW2 || i.Size != 3<<20 {
		t.Errorf("%+v, %v", i, err)
	}
	if text, err := os.ReadFile(v.Console); err != nil || string(text) != "login: " {
		t.Errorf("the console printed %q, %v", text, err)
	}
	if left, _ := os.ReadDir(b.path("vms")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestBuildIsCancelled(t *testing.T) {
	b, m := testBackend(t)
	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{{
			ID: testGUID1, Name: "runherd-build-1", State: 2,
			Path:  filepath.Join(b.path("vms", "build-1"), "runherd-build-1"),
			Disks: []string{b.path("vms", "build-1", "disk.vhdx")},
		}},
	}))
	v := testBuild(t)
	before, err := os.ReadFile(v.Disk)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	err = b.Build(ctx, v)
	skipWithoutPort(t, err)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error is %v", err)
	}
	if len(m.requests(t, "destroy")) == 0 {
		t.Error("the VM is still there")
	}
	if left, _ := os.ReadDir(b.path("vms")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if after, err := os.ReadFile(v.Disk); err != nil || string(after) != string(before) {
		t.Errorf("the disk changed: %v", err)
	}
	v.Platform = api.Platform{OS: api.Windows, Arch: api.X64}
	if err := b.Build(t.Context(), v); err == nil {
		t.Error("builds Windows images")
	}
}
