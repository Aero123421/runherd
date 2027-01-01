//go:build unix

package e2e

import (
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github/githubtest"
	"github.com/Aero123421/runherd/internal/store"
)

// save is a step that makes a file of random bytes and saves it, see fakerunner.
func save(key string, mib int) string {
	return fmt.Sprintf("head -c %d /dev/urandom > file; cksum file; $NODE save file %s\n", mib<<20, key)
}

// restore is a step that gets a file back, if it can.
func restore(keys ...string) string {
	return "$NODE restore file " + strings.Join(keys, " ") + "; [ ! -e file ] || cksum file\n"
}

var checksum = regexp.MustCompile(`(?m)^\d+ \d+ file$`)

// job runs a job and returns its log.
func (w *world) job(j githubtest.Job) string {
	w.t.Helper()
	w.ok(w.queue(&j))
	_, log := w.github.Wait(&j, 0)
	return log
}

func (w *world) queue(j *githubtest.Job) *githubtest.Job {
	if j.Repo == "" {
		j.Repo = "acme/site"
	}
	if j.Name == "" {
		j.Name = "job"
	}
	j.Label = "runherd-linux"
	return w.github.Queue(j)
}

// ask sends a command to the server.
func (w *world) ask(method, path string, in, out any) {
	w.t.Helper()
	if err := client.Local(filepath.Join(w.cfg.DataDir, client.SocketName)).Do(w.t.Context(), method, path, in, out); err != nil {
		w.t.Fatal(err)
	}
}

// rest keeps jobs away from a machine, or lets them come again.
func (w *world) rest(m *machine, yes bool) {
	w.t.Helper()
	w.ask(http.MethodPatch, "machines/"+m.name, api.UpdateMachineRequest{Drained: &yes}, nil)
}

// says checks that a log has lines that match patterns.
func says(t *testing.T, log string, patterns ...string) {
	t.Helper()
	for _, p := range patterns {
		if !regexp.MustCompile("(?m)^" + p + "$").MatchString(log) {
			t.Errorf("no line %s in this log:\n%s", p, log)
		}
	}
}

// narrow is a network that holds back everything but the first bytes until it is
// opened.
type narrow struct {
	net.Listener
	left *atomic.Int64
	open chan struct{}
}

func (n narrow) Accept() (net.Conn, error) {
	c, err := n.Listener.Accept()
	return narrowConn{c, n}, err
}

type narrowConn struct {
	net.Conn
	n narrow
}

func (c narrowConn) Write(b []byte) (int, error) {
	if c.n.left.Add(-int64(len(b))) < 0 {
		<-c.n.open
	}
	return c.Conn.Write(b)
}

// TestCache saves an entry on one machine and restores it on another, which has the
// first bytes for the job while the rest is still on its way.
func TestCache(t *testing.T) {
	t.Parallel()
	for name, env := range map[string]map[string]string{"version 2": {}, "version 1": {"CACHE_V1": "1"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.github.Install("acme", "Organization")
			one := w.machine("one", big, nil)
			saved := w.job(githubtest.Job{Script: restore("linux-1", "linux-") + save("linux-1", 8), Env: env})
			says(t, saved, "nothing found for linux-1", "saved linux-1", `Runherd: saved "linux-1" \(8 MiB\) in \d+\.\d s\.`)

			line := narrow{left: new(atomic.Int64), open: make(chan struct{})}
			// Allow one full verified chunk plus TLS and recipe overhead.
			// The remaining bytes must still be in flight when the job reads.
			line.left.Store(blob.MaxChunkSize + (128 << 10))
			one.stop()
			one.line = func(l net.Listener) net.Listener { line.Listener = l; return line }
			one.run()
			w.rest(one, true)
			w.machine("two", big, nil)
			g := newGate(t)
			env := map[string]string{"CACHE_GATE": g.dir, "CACHE_V1": env["CACHE_V1"]}
			copied := w.queue(&githubtest.Job{Script: restore("linux-2", "linux-"), Env: env})
			g.started(t, 1)
			close(line.open)
			g.open(t)
			w.ok(copied)
			_, log := w.github.Wait(copied, 0)
			says(t, log, "restored linux-1", checksum.FindString(saved), `Runherd: restored "linux-1" \(8 MiB\) from another machine in \d+\.\d s\.`)

			one.stop()
			log = w.job(githubtest.Job{Script: restore("linux-1"), Env: env})
			says(t, log, "restored linux-1", checksum.FindString(saved), `Runherd: restored "linux-1" \(8 MiB\) from this machine's SSD in \d+\.\d s\.`)
		})
	}
}

