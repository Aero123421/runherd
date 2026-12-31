package guest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
)

// These tests need root. They leave the machine as it is: what they configure and
// mount only exists in namespaces of their own.

func needRoot(t *testing.T) {
	t.Helper()
	if os.Getenv("RUNHERD_TEST_ROOT") == "" {
		t.Skip("set RUNHERD_TEST_ROOT=1 to run this as root")
	}
}

// isolated runs the calling test once more in new namespaces, given as options of
// unshare, and reports whether this is that run.
func isolated(t *testing.T, namespaces ...string) bool {
	t.Helper()
	needRoot(t)
	if os.Getenv("RUNHERD_TEST_ISOLATED") != "" {
		return true
	}
	cmd := exec.Command("unshare", append(namespaces, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout=5m")...)
	cmd.Env = append(os.Environ(), "RUNHERD_TEST_ISOLATED=1")
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
	return false
}

func TestNetwork(t *testing.T) {
	if !isolated(t, "--net") {
		return
	}
	if _, err := defaultGateway(); err == nil {
		t.Fatal("this network is not a new one")
	}
	// The card comes late, as one whose driver is still being loaded.
	const mac = "52:54:00:aa:bb:cc"
	time.AfterFunc(100*time.Millisecond, func() {
		_ = exec.Command("ip", "link", "add", "card0", "address", mac, "type", "veth", "peer", "name", "host0").Run()
	})
	n := api.GuestNetwork{MAC: strings.ToUpper(mac), Address: "10.213.7.9/32", Gateway: "10.213.0.1", MTU: 1400}
	for range 2 { // the helper may be started again
		if err := setAddress(t.Context(), n); err != nil {
			t.Fatal(err)
		}
		// Something else has given the card an address too. It must not be used.
		run(t, exec.Command("ip", "address", "replace", "10.213.0.99/16", "dev", "card0"))
	}
	if got, err := defaultGateway(); got != n.Gateway || err != nil {
		t.Errorf("the default gateway is %q, %v", got, err)
	}
	for to, want := range map[string]string{
		"192.0.2.1":  "192.0.2.1 via 10.213.0.1 dev card0 src 10.213.7.9 ",
		"10.213.0.1": "10.213.0.1 dev card0 src 10.213.7.9 ",
	} {
		if got := run(t, exec.Command("ip", "route", "get", to)); !strings.HasPrefix(got, want) {
			t.Errorf("the way to %s is %s", to, got)
		}
	}
	if got := run(t, exec.Command("ip", "link", "show", "card0")); !strings.Contains(got, " mtu 1400 ") {
		t.Errorf("the MTU is wrong: %s", got)
	}
}

// TestJobUser runs a job with the real program, which starts as root and has the
// job run as somebody else.
func TestJobUser(t *testing.T) {
	if !isolated(t, "--mount") {
		return
	}
	// This machine's own settings have to stay as they are.
	environment := filepath.Join(t.TempDir(), "environment")
	if err := os.WriteFile(environment, []byte("FROM_THE_IMAGE=yes"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, exec.Command("mount", "--bind", environment, "/etc/environment"))
	run(t, exec.Command("mount", "-t", "tmpfs", "tmpfs", "/run"))
	const user = "nobody" // every system has it
	dir, err := os.MkdirTemp("", "runherd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil { // the job has to get in
		t.Fatal(err)
	}
	newRunner(t, dir)
	program := filepath.Join(t.TempDir(), "runherd-guest") // where only root can read it
	build := exec.Command("go", "build", "-o", program, "github.com/Aero123421/runherd/cmd/runherd-guest")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	run(t, build)

	agent := newFakeAgent(t)
	reports := map[string][]byte{}
	for route, answer := range map[string]any{
		"POST /guest/v1/hello":     nil,
		"POST /guest/v1/listening": nil,
		"GET /guest/v1/assignment": api.GuestAssignment{
			Assignment: api.Assignment{GitHub: &api.GitHubAssignment{JITConfig: "the-jit-config", ServerURL: testServerURL}},
			Proxy:      &api.Proxy{URL: "http://proxy.lan:3128"},
		},
		"POST /guest/v1/job-started":   api.JobStartedResponse{Allow: true, Lines: []string{"Welcome."}},
		"POST /guest/v1/job-completed": api.JobCompletedResponse{Lines: []string{"Goodbye."}},
		"POST /guest/v1/exited":        nil,
	} {
		agent.mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			reports[filepath.Base(r.URL.Path)], _ = io.ReadAll(r.Body)
			if answer == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_ = json.NewEncoder(w).Encode(answer)
		})
	}
	bootstrap := filepath.Join(t.TempDir(), "bootstrap.json")
	b, _ := json.Marshal(api.Bootstrap{Version: 1, Instance: "i", AgentURL: agent.URL, Token: vmToken})
	// This is what GitHub's runner does with hooks and actions.
	script := `#!/bin/bash
echo "2026-12-30 14:00:00Z: Listening for Jobs"
"$ACTIONS_RUNNER_HOOK_JOB_STARTED" || exit 1
echo "I am $(id -un) of $(id -Gn) in $PWD"
env
ACTIONS_RESULTS_URL=` + testResultsURL + ` externals/node24/bin/node -p '"The action sees " + process.env.RUNHERD_URL'
sleep 1.2 # so that there is time to look at the memory
"$ACTIONS_RUNNER_HOOK_JOB_COMPLETED"
exit 7
`
	if err := errors.Join(os.WriteFile(bootstrap, b, 0o600), os.WriteFile(filepath.Join(dir, "run.sh"), []byte(script), 0o755)); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), program, "run", "--bootstrap", bootstrap, "--runner", dir, "--state", filepath.Join(dir, "state"), "--user", user)
	cmd.Env = append(os.Environ(), "SECRET_OF_THE_HELPER=x")
	log := run(t, cmd)
	t.Log(log)

	groups := strings.TrimSpace(run(t, exec.Command("id", "-Gn", user)))
	entry := strings.Split(strings.TrimSpace(run(t, exec.Command("getent", "passwd", user))), ":")
	for _, want := range []string{
		"Welcome.\nI am " + user + " of " + groups + " in " + dir + "\n",
		"\nHOME=" + entry[5] + "\n", "\nUSER=" + user + "\n", "\nLOGNAME=" + user + "\n", "\nSHELL=" + entry[6] + "\n",
		"\nFROM_THE_IMAGE=yes\n", "\nhttps_proxy=http://proxy.lan:3128\n",
		"\nThe action sees http://127.0.0.1:", "\nGoodbye.\n",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q", want)
		}
	}
	for _, bad := range []string{"SECRET_OF_THE_HELPER", vmToken, "Runherd could not", "not available"} {
		if strings.Contains(log, bad) {
			t.Errorf("the log has %q", bad)
		}
	}
	var completed api.JobCompletedRequest
	var exited api.RunnerExitedRequest
	if err := errors.Join(json.Unmarshal(reports["job-completed"], &completed), json.Unmarshal(reports["exited"], &exited)); err != nil {
		t.Fatal(err)
	}
	if exited.ExitCode != 7 || completed.PeakMemoryMiB < 10 || exited.PeakMemoryMiB < completed.PeakMemoryMiB {
		t.Errorf("reported %+v and %+v", completed, exited)
	}
	if _, ok := reports["listening"]; !ok {
		t.Error("nobody heard that the runner waited for its job")
	}
}

