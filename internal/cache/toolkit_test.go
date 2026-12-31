package cache

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

// job is a directory in which GitHub's own client saves and restores a tree of
// files. The client is @actions/cache 6 from npm, installed into the directory that
// RUNHERD_TEST_TOOLKIT names.
type job struct {
	m       *machine
	toolkit string
	dir     string
	env     []string
}

func newJob(t *testing.T, m *machine, version string) *job {
	t.Helper()
	toolkit := os.Getenv("RUNHERD_TEST_TOOLKIT")
	if toolkit == "" {
		t.Skip("RUNHERD_TEST_TOOLKIT is not set")
	}
	j := &job{m: m, toolkit: toolkit, dir: t.TempDir()}
	j.env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "RUNNER_TEMP=" + t.TempDir(), "GITHUB_WORKSPACE=" + j.dir,
		"ACTIONS_RUNTIME_TOKEN=job-token", "RUNNER_DEBUG=1"}
	if version == "v2" {
		j.env = append(j.env, "GITHUB_SERVER_URL=https://github.com", "ACTIONS_CACHE_SERVICE_V2=true", "ACTIONS_RESULTS_URL="+m.url+"/")
	} else {
		j.env = append(j.env, "GITHUB_SERVER_URL=https://github.example.com", "ACTIONS_CACHE_URL="+m.url+"/")
	}
	return j
}

// run returns what the client returned and what it wrote into the job's log. Trouble
// with the cache must not fail the step.
func (j *job) run(t *testing.T, args ...string) (result, log string) {
	t.Helper()
	script, err := filepath.Abs("testdata/toolkit.mjs")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "node", append([]string{script, j.toolkit}, args...)...)
	cmd.Dir, cmd.Env = j.dir, j.env
	begun := time.Now()
	out, err := cmd.CombinedOutput()
	log = string(out)
	before, result, ok := strings.Cut(log, "RESULT ")
	if err != nil || !ok || strings.Contains(before, "::error::") {
		t.Fatalf("%v: %v\n%s", args, err, log)
	}
	t.Logf("%s %s: %s in %v", args[0], args[2], strings.TrimSpace(result), time.Since(begun).Round(time.Millisecond))
	return strings.TrimSpace(result), log
}

// grow fills the tree with files that do not compress.
func (j *job) grow(t *testing.T, megabytes int) {
	t.Helper()
	random := rand.NewChaCha8([32]byte{byte(megabytes)})
	write := func(name string, size int) {
		b := make([]byte, size)
		_, _ = random.Read(b)
		name = filepath.Join(j.dir, "tree", name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o755), os.WriteFile(name, b, 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	for n := range megabytes / 10 {
		write(fmt.Sprintf("large/%d.bin", n), 10<<20)
	}
	for n := range 500 {
		write(fmt.Sprintf("small/%d/%d.txt", n%20, n), n)
	}
}

func (j *job) hashes(t *testing.T) map[string][32]byte {
	t.Helper()
	sums := map[string][32]byte{}
	err := filepath.WalkDir(filepath.Join(j.dir, "tree"), func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(name)
		sums[name] = sha256.Sum256(b)
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return sums
}

func (j *job) remove(t *testing.T) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(j.dir, "tree")); err != nil {
		t.Fatal(err)
	}
}

func TestToolkit(t *testing.T) {
	for _, version := range []string{"v2", "v1"} {
		t.Run(version, func(t *testing.T) {
			s := newServer()
			m := newMachine(t, s, nil)
			j := newJob(t, m, version)
			if result, log := j.run(t, "restore", "tree", "linux-1", "linux-"); result != "null" || strings.Contains(log, "::warning::") {
				t.Fatalf("a miss: %s\n%s", result, log)
			}
			j.grow(t, 300)
			want := j.hashes(t)
			if result, log := j.run(t, "save", "tree", "linux-1"); result == "-1" || strings.Contains(log, "::warning::") {
				t.Fatalf("not saved: %s\n%s", result, log)
			}
			for _, keys := range [][]string{{"linux-1"}, {"linux-2", "windows-", "linux-"}} {
				j.remove(t)
				if result, log := j.run(t, append([]string{"restore", "tree"}, keys...)...); result != `"linux-1"` {
					t.Fatalf("%v: %s\n%s", keys, result, log)
				}
				if !maps.Equal(j.hashes(t), want) {
					t.Errorf("%v: the tree is not what was saved", keys)
				}
			}
			result, log := j.run(t, "save", "tree", "linux-1")
			if result != "-1" || strings.Contains(log, "::warning::") || !strings.Contains(log, "another job may be creating this cache") {
				t.Errorf("an existing key: %s\n%s", result, log)
			}
			if len(m.server.uploads) != 0 {
				t.Errorf("reservations are left: %v", m.server.uploads)
			}
			for _, line := range m.Lines(guestVM) {
				t.Log(line)
			}

			// The server is gone.
			s.set(func() { s.err = errors.New("connection refused") })
			if result, _ := j.run(t, "restore", "tree", "linux-1"); result != "null" {
				t.Errorf("restored %s without a server", result)
			}
			if result, _ := j.run(t, "save", "tree", "linux-3"); result != "-1" {
				t.Errorf("saved %s without a server", result)
			}
			if !maps.Equal(j.hashes(t), want) {
				t.Error("the job lost its files")
			}
		})
	}
}

// TestToolkitPeers restores from machines that die in the middle.
func TestToolkitPeers(t *testing.T) {
	conf := newAgents(t)
	s := newServer()
	firstConf := conf()
	first := newMachine(t, s, firstConf)
	j := newJob(t, first, "v2")
	j.grow(t, 300)
	want := j.hashes(t)
	if result, log := j.run(t, "save", "tree", "k"); result == "-1" {
		t.Fatal(log)
	}
	f, err := first.blobs.Open(s.entries[0].Digest)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	content := make([]byte, f.Size())
	if _, err := f.ReadAt(content, 0); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	brokenConf := conf()
	broken := api.BlobSource{Agent: peerAgentID(t, brokenConf), Tier: "ssd", URL: brokenPeer(t, brokenConf, content, &asked, hangUp)}

	s.sources = []api.BlobSource{broken}
	j.remove(t)
	if result, _ := newJobIn(t, j, newMachine(t, s, conf())).run(t, "restore", "tree", "k"); result != "null" || asked.Load() < 2 {
		t.Errorf("restored %s from a machine that broke down %d times", result, asked.Load())
	}
	s.sources = append(s.sources, api.BlobSource{Agent: peerAgentID(t, firstConf), Tier: "hdd", URL: first.servePeers()})
	second := newMachine(t, s, conf())
	if result, log := newJobIn(t, j, second).run(t, "restore", "tree", "k"); result != `"k"` {
		t.Errorf("%s\n%s", result, log)
	}
	if !maps.Equal(j.hashes(t), want) {
		t.Error("the tree is not what was saved")
	}
	for _, line := range second.Lines(guestVM) {
		t.Log(line)
	}
}

// newJobIn returns a job in the same directory on another machine.
func newJobIn(t *testing.T, j *job, m *machine) *job {
	t.Helper()
	other := newJob(t, m, "v2")
	other.env = append(other.env, "GITHUB_WORKSPACE="+j.dir)
	other.dir = j.dir
	return other
}