// cutOnce closes the first peer connection once after writing `after` bytes so
// the receiving machine must resume with HTTP Range 206.
type cutOnce struct {
	net.Listener
	after int64
	cut   atomic.Bool
	conns atomic.Int64
}

func (l *cutOnce) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.conns.Add(1)
	return &cutConn{Conn: c, l: l}, nil
}

type cutConn struct {
	net.Conn
	l    *cutOnce
	sent atomic.Int64
}

func (c *cutConn) Write(b []byte) (int, error) {
	if !c.l.cut.Load() && c.sent.Load()+int64(len(b)) >= c.l.after && c.l.cut.CompareAndSwap(false, true) {
		keep := max(int64(0), c.l.after-c.sent.Load())
		var n int
		var err error
		if keep > 0 {
			n, err = c.Conn.Write(b[:keep])
			c.sent.Add(int64(n))
		}
		_ = c.Conn.Close()
		if err != nil {
			return n, err
		}
		return n, net.ErrClosed
	}
	n, err := c.Conn.Write(b)
	c.sent.Add(int64(n))
	return n, err
}

var sha256Line = regexp.MustCompile(`(?m)^([0-9a-f]{64})  file$`)

// TestCacheRangeResume restores an entry using parallel HTTP Range 206 requests
// with mid-stream interruption and resume, including a mid-transfer peer drop,
// and verifies the exact bytes and SHA-256 digest in the job.
func TestCacheRangeResume(t *testing.T) {
	t.Parallel()
	const digest = "if command -v sha256sum >/dev/null; then sha256sum file; else shasum -a 256 file; fi"
	for name, baseEnv := range map[string]map[string]string{"version 2": {}, "version 1": {"CACHE_V1": "1"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.github.Install("acme", "Organization")
			one := w.machine("one", big, nil)
			saved := w.job(githubtest.Job{
				Script: fmt.Sprintf("head -c %d /dev/urandom > file; cksum file; %s; $NODE save file linux-1\n", 8<<20, digest),
				Env:    baseEnv,
			})
			says(t, saved, "saved linux-1", `Runherd: saved "linux-1" \(8 MiB\) in \d+\.\d s\.`)
			wantSum := checksum.FindString(saved)
			wantSHA := sha256Line.FindStringSubmatch(saved)
			if wantSum == "" || len(wantSHA) != 2 {
				t.Fatalf("missing checksum/sha256 in save log:\n%s", saved)
			}

			line := &cutOnce{after: 2 << 20}
			one.stop()
			one.line = func(l net.Listener) net.Listener { line.Listener = l; return line }
			one.run()
			w.rest(one, true)
			w.machine("two", big, nil)

			rangeEnv := map[string]string{"CACHE_RANGE": "1", "CACHE_V1": baseEnv["CACHE_V1"]}
			restoreScript := "$NODE restore file linux-2 linux-1; [ ! -e file ] || { cksum file; " + digest + "; }\n"
			log := w.job(githubtest.Job{Script: restoreScript, Env: rangeEnv})
			if !line.cut.Load() || line.conns.Load() < 2 {
				t.Errorf("peer transfer was not interrupted and resumed: cut=%v conns=%d", line.cut.Load(), line.conns.Load())
			}
			says(t, log,
				"range-ok chunks=8 resumed=2 bytes=8388608 sha256="+wantSHA[1],
				"restored linux-1",
				regexp.QuoteMeta(wantSum),
				regexp.QuoteMeta(wantSHA[0]),
				`Runherd: restored "linux-1" \(8 MiB\) from another machine in \d+\.\d s\.`,
			)

			// Re-read from two's own SSD using parallel Range 206 + interruption/resume.
			one.stop()
			log = w.job(githubtest.Job{Script: restoreScript, Env: rangeEnv})
			says(t, log,
				"range-ok chunks=8 resumed=2 bytes=8388608 sha256="+wantSHA[1],
				"restored linux-1",
				regexp.QuoteMeta(wantSum),
				regexp.QuoteMeta(wantSHA[0]),
				`Runherd: restored "linux-1" \(8 MiB\) from this machine's SSD in \d+\.\d s\.`,
			)
		})
	}
}

