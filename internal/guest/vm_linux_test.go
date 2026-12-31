package guest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

// What the VM does by itself: it takes the place of an image, and serves two
// assignments. Ubuntu has got another address by DHCP before. The bus of the system
// is late, as it can be when the helper starts early in the boot.
const vmScript = `#!/bin/bash
set -euo pipefail
cd /mnt
useradd --create-home --shell /bin/bash --groups adm runner
mkdir -p /opt/runherd
cp -r runner /opt/runherd/runner
chown -R runner: /opt/runherd/runner
cp --update=none lib/* /usr/lib/x86_64-linux-gnu/ # others are in use
cp mkfs.erofs /usr/bin/
systemctl stop ssh.socket ssh.service
rm -f /etc/ssh/ssh_host_*
echo "before: $(lsblk --bytes --nodeps --noheadings --output SIZE /dev/vda) $(df --block-size=1 --output=size / | tail -1)"
mv /run/dbus/system_bus_socket /run/dbus/late
(sleep 3; mv /run/dbus/late /run/dbus/system_bus_socket) &
./runherd-guest run --bootstrap bootstrap.json --user runner
exec ./runherd-guest run --bootstrap bootstrap.json --user runner
`

// The job, which GitHub's runner would run.
const vmJob = `#!/bin/bash
set -euo pipefail
"$ACTIONS_RUNNER_HOOK_JOB_STARTED"
echo "user: $(id -un) of $(id -Gn), home $HOME"
echo "after: $(df --block-size=1 --output=size / | tail -1)"
echo "addresses: $(ip -4 -brief address show scope global | xargs)"
echo "agent: $(getent hosts cache.runherd.internal)"
echo "resolved: $(resolvectl dns | tr '\n' ' ')"
echo "containers: $(grep nameserver /run/systemd/resolve/resolv.conf)"
export GITHUB_WORKSPACE=$PWD/_work/repo/repo RUNNER_TEMP=$PWD/_work/_temp GITHUB_REF=refs/heads/main
export GITHUB_SERVER_URL=https://github.com ACTIONS_CACHE_SERVICE_V2=True ACTIONS_RUNTIME_TOKEN=` + jobToken + `
export ACTIONS_RESULTS_URL=` + testResultsURL + ` GITHUB_STATE=$RUNNER_TEMP/state INPUT_PATH=node_modules INPUT_KEY=k
mkdir -p "$GITHUB_WORKSPACE" "$RUNNER_TEMP"
node=$PWD/externals/node24/bin/node action=$PWD/_work/_actions/cache/dist
cd "$GITHUB_WORKSPACE"
: > "$GITHUB_STATE"
$node $action/restore.js
export STATE_found=$(sed -n 2p "$GITHUB_STATE")
mkdir node_modules
echo hello > node_modules/file
$node $action/save.js
rm -r node_modules
$node $action/restore.js
echo "volume: $(cat node_modules/file) $(findmnt --noheadings --output FSTYPE node_modules) $(stat --format=%U node_modules)"
echo more >> node_modules/file
"$ACTIONS_RUNNER_HOOK_JOB_COMPLETED"
`

