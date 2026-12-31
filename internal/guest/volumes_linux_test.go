//go:build linux

package guest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

func newTestVolumes(t *testing.T, workDir, agentURL string) *volumes {
	t.Helper()
	return &volumes{
		agent: &httpjson.Client{
			HTTP:  http.DefaultClient,
			Base:  agentURL,
			Token: vmToken,
		},
		log:       slog.New(slog.DiscardHandler),
		dir:       filepath.Join(t.TempDir(), "state"),
		workDir:   workDir,
		sysBlock:  filepath.Join(t.TempDir(), "sys"),
		dev:       filepath.Join(t.TempDir(), "dev"),
		pathLocks: make(map[string]*pathLock),
	}
}

func TestResolveRequest(t *testing.T) {
	const workDir = "/opt/runherd/runner/_work"
	v := newTestVolumes(t, workDir, "http://127.0.0.1:1")

	cases := []struct {
		name      string
		ws, path  string
		wantCode  string
		wantSub   string
		wantCont  bool
		wantFull  string
		wantWSRel string
	}{
		{
			name: "host relative inside workspace",
			ws:   workDir + "/repo/repo", path: "node_modules",
			wantWSRel: "repo/repo", wantFull: "repo/repo/node_modules",
		},
		{
			name: "host absolute inside workspace",
			ws:   workDir + "/repo/repo", path: workDir + "/repo/repo/a/b/c",
			wantWSRel: "repo/repo", wantFull: "repo/repo/a/b/c",
		},
		{
			name: "host relative workspace rejected",
			ws:   "repo/repo", path: "node_modules",
			wantCode: api.CodeBadRequest,
		},
		{
			name: "host empty workspace rejected",
			ws:   "", path: "node_modules",
			wantCode: api.CodeBadRequest,
		},
		{
			name: "nul byte rejected",
			ws:   workDir + "/repo/repo", path: "node_modules\x00x",
			wantCode: api.CodeBadRequest,
		},
		{
			name: "host workspace outside workDir",
			ws:   "/etc", path: "ssh",
			wantCode: api.CodeUnsupported,
		},
		{
			name: "host spoofed _work outside workDir",
			ws:   "/etc/_work/repo/repo", path: "ssh",
			wantCode: api.CodeUnsupported,
		},
		{
			name: "host prefix collision",
			ws:   workDir + "-evil/repo/repo", path: "node_modules",
			wantCode: api.CodeUnsupported,
		},
		{
			name: "host reserved _temp workspace",
			ws:   workDir + "/_temp/sub", path: "x",
			wantCode: api.CodeUnsupported,
		},
		{
			name: "host reserved _actions workspace",
			ws:   workDir + "/_actions/org", path: "x",
			wantCode: api.CodeUnsupported,
		},
		{
			name: "host single component under _work",
			ws:   workDir + "/repo", path: "x",
			wantCode: api.CodeUnsupported,
		},
		{
			name: "host workspace root itself rejected",
			ws:   workDir + "/repo/repo", path: workDir + "/repo/repo",
			wantCode: api.CodeUnsupported,
		},
		{
			name: "host traversal to _temp",
			ws:   workDir + "/repo/repo", path: "../../_temp/foo",
			wantCode: api.CodeUnsupported,
		},
		{
			name: "host absolute /etc/passwd",
			ws:   workDir + "/repo/repo", path: "/etc/passwd",
			wantCode: api.CodeUnsupported,
		},
		{
			name: "host dotdot in workspace",
			ws:   workDir + "/repo/../repo/repo", path: "node_modules",
			wantCode: api.CodeUnsupported,
		},
		{
			name: "container inside workspace",
			ws:   "/__w/repo/repo", path: "node_modules",
			wantCont: true, wantWSRel: "repo/repo", wantFull: "repo/repo/node_modules",
		},
		{
			name: "container absolute outside __w",
			ws:   "/__w/repo/repo", path: "/only-inside",
			wantCode: api.CodeUnsupported, wantSub: "only exists inside the job container",
		},
		{
			name: "container inside __w but outside workspace",
			ws:   "/__w/repo/repo", path: "/__w/_temp/x",
			wantCode: api.CodeUnsupported, wantSub: "outside the workspace",
		},
		{
			name: "container traversal outside __w",
			ws:   "/__w/repo/repo", path: "../../../etc/shadow",
			wantCode: api.CodeUnsupported, wantSub: "only exists inside the job container",
		},
		{
			name: "container reserved _tool workspace",
			ws:   "/__w/_tool/node", path: "20",
			wantCode: api.CodeUnsupported,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := v.resolveRequest(VolumeRequest{Workspace: tc.ws, Path: tc.path, Key: "k", Version: "v"})
			if tc.wantCode != "" {
				if !httpjson.IsCode(err, tc.wantCode) {
					t.Fatalf("got err=%v, want code %s", err, tc.wantCode)
				}
				if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("got err=%q, want substring %q", err.Error(), tc.wantSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got.container != tc.wantCont || got.wsRel != tc.wantWSRel || got.fullRel != tc.wantFull {
				t.Fatalf("got %+v, want container=%v wsRel=%q fullRel=%q", got, tc.wantCont, tc.wantWSRel, tc.wantFull)
			}
		})
	}

	t.Run("empty trusted workDir fails closed", func(t *testing.T) {
		v2 := newTestVolumes(t, "", "http://127.0.0.1:1")
		_, err := v2.resolveRequest(VolumeRequest{Workspace: workDir + "/repo/repo", Path: "node_modules", Key: "k", Version: "v"})
		if !httpjson.IsCode(err, api.CodeUnsupported) {
			t.Fatalf("got err=%v, want %s", err, api.CodeUnsupported)
		}
	})
}

func TestWorkspaceOpenat2AndSymlinks(t *testing.T) {
	base := t.TempDir()
	workDir := filepath.Join(base, "_work")
	ws := filepath.Join(workDir, "repo", "repo")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	// workDir itself replaced by symlink must be rejected.
	linkWork := filepath.Join(base, "_work_link")
	if err := os.Symlink(workDir, linkWork); err != nil {
		t.Fatal(err)
	}
	if fd, _, err := openTrustedWorkDir(linkWork); err == nil {
		_ = unix.Close(fd)
		t.Fatal("openTrustedWorkDir followed symlink")
	} else if !httpjson.IsCode(err, api.CodeUnsupported) {
		t.Fatalf("got err=%v, want %s", err, api.CodeUnsupported)
	}

	workFD, _, err := openTrustedWorkDir(workDir)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(workFD)

	// Target symlink, intermediate symlink, dangling symlink, regular file, non-empty dir.
	if err := os.Symlink(outside, filepath.Join(ws, "link-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "missing"), filepath.Join(ws, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "plain-file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	nonEmpty := filepath.Join(ws, "nonempty")
	if err := os.Mkdir(nonEmpty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "item"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	emptyDir := filepath.Join(ws, "empty")
	if err := os.Mkdir(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{
		"repo/repo/link-dir",
		"repo/repo/link-dir/sub",
		"repo/repo/dangling",
		"repo/repo/plain-file",
		"repo/repo/plain-file/sub",
		"repo/repo/../../../outside",
		"../../../outside",
		outside,
	} {
		if err := mustBeEmptyAt(workFD, rel, rel); !httpjson.IsCode(err, api.CodeUnsupported) {
			t.Errorf("mustBeEmptyAt(%q) = %v, want %s", rel, err, api.CodeUnsupported)
		}
		if fd, created, err := ensureDirAt(workFD, rel, rel); err == nil {
			_ = unix.Close(fd)
			closeCreatedDirs(created)
			t.Errorf("ensureDirAt(%q) unexpectedly succeeded", rel)
		} else if !httpjson.IsCode(err, api.CodeUnsupported) {
			t.Errorf("ensureDirAt(%q) = %v, want %s", rel, err, api.CodeUnsupported)
		}
	}

	if err := mustBeEmptyAt(workFD, "repo/repo/nonempty", "nonempty"); !httpjson.IsCode(err, api.CodeUnsupported) || !strings.Contains(err.Error(), " exists and is not empty") {
		t.Errorf("nonempty: got %v", err)
	}
	if err := mustBeEmptyAt(workFD, "repo/repo/empty", "empty"); err != nil {
		t.Errorf("empty: got %v", err)
	}
	if err := mustBeEmptyAt(workFD, "repo/repo/does-not-exist", "does-not-exist"); err != nil {
		t.Errorf("missing: got %v", err)
	}
}

func TestEnsureDirAtConcurrentAndRollback(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "_work")
	ws := filepath.Join(workDir, "repo", "repo")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	workFD, _, err := openTrustedWorkDir(workDir)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(workFD)

	// Concurrent creation of shared parent directories must not fail with EEXIST.
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Go(func() {
			rel := filepath.ToSlash(filepath.Join("repo/repo/shared/nested", string(rune('a'+i))))
			fd, created, err := ensureDirAt(workFD, rel, rel)
			if err != nil {
				errs <- err
				return
			}
			_ = unix.Close(fd)
			closeCreatedDirs(created)
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ensureDirAt failed: %v", err)
	}

	// Rollback removes only the newly created dirs in reverse order.
	fd, created, err := ensureDirAt(workFD, "repo/repo/new1/new2/new3", "new1/new2/new3")
	if err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(fd)
	if len(created) != 3 {
		closeCreatedDirs(created)
		t.Fatalf("created %d dirs, want 3", len(created))
	}
	rollbackCreatedDirs(created)
	closeCreatedDirs(created)
	if _, err := os.Lstat(filepath.Join(ws, "new1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback left new1 behind: %v", err)
	}
	if _, err := os.Stat(ws); err != nil {
		t.Fatalf("rollback removed pre-existing workspace: %v", err)
	}
}

func TestLockPath(t *testing.T) {
	v := newTestVolumes(t, "/opt/runherd/runner/_work", "http://127.0.0.1:1")

	var active, maxActive atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			unlock := v.lockPath("/same")
			defer unlock()
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			// Yield briefly to increase contention.
			for range 1000 {
			}
			active.Add(-1)
		})
	}
	wg.Wait()
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("same path ran with concurrency %d, want 1", got)
	}
	v.mu.Lock()
	left := len(v.pathLocks)
	v.mu.Unlock()
	if left != 0 {
		t.Fatalf("pathLocks leaked %d entries", left)
	}

	// Distinct paths can hold locks simultaneously.
	unlockA := v.lockPath("/a")
	unlockB := v.lockPath("/b")
	unlockB()
	unlockA()
}

func TestPropagateMountsPartialRollback(t *testing.T) {
	makeNS := func(t *testing.T, id string) (namespace, *os.File) {
		t.Helper()
		f, err := os.CreateTemp(t.TempDir(), "ns-"+id)
		if err != nil {
			t.Fatal(err)
		}
		ms := mounts{{dev: "8:1", root: "/work", dir: "/__w", kind: "ext4"}}
		return namespace{file: f, mounts: ms}, f
	}
	ns1, f1 := makeNS(t, "1")
	ns2, f2 := makeNS(t, "2")
	ns3, f3 := makeNS(t, "3")
	others := []namespace{ns1, ns2, ns3}
	defer closeNamespaces(others)

	covered := place{dev: "8:1", path: "/work/repo/repo/node_modules"}
	var shown, undone []string
	var sawOpen bool
	err := propagateMounts(others, covered,
		func(o namespace, target string) error {
			shown = append(shown, filepath.Base(o.file.Name())+":"+target)
			if o.file == f3 {
				return errors.New("boom")
			}
			return nil
		},
		func(o namespace, target string) error {
			// Namespace fd must still be open during rollback.
			if _, serr := o.file.Stat(); serr != nil {
				t.Errorf("namespace fd closed before rollback: %v", serr)
			} else {
				sawOpen = true
			}
			undone = append(undone, filepath.Base(o.file.Name())+":"+target)
			if o.file == f2 {
				return errors.New("undo failed")
			}
			return nil
		},
	)
	if err == nil || !strings.Contains(err.Error(), "boom") || !strings.Contains(err.Error(), "undo failed") {
		t.Fatalf("got err=%v, want both show and undo errors", err)
	}
	if !sawOpen {
		t.Fatal("rollback did not verify open namespace fd")
	}
	wantShown := []string{
		filepath.Base(f1.Name()) + ":/__w/repo/repo/node_modules",
		filepath.Base(f2.Name()) + ":/__w/repo/repo/node_modules",
		filepath.Base(f3.Name()) + ":/__w/repo/repo/node_modules",
	}
	if !reflect.DeepEqual(shown, wantShown) {
		t.Fatalf("shown=%v, want %v", shown, wantShown)
	}
	// Reverse order, and f1 is still rolled back even though f2 undo failed.
	wantUndone := []string{
		filepath.Base(f2.Name()) + ":/__w/repo/repo/node_modules",
		filepath.Base(f1.Name()) + ":/__w/repo/repo/node_modules",
	}
	if !reflect.DeepEqual(undone, wantUndone) {
		t.Fatalf("undone=%v, want %v", undone, wantUndone)
	}

	closeNamespaces(others)
	for _, f := range []*os.File{f1, f2, f3} {
		if _, err := f.Stat(); err == nil {
			t.Errorf("namespace fd %s leaked open", f.Name())
		}
	}
}

func TestSaveRefusesSymlinkAndFileWithoutReserving(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	base := t.TempDir()
	workDir := filepath.Join(base, "_work")
	ws := filepath.Join(workDir, "repo", "repo")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	v := newTestVolumes(t, workDir, srv.URL)
	for _, name := range []string{"link", "file", "../outside"} {
		_, err := v.save(context.Background(), "valid-token", VolumeRequest{
			Workspace: ws, Path: name, Key: "k", Version: "v",
		})
		if !httpjson.IsCode(err, api.CodeUnsupported) {
			t.Errorf("save(%q) err=%v, want %s", name, err, api.CodeUnsupported)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("agent received %d calls, want 0", got)
	}
}

func TestVolumesCallHandlesCreateConflict(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		if strings.HasSuffix(r.URL.Path, "CreateCacheEntry") {
			_, _ = io.WriteString(w, `{"code":"already_exists","msg":"entry exists already"}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":"already_exists","msg":"unexpected"}`)
	}))
	defer srv.Close()

	v := newTestVolumes(t, t.TempDir(), srv.URL)
	ans, err := v.call(context.Background(), "CreateCacheEntry", "tok", cacheCall{Key: "k", Version: "v"})
	if err != nil {
		t.Fatalf("CreateCacheEntry 409 returned error: %v", err)
	}
	if ans.OK || !ans.conflict || ans.Message != "entry exists already" {
		t.Fatalf("got %+v, want OK=false Message=entry exists already", ans)
	}
	if _, err := v.call(context.Background(), "FinalizeCacheEntryUpload", "tok", cacheCall{Key: "k", Version: "v"}); err == nil {
		t.Fatal("FinalizeCacheEntryUpload 409 should return error")
	}
}