// tree describes everything about a directory that programs can see.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	first := map[uint64]string{} // names of files that have several
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		name, _ := filepath.Rel(dir, path)
		fmt.Fprintf(&b, "%s %v %d:%d %s", name, info.Mode(), st.Uid, st.Gid, info.ModTime().UTC().Format(time.RFC3339Nano))
		switch {
		case d.Type() == fs.ModeSymlink:
			target, _ := os.Readlink(path)
			fmt.Fprintf(&b, " -> %s", target)
		case d.Type().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, " %d bytes, sum %x", len(data), crc32.ChecksumIEEE(data))
			if st.Nlink > 1 {
				if first[st.Ino] == "" {
					first[st.Ino] = name
				}
				fmt.Fprintf(&b, ", one of %d names, first %s", st.Nlink, first[st.Ino])
			}
		}
		b.WriteByte('\n')
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func shell(t *testing.T, dir, script string) {
	t.Helper()
	cmd := exec.Command("bash", "-euc", script)
	cmd.Dir = dir
	run(t, cmd)
}

// newVMWithVolumes returns a VM whose disks are plain files, which the kernel
// mounts as well. The test must run in mount and process namespaces of its own.
func newVMWithVolumes(t *testing.T) *vm {
	var u unix.Utsname
	var major, minor int
	_ = unix.Uname(&u)
	if _, err := fmt.Sscanf(unix.ByteSliceToString(u.Release[:]), "%d.%d", &major, &minor); err != nil || major < 6 || major == 6 && minor < 12 {
		t.Skip("only Linux 6.12 and newer mount plain files")
	}
	if others, err := otherNamespaces(); err != nil || len(others) > 0 {
		t.Fatalf("this test can see the mounts of %d other namespaces: %v", len(others), err)
	}
	v := newVM(t)
	vols := newVolumes(v.agent.URL, vmToken, v.Log)
	if vols.unusable != nil {
		t.Fatal(vols.unusable)
	}
	vols.setWorkDir(filepath.Join(v.RunnerDir, "_work"))
	disks := t.TempDir()
	vols.dir, vols.sysBlock, vols.dev = filepath.Join(disks, "written"), filepath.Join(disks, "sys"), filepath.Join(disks, "dev")
	v.forwarder.volumes = vols
	var last int
	v.agent.attach = func(image []byte) string {
		last++
		disk := "disk" + strconv.Itoa(last)
		if err := errors.Join(os.MkdirAll(vols.dev, 0o755), os.WriteFile(filepath.Join(vols.dev, disk), image, 0o600)); err != nil {
			t.Error(err)
		}
		time.AfterFunc(20*time.Millisecond, func() { // real disks do not appear at once either
			sys := filepath.Join(vols.sysBlock, disk)
			_ = errors.Join(os.MkdirAll(sys, 0o755), os.WriteFile(filepath.Join(sys, "serial"), []byte("rh-"+disk+"\n"), 0o644))
		})
		return "rh-" + disk
	}
	t.Cleanup(func() { v.unmount("") })
	return v
}