// TestCacheScopes has jobs look for what others saved.
func TestCacheScopes(t *testing.T) {
	t.Parallel()
	w := newWorld(t, func(c *config.Server) {
		c.GitHub[0].AllowForks = true
		c.Cache.Scope, c.Cache.Groups = "group", map[string][]string{"web": {"acme/site", "acme/shop"}}
	})
	w.github.Install("acme", "Organization")
	w.machine("one", big, nil)
	jobs := map[string]githubtest.Job{
		"main":  {},
		"pull":  {Event: "pull_request", Ref: "refs/pull/7/merge", Head: "acme/site"},
		"fork":  {Event: "pull_request", Ref: "refs/pull/8/merge", Head: "stranger/site"},
		"shop":  {Repo: "acme/shop"},
		"other": {Repo: "acme/other"},
	}
	var running []*githubtest.Job
	each := func(script func(who string) string) {
		g := newGate(t)
		running = nil
		for who, j := range jobs {
			j.Name, j.Script = who, g.script()+"\n"+script(who)
			running = append(running, w.queue(&j))
		}
		// Before GitHub's own message about a job has arrived, it finds nothing of other
		// repositories, whatever the rules are.
		eventually(t, "the server to hear from GitHub about all jobs", func() bool {
			var known []api.Job
			w.ask(http.MethodGet, "jobs?state=running", nil, &known)
			return len(known) == len(jobs)
		})
		g.open(t)
		w.ok(running...)
	}
	each(func(who string) string { return save("of-"+who, 1) })
	each(func(string) string {
		return restore("of-main") + restore("of-pull") + restore("of-fork") + restore("of-shop") + restore("of-other")
	})
	sees := map[string]string{
		"main": "main shop", "pull": "main pull shop", "fork": "main fork", "shop": "main shop", "other": "other",
	}
	for _, j := range running {
		_, log := w.github.Wait(j, 0)
		var found []string
		for _, line := range regexp.MustCompile(`(?m)^restored of-(.*)$`).FindAllStringSubmatch(log, -1) {
			found = append(found, line[1])
		}
		if got := strings.Join(found, " "); got != sees[j.Name] {
			t.Errorf("%s sees what these saved: %s; want: %s", j.Name, got, sees[j.Name])
		}
	}
}

// tiers says where the bytes of entries are, by their keys, for example "a:hdd b:ssd".
// disks is what the machine has, and index is what the server believes.
func (w *world) tiers(m *machine) (disks, index string) {
	w.t.Helper()
	db, err := store.Open(w.t.Context(), "", filepath.Join(w.cfg.DataDir, store.File))
	if err != nil {
		w.t.Fatal(err)
	}
	defer db.Close()
	entries, err := db.CacheEntries(w.t.Context(), "acme/site", "", 100)
	if err != nil {
		w.t.Fatal(err)
	}
	slices.SortFunc(entries, func(a, b *api.CacheEntry) int { return strings.Compare(a.Key, b.Key) })
	_, blobs, _, _ := m.blobs.Changes(0)
	for _, e := range entries {
		if n := slices.IndexFunc(blobs, func(b api.BlobState) bool { return b.Digest == e.Digest }); n >= 0 {
			disks += " " + e.Key + ":" + blobs[n].Tier
			blobs = slices.Delete(blobs, n, n+1)
		}
		holders, err := db.BlobHolders(w.t.Context(), e.Digest)
		if err != nil {
			w.t.Fatal(err)
		}
		index += " " + e.Key + ":"
		for _, h := range holders {
			index += h.Tier
		}
	}
	return strings.TrimSpace(disks + strings.Repeat(" ?", len(blobs))), strings.TrimSpace(index)
}