// TestInVM boots Ubuntu and lets the helper do what needs a real system: networks
// with systemd-resolved, disks that grow or are plugged in, and the SSH server.
func TestInVM(t *testing.T) {
	image := os.Getenv("RUNHERD_TEST_IMAGE")
	if os.Getenv("RUNHERD_TEST_VM") == "" || image == "" {
		t.Skip("set RUNHERD_TEST_VM=1, and RUNHERD_TEST_IMAGE to the path of an Ubuntu cloud image for x64")
	}
	dir := t.TempDir()
	disk, console, qmp := filepath.Join(dir, "disk.qcow2"), filepath.Join(dir, "console"), filepath.Join(dir, "qmp")

	agent := newFakeAgent(t)
	monitor := make(chan *json.Encoder, 1)
	volumes := 0
	agent.attach = func(volume []byte) string {
		volumes++
		id, serial := fmt.Sprintf("volume%d", volumes), fmt.Sprintf("rh%018d", volumes)
		file := filepath.Join(dir, id)
		if err := os.WriteFile(file, volume, 0o600); err != nil {
			t.Error(err)
		}
		m := <-monitor
		_ = m.Encode(map[string]any{"execute": "blockdev-add", "arguments": map[string]any{
			"driver": "raw", "node-name": id, "read-only": true, "file": map[string]any{"driver": "file", "filename": file}}})
		_ = m.Encode(map[string]any{"execute": "device_add", "arguments": map[string]any{
			"driver": "virtio-blk-pci", "id": id, "drive": id, "serial": serial}})
		monitor <- m
		return serial
	}
	key := filepath.Join(dir, "key")
	run(t, exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key))
	public, _ := os.ReadFile(key + ".pub")
	assignments := make(chan api.Assignment, 2)
	assignments <- api.Assignment{GitHub: &api.GitHubAssignment{JITConfig: "x", ServerURL: testServerURL}}
	assignments <- api.Assignment{GitLab: &api.GitLabAssignment{AuthorizedKey: string(public)}}
	exited, listening := make(chan api.RunnerExitedRequest, 1), make(chan bool, 1)
	for route, answer := range map[string]func(*http.Request) any{
		"POST /guest/v1/hello": func(r *http.Request) any {
			var hello api.HelloRequest
			if json.NewDecoder(r.Body).Decode(&hello); !hello.Volumes {
				t.Error("the helper says that volumes do not work")
			}
			return nil
		},
		"GET /guest/v1/assignment":     func(*http.Request) any { return api.GuestAssignment{Assignment: <-assignments} },
		"POST /guest/v1/job-started":   func(*http.Request) any { return api.JobStartedResponse{Allow: true} },
		"POST /guest/v1/job-completed": func(*http.Request) any { return api.JobCompletedResponse{Lines: []string{"Goodbye."}} },
		"POST /guest/v1/exited": func(r *http.Request) any {
			var e api.RunnerExitedRequest
			_ = json.NewDecoder(r.Body).Decode(&e)
			exited <- e
			return nil
		},
		"POST /guest/v1/listening": func(*http.Request) any { listening <- true; return nil },
	} {
		agent.mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			if a := answer(r); a != nil {
				_ = json.NewEncoder(w).Encode(a)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}

	// A CD with everything the VM needs, and one that makes cloud-init start it.
	// Mask serial-getty@ttyS0 before opening /dev/ttyS0: its Type=idle start runs
	// TTYVHangup=yes and revokes an already-open console mid-run.
	cd, seed := filepath.Join(dir, "cd"), filepath.Join(dir, "seed")
	newRunner(t, filepath.Join(cd, "runner"))
	const mac = "52:54:00:12:34:56"
	port, _ := url.Parse(agent.URL)
	boot, _ := json.Marshal(api.Bootstrap{Version: 1, Instance: "i", AgentURL: "http://10.0.2.2:" + port.Port(), Token: vmToken,
		Network: &api.GuestNetwork{MAC: mac, Address: "10.0.2.77/32", Gateway: "10.0.2.2", DNS: []string{"10.0.2.3"}, MTU: 1400}})
	for file, content := range map[string]string{
		filepath.Join(cd, "test.sh"):          vmScript,
		filepath.Join(cd, "runner", "run.sh"): vmJob,
		filepath.Join(cd, "bootstrap.json"):   string(boot),
		filepath.Join(seed, "meta-data"):      "instance-id: test\n",
		filepath.Join(seed, "user-data"): "#cloud-config\ngrowpart: {mode: 'off'}\nresize_rootfs: false\nruncmd:\n" +
			" - systemctl mask --runtime --now serial-getty@ttyS0.service\n - mount -o ro LABEL=RUNHERD /mnt\n - bash /mnt/test.sh > /dev/ttyS0 2>&1\n",
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	build := exec.Command("go", "build", "-o", filepath.Join(cd, "runherd-guest"), "github.com/Aero123421/runherd/cmd/runherd-guest")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	run(t, build)
	dist, err := filepath.Abs("../../actions/cache/dist")
	if err != nil {
		t.Fatal(err)
	}
	shell(t, cd, `mkdir -p lib runner/_work/_actions/cache
		mkfs=$(command -v mkfs.erofs)
		cp "$mkfs" .
		ldd "$mkfs" | grep -o '/[^ ]*/lib\(lz4\|deflate\)[^ ]*' | xargs -I% cp -L % lib/
		cp -r '`+dist+`' runner/_work/_actions/cache/
		genisoimage -quiet -follow-links -R -V RUNHERD -o ../cd.iso .
		genisoimage -quiet -R -J -V cidata -o ../seed.iso ../seed
		qemu-img create -q -f qcow2 -F qcow2 -b '`+image+`' ../disk.qcow2 20G`)

	ssh, err := net.Listen("tcp", "127.0.0.1:0") // finds a free port
	if err != nil {
		t.Fatal(err)
	}
	sshPort := ssh.Addr().(*net.TCPAddr).Port
	ssh.Close()
	vm := exec.CommandContext(t.Context(), "qemu-system-x86_64", "-machine", "pc,accel=kvm:tcg", "-cpu", "max", "-smp", "2", "-m", "2G",
		"-display", "none", "-serial", "file:"+console, "-qmp", "unix:"+qmp+",server,wait=off",
		"-drive", "if=virtio,file="+disk,
		"-drive", "if=virtio,format=raw,readonly=on,file="+filepath.Join(dir, "cd.iso"),
		"-drive", "if=virtio,format=raw,readonly=on,file="+filepath.Join(dir, "seed.iso"),
		"-nic", fmt.Sprintf("user,model=virtio-net-pci,mac=%s,hostfwd=tcp:127.0.0.1:%d-10.0.2.77:22", mac, sshPort))
	vm.Stderr = t.Output()
	if err := vm.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = vm.Process.Kill()
		_ = vm.Wait()
		log, _ := os.ReadFile(console)
		t.Logf("the VM's console:\n%s", log)
	})
	go func() {
		var c net.Conn
		for err := io.EOF; err != nil && t.Context().Err() == nil; time.Sleep(100 * time.Millisecond) {
			c, err = net.Dial("unix", qmp)
		}
		if c != nil {
			go func() {
				for lines := bufio.NewScanner(c); lines.Scan(); {
					if strings.Contains(lines.Text(), `"error"`) {
						t.Error("QEMU: ", lines.Text())
					}
				}
			}()
			m := json.NewEncoder(c)
			_ = m.Encode(map[string]string{"execute": "qmp_capabilities"})
			monitor <- m
		}
	}()

	timeout := time.After(10 * time.Minute) // without KVM
	select {
	case e := <-exited:
		if e.ExitCode != 0 || e.PeakMemoryMiB < 50 {
			t.Errorf("the job ended with %+v", e)
		}
	case <-timeout:
		t.Fatal("the job did not end")
	}
	select {
	case <-listening:
	case <-timeout:
		t.Fatal("the VM did not accept GitLab's key")
	}
	if got := run(t, exec.Command("ssh", "-i", key, "-p", fmt.Sprint(sshPort), "-o", "BatchMode=yes", "-o", "LogLevel=ERROR",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "runner@127.0.0.1", "id -un")); got != "runner\n" {
		t.Errorf("GitLab's key logs in as %q", got)
	}

	b, _ := os.ReadFile(console)
	log := strings.ReplaceAll(string(b), "\r", "")
	var size, before, after int64
	_, after0, _ := strings.Cut(log, "before: ")
	_, after1, _ := strings.Cut(log, "after: ")
	_, _ = fmt.Sscan(after0, &size, &before)
	_, _ = fmt.Sscan(after1, &after)
	if before == 0 || before > size/2 || after < size*9/10 {
		t.Errorf("the file system had %d and has %d of the disk's %d bytes", before, after, size)
	}
	for _, want := range []string{
		"user: runner of runner adm, home /home/runner\n", " UP 10.0.2.77/32\nagent: 10.0.2.2 ", "containers: nameserver 10.0.2.3\n",
		"node_modules: saved ", "node_modules: mounted ", "volume: hello overlay runner\n", "\nGoodbye.\n",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the console lacks %q", want)
		}
	}
	if strings.Contains(log, "Runherd could not") {
		t.Error("something of the preparations failed")
	}
}