// unmount ends the volume at a path of the workspace, or all of them, as the end
// of a VM does.
func (v *vm) unmount(path string) {
	dir := v.RunnerDir
	if path != "" {
		dir = filepath.Join(v.workspace(), path)
	}
	ms, _ := readMounts("self")
	for _, m := range ms {
		if _, inside := below(dir, m.dir); inside || path == "" && m.kind == "erofs" {
			_ = unix.Unmount(m.dir, unix.MNT_DETACH)
		}
	}
	if path != "" {
		if err := os.RemoveAll(dir); err != nil {
			v.t.Fatal(err)
		}
	}
}

// fill makes a directory with everything that is easy to lose.
const fill = `
	umask 022
	mkdir -p "$DIR"/{pkg/lib,.bin,empty,private}
	cd "$DIR"
	head -c 3000000 /dev/urandom > pkg/random
	yes 'the same line' | head -c 5000000 > pkg/lib/lines
	echo '#!/bin/sh' > pkg/cli.js
	: > 'pkg/an empty file with ünusual name'
	truncate -s 1000000 pkg/hole
	ln pkg/cli.js pkg/lib/second-name
	ln -s ../pkg/cli.js .bin/cli
	ln -s nowhere .bin/dangling
	chmod 755 pkg/cli.js
	chmod 600 pkg/random
	chmod 2770 private
	chown -R 1000:1001 pkg .bin
	chown 1000:1000 .
	chmod 750 .
	find . -exec touch -h -d '2001-02-03 04:05:06.123456789' {} +
`

// change does what package managers and builds do to such a directory.
const change = `
	cd "$DIR"
	mv pkg renamed
	rm -r empty private
	mkdir pkg private
	echo more >> renamed/lib/lines
	mv renamed/random pkg/moved
	chmod 700 renamed/lib
	chown 1000 renamed/hole
	ln pkg/moved private/again
	rm .bin/dangling
	ln -s other .bin/dangling
	find . -exec touch -h -d '2002-02-03 04:05:06.123456789' {} +
`

