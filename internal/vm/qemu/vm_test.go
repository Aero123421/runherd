//go:build linux

package qemu

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/iso"
	"github.com/Aero123421/runherd/internal/vm"
)

// userData prepares the image as a real provisioning script does: afterwards it
// runs what is on the medium at every start. To get here, the VM needed DHCP.
const userData = `#cloud-config
bootcmd:
  - |
    set -e
    cat > /etc/systemd/system/runherd.service <<EOF
    [Unit]
    DefaultDependencies=no
    After=local-fs.target systemd-udevd.service
    [Service]
    ExecStartPre=/bin/sh -c 'until mount -o ro LABEL=RUNHERD /mnt; do sleep 1; done'
    ExecStart=/mnt/runherd-guest
    StandardOutput=journal+console
    [Install]
    WantedBy=sysinit.target
    EOF
    systemctl enable runherd.service
    touch /etc/cloud/cloud-init.disabled
    python3 -c "import urllib.request; urllib.request.urlopen('http://10.213.0.1:7470/built')"
    echo THE IMAGE IS READY > /dev/console
    sync
    poweroff -f
`

// helper is the guest helper of this test. It sets up the network from
// bootstrap.json and tells everybody who connects what it sees.
const helper = `#!/usr/bin/python3
import glob, json, os, socket, subprocess, urllib.request
n = json.load(open('/mnt/bootstrap.json'))['network']
dev = next(d for d in os.listdir('/sys/class/net') if open(f'/sys/class/net/{d}/address').read().strip() == n['mac'])
for args in (['link', 'set', dev, 'mtu', str(n['mtu']), 'up'], ['addr', 'add', n['address'], 'dev', dev],
             ['route', 'add', n['gateway'], 'dev', dev], ['route', 'add', 'default', 'via', n['gateway'], 'dev', dev]):
    subprocess.run(['ip', *args], check=True)
listener = socket.create_server(('', 8080))
urllib.request.urlopen('http://%s:7470/started' % n['gateway'])
while True:
    c, _ = listener.accept()
    disks = {}
    for path in glob.glob('/sys/block/vd*/serial'):
        serial = open(path).read()
        if serial:
            disks[serial] = open('/dev/' + path.split('/')[3], 'rb').read(5).decode()
    size = int(open('/sys/block/vda/size').read()) * 512
    c.sendall(json.dumps({'files': sorted(os.listdir('/mnt')), 'disks': disks, 'size': size, 'nic': os.path.basename(os.readlink(f'/sys/class/net/{dev}/device/driver'))}).encode() + b'\n')
    c.close()
`

// TestVM takes a cloud image from Build to a VM that does what jobs need.
func TestVM(t *testing.T) {
	if os.Getenv("RUNHERD_TEST_VM") == "" {
		t.Skip("set RUNHERD_TEST_VM=1 to boot a real system")
	}
	source := os.Getenv("RUNHERD_TEST_IMAGE")
	if source == "" {
		t.Fatal("set RUNHERD_TEST_IMAGE to the path of a cloud image, such as ubuntu-24.04-minimal-cloudimg-amd64.img from https://cloud-images.ubuntu.com")
	}
	l := newLab(t)
	l.useKVM()
	l.images.path = filepath.Join(t.TempDir(), "linux.qcow2")
	must(t, disk.Convert(t.Context(), l.images.path, disk.QCOW2, source))
	ctx := t.Context()
	listener, _, err := l.Listen(ctx, 7470)
	must(t, err)
	defer listener.Close()
	calls := make(chan string, 10)
	go func() {
		_ = http.Serve(listener, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			from, _, _ := strings.Cut(r.RemoteAddr, ":")
			calls <- r.URL.Path + " from " + from
		}))
	}()
	call := func(want string, number int) {
		t.Helper()
		select {
		case got := <-calls:
			if want += " from " + l.net.Guest(number).Address; got+"/32" != want {
				t.Errorf("got %s, want %s", got, want)
			}
		case <-time.After(10 * time.Minute):
			t.Fatal("no call from the guest: ", want)
		}
	}

	seed, console := filepath.Join(t.TempDir(), "seed.iso"), filepath.Join(t.TempDir(), "console.log")
	must(t, iso.Write(seed, "cidata", iso.Bytes("user-data", []byte(userData)), iso.Bytes("meta-data", []byte("instance-id: build\n"))))
	start := time.Now()
	err = l.Build(ctx, vm.Build{ID: "build", Resources: api.Resources{CPU: 4, MemoryMiB: 1024}, Disk: l.images.path, Seed: seed, Console: console})
	if err != nil || !contains(console, "THE IMAGE IS READY")() {
		t.Fatalf("the image could not be built: %v\n%s", err, tail(console))
	}
	t.Logf("the image was built in %s", time.Since(start).Round(time.Second))
	call("/built", l.last)

	s := l.spec("a")
	s.Resources = api.Resources{CPU: 4, MemoryMiB: 1024, DiskGiB: 20}
	s.GuestBinary = filepath.Join(t.TempDir(), "helper")
	must(t, os.WriteFile(s.GuestBinary, []byte(helper), 0o755))
	start = time.Now()
	must(t, l.Start(ctx, s))
	t.Logf("QEMU was started in %s", time.Since(start).Round(time.Millisecond))
	defer func() {
		if t.Failed() {
			t.Log(tail(l.guest("a").console))
		}
	}()
	call("/started", l.last)
	t.Logf("the helper was started after %s", time.Since(start).Round(time.Second))

	type report struct {
		Files []string
		Disks map[string]string
		Size  int64
		NIC   string
	}
	look := func() (r report) {
		t.Helper()
		c, err := l.Dial(ctx, "a", 8080)
		must(t, err)
		defer c.Close()
		line, err := bufio.NewReader(c).ReadBytes('\n')
		must(t, err)
		must(t, json.Unmarshal(line, &r))
		return r
	}
	if r := look(); strings.Join(r.Files, " ") != "bootstrap.json runherd-guest" || r.Size != 20<<30 || r.NIC != "virtio_net" || len(r.Disks) != 0 {
		t.Errorf("the guest sees %+v", r)
	}

	attach := func(serial string) {
		t.Helper()
		file := filepath.Join(t.TempDir(), serial)
		f, err := os.Create(file)
		must(t, err)
		defer f.Close()
		_, err = io.WriteString(f, "from "+serial)
		must(t, err)
		must(t, f.Truncate(1<<20))
		must(t, l.Attach(ctx, "a", vm.Disk{Serial: serial, Path: file}))
		start := time.Now()
		waitFor(t, "the disk "+serial, time.Minute, func() bool { return look().Disks[serial] == "from " })
		t.Logf("the guest sees the disk %s after %s", serial, time.Since(start).Round(10*time.Millisecond))
	}
	attach("abcdefghij0123456789")

	number := l.guests["a"].number
	listener.Close()
	l.restart()
	l.useKVM()
	if got := l.states(); got != "a:true" {
		t.Fatalf("after a restart of the agent: %s", got)
	}
	attach("second")
	must(t, l.Destroy(ctx, "a"))
	l.nothingLeft("a", number)
}