// later stops the server, makes the cache older, and starts it again.
func (w *world) later(d time.Duration) {
	w.t.Helper()
	w.stop()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(w.cfg.DataDir, store.File))
	if err != nil {
		w.t.Fatal(err)
	}
	defer db.Close()
	for _, change := range []string{
		"UPDATE cache_entries SET used_at = used_at - ?",
		"UPDATE cache_blobs SET unused_since = unused_since - ? WHERE unused_since > 0",
	} {
		if _, err := db.ExecContext(w.t.Context(), change, d.Milliseconds()); err != nil {
			w.t.Fatal(err)
		}
	}
	w.start()
}

// TestCacheTiers fills an SSD and a hard disk, and then what a repository may have.
func TestCacheTiers(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.github.Install("acme", "Organization")
	m := w.machine("one", big, nil)
	m.disks.Tiers = []config.Tier{
		{Path: filepath.Join(m.dir, "ssd"), Kind: "ssd", Max: 30 * config.MiB},
		{Path: filepath.Join(m.dir, "hdd"), Kind: "hdd", Max: 20 * config.MiB},
	}
	restart := func(demoteAfter time.Duration) {
		m.stop()
		m.disks.DemoteAfter = demoteAfter
		m.run()
	}
	have := func(want string) {
		t.Helper()
		eventually(t, "the disks to have "+want, func() bool { disks, _ := w.tiers(m); return disks == want })
	}

	restart(0)
	w.job(githubtest.Job{Script: save("a", 8)})
	restart(time.Millisecond)
	have("a:hdd")
	restart(0)
	says(t, w.job(githubtest.Job{Script: restore("a")}), `Runherd: restored "a" \(8 MiB\) from this machine's hard disk in .*`)
	have("a:ssd")
	says(t, w.job(githubtest.Job{Script: restore("a") + save("b", 8) + save("c", 8)}), `Runherd: restored "a" \(8 MiB\) from this machine's SSD in .*`)

	// Above 27 MiB, what was not used for the longest time moves to the hard disk. Above
	// 18 MiB it goes from there.
	w.job(githubtest.Job{Script: save("d", 4)})
	have("a:hdd b:ssd c:ssd d:ssd")
	w.job(githubtest.Job{Script: restore("b") + save("e", 8)})
	have("a:hdd b:ssd c:hdd d:ssd e:ssd")
	w.job(githubtest.Job{Script: save("f", 8)})
	have("b:ssd c:hdd d:hdd e:ssd f:ssd")
	eventually(t, "the index to agree", func() bool { _, index := w.tiers(m); return index == "a: b:ssd c:hdd d:hdd e:ssd f:ssd" })
	says(t, w.job(githubtest.Job{Script: restore("a")}), "nothing found for a")

	w.later(2 * time.Hour)
	w.job(githubtest.Job{Script: restore("b")})
	w.cfg.Cache.MaxSizePerRepo = 20 * config.MiB
	w.later(0)
	eventually(t, "the repository to have no more than 20 MiB", func() bool { _, index := w.tiers(m); return index == "b:ssd f:ssd" })
	w.later(2 * time.Hour)
	w.job(githubtest.Job{Script: save("g", 1)})
	have("b:ssd f:ssd g:ssd")
}