// TestVolumes takes a directory through several jobs with our action.
func TestVolumes(t *testing.T) {
	if !isolated(t, "--mount", "--pid", "--fork", "--kill-child", "--mount-proc") {
		return
	}
	v := newVMWithVolumes(t)
	shell(t, v.workspace(), `echo '{}' > package.json; DIR=plain/copy; mkdir plain; `+fill)
	modules, plain := filepath.Join(v.workspace(), "node_modules"), filepath.Join(v.workspace(), "plain", "copy")
	in := map[string]string{"path": "node_modules", "key": "k-1", "restore-keys": "k-"}
	expect := func(log string, wanted ...string) {
		t.Helper()
		for _, w := range wanted {
			if !strings.Contains(log, w) {
				t.Errorf("the log lacks %q", w)
			}
		}
	}
	hit := func(want string) {
		t.Helper()
		if got := v.written("output")["cache-hit"]; got != want {
			t.Errorf("cache-hit is %q, want %q", got, want)
		}
	}

	// The first job finds nothing and saves.
	expect(v.cacheAction("restore", in), "Cache not found for input keys: k-1, k-")
	hit("")
	if _, err := os.Lstat(modules); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a miss left something behind: %v", err)
	}
	shell(t, v.workspace(), `DIR=node_modules; `+fill+`cd ..; rm -r node_modules; cp -a plain/copy node_modules`)
	expect(v.cacheAction("save", in), "node_modules: saved ", " with key: k-1")
	expect(v.cacheAction("save", in), "node_modules was not saved: the entry exists")
	v.unmount("node_modules")

	// The second one gets it and has nothing to save, whatever it changes.
	expect(v.cacheAction("restore", in), "node_modules: mounted ", "Cache restored from key: k-1")
	hit("true")
	if got, want := tree(t, modules), tree(t, plain); got != want {
		t.Errorf("the directory is not the one that was saved:\n%s\nwant\n%s", got, want)
	}
	shell(t, v.workspace(), `DIR=node_modules; `+change)
	shell(t, v.workspace(), `DIR=plain/copy; `+change)
	if got, want := tree(t, modules), tree(t, plain); got != want {
		t.Errorf("changes have other effects than in a plain directory:\n%s\nwant\n%s", got, want)
	}
	calls := len(v.agent.calls)
	expect(v.cacheAction("save", in), "Cache hit occurred on the primary key k-1, not saving cache.")
	if len(v.agent.calls) != calls {
		t.Errorf("there was nothing to save, but %v", v.agent.calls[calls:])
	}
	v.unmount("node_modules")

	// The third one has another key, starts from the old directory and saves its own.
	in["key"] = "k-2"
	expect(v.cacheAction("restore", in), "Cache restored from key: k-1")
	hit("false")
	shell(t, v.workspace(), `DIR=node_modules; `+change)
	expect(v.cacheAction("save", in), " with key: k-2")
	v.unmount("node_modules")
	v.cacheAction("restore", in)
	hit("true")
	if got, want := tree(t, modules), tree(t, plain); got != want {
		t.Errorf("the changed directory was not saved as it was:\n%s\nwant\n%s", got, want)
	}
	v.unmount("node_modules")

	expect(v.cacheAction("restore", map[string]string{"path": "node_modules", "key": "k-3", "restore-keys": "k-2", "lookup-only": "true"}),
		"Cache found and can be restored from key: k-2")
	hit("false")
	if _, err := os.Lstat(modules); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("only looking left something behind: %v", err)
	}

	// Several directories are volumes of their own. Whatever is no directory goes to
	// the normal cache, which also knows afterwards what did not exist.
	in = map[string]string{"path": "node_modules\na/b/c\npackage.json\nmissing", "key": "m-1", "fail-on-cache-miss": "true"}
	for _, files := range []string{"package.json", ""} {
		in["key"] += "0"
		in["fail-on-cache-miss"] = "false"
		expect(v.cacheAction("restore", in), "Cache not found")
		shell(t, v.workspace(), `rm -f package.json; for f in `+files+`; do echo 3 > $f; done
			mkdir -p node_modules a/b/c; echo 1 > node_modules/1; echo 2 > a/b/c/2`)
		expect(v.cacheAction("save", in), "node_modules: saved ", "a/b/c: saved ", "Cache saved with key: m-1")
		v.unmount("node_modules")
		v.unmount("a")
		shell(t, v.workspace(), `rm -f package.json`)
		in["fail-on-cache-miss"] = "true"
		expect(v.cacheAction("restore", in), "node_modules: mounted ", "a/b/c: mounted ", "Cache restored from key: m-1")
		hit("true")
		shell(t, v.workspace(), `[ "$(cat node_modules/1 a/b/c/2 `+files+` | wc -l)" = `+strconv.Itoa(2+len(strings.Fields(files)))+` ] && [ ! -e missing ]`)
		expect(v.cacheAction("save", in), "Cache hit occurred on the primary key m-1")
		v.unmount("node_modules")
		v.unmount("a")
	}

	// If something is there already, the normal cache adds to it, as everywhere else.
	in = map[string]string{"path": "a", "key": "o-1"}
	for _, found := range []string{"", "true"} {
		shell(t, v.workspace(), `mkdir a; echo 1 > a/before`)
		expect(v.cacheAction("restore", in), "a: using the normal cache, because ", " exists and is not empty")
		hit(found)
		if _, err := os.Stat(filepath.Join(v.workspace(), "a", "after")); (err == nil) != (found != "") {
			t.Errorf("cache-hit is %q, and yet: %v", found, err)
		}
		shell(t, v.workspace(), `echo 2 > a/after`)
		v.cacheAction("save", in)
		v.unmount("a")
	}

	// A volume that cannot be mounted is a miss, and leaves nothing behind.
	v.agent.attach = func(attach func([]byte) string) func([]byte) string {
		return func([]byte) string { return attach(make([]byte, 1<<20)) }
	}(v.agent.attach)
	in = map[string]string{"path": "a/b/c", "key": "m-10"}
	expect(v.cacheAction("restore", in), "::warning::a/b/c was not restored: mount the volume: ", "Cache not found")
	if _, err := os.Lstat(filepath.Join(v.workspace(), "a")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a broken volume left something behind: %v", err)
	}
}