func TestLookupOnlySkipsFSAndWaitForDiskValidatesSerial(t *testing.T) {
	var hits atomic.Int32
	var gotHeader atomic.Value
	var nextBody atomic.Value
	nextBody.Store(`{"ok":true,"matched_key":"k-1","scope":"refs/heads/main"}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotHeader.Store(r.Header.Get(lookupOnlyHeader))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, nextBody.Load().(string))
	}))
	defer srv.Close()

	// Non-existent workDir proves LookupOnly doesn't scan FS or /proc.
	workDir := filepath.Join(t.TempDir(), "missing-work")
	v := newTestVolumes(t, workDir, srv.URL)
	resp, err := v.restore(context.Background(), "valid-token", VolumeRequest{
		Workspace: workDir + "/repo/repo", Path: "node_modules", Key: "k", Version: "v", LookupOnly: true,
	})
	if err != nil || !resp.Hit || resp.MatchedKey != "k-1" || resp.Scope == nil || *resp.Scope != "refs/heads/main" {
		t.Fatalf("got resp=%+v err=%v", resp, err)
	}
	if gotHeader.Load() != "1" {
		t.Fatalf("%s header = %q, want 1", lookupOnlyHeader, gotHeader.Load())
	}
	if hits.Load() != 1 {
		t.Fatalf("hits=%d, want 1", hits.Load())
	}

	// Empty shared scope is preserved distinctly from omitted legacy scope.
	nextBody.Store(`{"ok":true,"matched_key":"k-shared","scope":""}`)
	resp, err = v.restore(context.Background(), "valid-token", VolumeRequest{
		Workspace: workDir + "/repo/repo", Path: "node_modules", Key: "k", Version: "v", LookupOnly: true,
	})
	if err != nil || resp.Scope == nil || *resp.Scope != "" {
		t.Fatalf("shared scope: got resp=%+v err=%v", resp, err)
	}
	nextBody.Store(`{"ok":true,"matched_key":"k-legacy"}`)
	resp, err = v.restore(context.Background(), "valid-token", VolumeRequest{
		Workspace: workDir + "/repo/repo", Path: "node_modules", Key: "k", Version: "v", LookupOnly: true,
	})
	if err != nil || resp.Scope != nil {
		t.Fatalf("legacy scope: got resp=%+v err=%v", resp, err)
	}

	// Out-of-workspace LookupOnly returns unsupported without calling the agent.
	if _, err := v.restore(context.Background(), "valid-token", VolumeRequest{
		Workspace: workDir + "/repo/repo", Path: "/etc/passwd", Key: "k", Version: "v", LookupOnly: true,
	}); !httpjson.IsCode(err, api.CodeUnsupported) {
		t.Fatalf("got err=%v, want %s", err, api.CodeUnsupported)
	}
	if hits.Load() != 3 {
		t.Fatalf("out-of-workspace lookup hit agent: hits=%d", hits.Load())
	}

	for _, bad := range []string{"", "../sda", "a/b", "a\x00b"} {
		if _, err := v.waitForDisk(context.Background(), bad); err == nil {
			t.Errorf("waitForDisk(%q) unexpectedly succeeded", bad)
		}
	}
}