// TestCacheRestarts restarts the server and the agent while one job saves an entry and
// another one restores it.
func TestCacheRestarts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.github.Install("acme", "Organization")
	m := w.machine("one", big, nil)
	saved := checksum.FindString(w.job(githubtest.Job{Script: save("old", 32)})) // more than what is under way on a connection
	during := func(key string, restart func(goOn func())) (saving, restoring string) {
		g := newGate(t)
		env := map[string]string{"CACHE_GATE": g.dir}
		jobs := []*githubtest.Job{
			w.queue(&githubtest.Job{Name: "saves", Script: save(key, 4), Env: env}),
			w.queue(&githubtest.Job{Name: "restores", Script: restore("old"), Env: env}),
		}
		g.started(t, 2)
		restart(func() { g.open(t) })
		w.ok(jobs...)
		_, saving = w.github.Wait(jobs[0], 0)
		_, restoring = w.github.Wait(jobs[1], 0)
		return saving, restoring
	}

	// The upload ends while there is no server that could be told.
	saving, restoring := during("one", func(goOn func()) {
		w.stop()
		goOn()
		eventually(t, "the upload is complete", func() bool { _, blobs, _, _ := m.blobs.Changes(0); return len(blobs) == 2 })
		w.start()
	})
	says(t, saving, "saved one")
	says(t, restoring, "restored old", saved)
	says(t, w.job(githubtest.Job{Script: restore("one")}), "restored one", checksum.FindString(saving))

	// What is under way when an agent stops is lost, but nothing else.
	saving, restoring = during("two", func(goOn func()) { m.stop(); m.run(); goOn() })
	says(t, saving, "could not save two: .*")
	says(t, restoring, "could not restore old: .*")
	w.freed()
	again := w.job(githubtest.Job{Script: restore("two") + save("two", 4)})
	says(t, again, "nothing found for two", "saved two")
	says(t, w.job(githubtest.Job{Script: restore("two")}), "restored two", checksum.FindString(again))
	says(t, w.job(githubtest.Job{Script: restore("old")}), "restored old", saved)
	m.clean()
}

// freed waits until the server has given up all unfinished uploads, whose keys nobody
// else can use before. It does so when it hears that their VMs are gone.
func (w *world) freed() {
	w.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(w.cfg.DataDir, store.File))
	if err != nil {
		w.t.Fatal(err)
	}
	defer db.Close()
	eventually(w.t, "the server to give up unfinished uploads", func() bool {
		var n int
		return db.QueryRowContext(w.t.Context(), "SELECT COUNT(*) FROM cache_uploads").Scan(&n) == nil && n == 0
	})
}

// clean checks that no unfinished upload takes room on a machine.
func (m *machine) clean() {
	eventually(m.t, "unfinished files to be gone", func() bool {
		files, _ := filepath.Glob(filepath.Join(m.dir, "ssd", "tmp", "*"))
		return len(files) == 0
	})
}

// TestCacheLosses has two jobs that save the same entry, one that ends in the middle
// of it, and a machine that goes away with the only copy.
func TestCacheLosses(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.github.Install("acme", "Organization")
	one := w.machine("one", big, nil)
	g := newGate(t)
	env := map[string]string{"CACHE_GATE": g.dir}
	first := w.queue(&githubtest.Job{Script: save("k", 4), Env: env})
	g.started(t, 1)
	says(t, w.job(githubtest.Job{Script: save("k", 4)}), "could not save k: .*another job is saving it right now.*")
	g.open(t)
	w.ok(first)
	_, saved := w.github.Wait(first, 0)
	says(t, w.job(githubtest.Job{Script: restore("k")}), "restored k", checksum.FindString(saved))

	never := newGate(t)
	env = map[string]string{"CACHE_GATE": never.dir}
	w.job(githubtest.Job{Script: "(" + save("half", 4) + ") > log 2>&1 & while [ ! -e $CACHE_GATE/started-$GITHUB_JOB ]; do sleep 0.05; done", Env: env})
	w.freed()
	says(t, w.job(githubtest.Job{Script: restore("half") + save("half", 4)}), "nothing found for half", "saved half")
	one.clean()

	// The only copy has changed on its disk. What arrives is checked, so nobody gets it.
	w.rest(one, true)
	two := w.machine("two", big, nil)
	blobs, err := filepath.Glob(filepath.Join(one.dir, "ssd/blobs/*/*"))
	if err != nil || len(blobs) == 0 {
		t.Fatal(blobs, err)
	}
	for _, path := range blobs {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("something else"), 0); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	says(t, w.job(githubtest.Job{Script: restore("k") + "echo went on"}), "could not restore k: .*", "went on")

	one.stop()
	says(t, w.job(githubtest.Job{Script: restore("k") + "echo went on"}), "nothing found for k", "went on")
	two.empty(t)
}