// TestVolumesInContainer uses volumes from a job container, which was there before
// the volume, as with GitHub's runner. To the kernel, a container is a process with
// a root directory of its own.
func TestVolumesInContainer(t *testing.T) {
	if !isolated(t, "--mount", "--pid", "--fork", "--kill-child", "--mount-proc") {
		return
	}
	v := newVMWithVolumes(t)
	root := t.TempDir()
	start := exec.Command("unshare", "--mount", "sh", "-euc", `
		mount -t tmpfs tmpfs "$1"
		mkdir "$1/upper" "$1/work" "$1/root"
		mount -t overlay -o "lowerdir=/,upperdir=$1/upper,workdir=$1/work" overlay "$1/root"
		cd "$1/root"
		mkdir __w __e outside
		mount --bind "$2/_work" __w
		mount --bind "$2/externals" __e
		mount -t proc proc proc
		pivot_root . outside
		umount -l /outside
		echo ready
		exec sleep 60`, "sh", root, v.RunnerDir)
	out, err := start.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var problems bytes.Buffer
	start.Stderr = &problems
	if err := start.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = start.Process.Kill(); _ = start.Wait() })
	if ready, _ := io.ReadAll(io.LimitReader(out, 6)); string(ready) != "ready\n" {
		t.Fatalf("the container did not start: %s", &problems)
	}
	v.container = start.Process.Pid

	in := map[string]string{"path": "node_modules", "key": "c-1"}
	v.cacheAction("restore", in)
	shell(t, v.workspace(), `DIR=node_modules; `+fill)
	saved := tree(t, filepath.Join(v.workspace(), "node_modules"))
	if log := v.cacheAction("save", in); !strings.Contains(log, "node_modules: saved ") {
		t.Error("a job container cannot save a volume")
	}
	v.unmount("node_modules")
	if log := v.cacheAction("restore", in); !strings.Contains(log, "node_modules: mounted ") {
		t.Fatal("a job container cannot restore a volume")
	}
	inside := fmt.Sprintf("/proc/%d/root/__w/repo/repo/node_modules", v.container)
	if got := tree(t, inside); got != saved {
		t.Errorf("the container sees\n%s\nwant\n%s", got, saved)
	}
	// Both sides work in the same directory.
	if err := os.WriteFile(filepath.Join(inside, "from-inside"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(v.workspace(), "node_modules", "from-inside")); err != nil {
		t.Error(err)
	}

	// Directories that only the container has cannot be volumes, but still be cached.
	in = map[string]string{"path": "/only-inside", "key": "c-2"}
	if log := v.cacheAction("restore", in); !strings.Contains(log, "using the normal cache, because /only-inside only exists inside the job container") {
		t.Error("no word about the container's own directory")
	}
	if err := os.Mkdir(fmt.Sprintf("/proc/%d/root/only-inside", v.container), 0o755); err != nil {
		t.Fatal(err)
	}
	if log := v.cacheAction("save", in); !strings.Contains(log, "Cache saved with key: c-2") {
		t.Error("the container's own directory was not saved")
	}
}
