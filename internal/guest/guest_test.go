package guest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

// The test program doubles as the launcher, as the real one does.
func TestMain(m *testing.M) {
	if self, err := os.Executable(); err == nil && IsLauncher(self) {
		code, err := Launch(self, os.Args[1:])
		fmt.Fprintln(os.Stderr, err)
		os.Exit(code)
	}
	os.Exit(m.Run())
}

const (
	testServerURL  = "https://github.com"
	testResultsURL = "https://results-receiver.actions.githubusercontent.com/"
)

// vm is a helper with a forwarder and a directory like that of GitHub's runner,
// in which the launcher stands in for the real node of this machine.
type vm struct {
	*Helper
	t         *testing.T
	agent     *fakeAgent
	github    *httptest.Server // everything of GitHub that is not the cache
	forwarder *forwarder
	node      string
	container int // a process of the job container that actions run in, if any
}

func (v *vm) workspace() string { return filepath.Join(v.RunnerDir, "_work", "repo", "repo") }

// path returns how actions see a path.
func (v *vm) path(path string) string {
	if v.container != 0 {
		path = strings.Replace(path, filepath.Join(v.RunnerDir, "_work"), "/__w", 1)
		path = strings.Replace(path, filepath.Join(v.RunnerDir, "externals"), "/__e", 1)
	}
	return path
}

func redirectForwarderToTestServer(f *forwarder, targetURL string, srv *httptest.Server) {
	target, err := url.Parse(targetURL)
	if err != nil {
		panic(err)
	}
	port, err := effectivePort(target)
	if err != nil {
		panic(err)
	}
	wantAddr := net.JoinHostPort(canonicalHost(target.Hostname()), port)
	tr := f.toGitHub.Transport.(*http.Transport)
	if srv.TLS != nil {
		cfg := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		cfg.ServerName = "127.0.0.1"
		tr.TLSClientConfig = cfg
	}
	baseDial := (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		h, p, err := net.SplitHostPort(addr)
		if err == nil && net.JoinHostPort(canonicalHost(h), p) == wantAddr {
			return baseDial(ctx, network, srv.Listener.Addr().String())
		}
		return nil, fmt.Errorf("unexpected test dial target %q", addr)
	}
}

func newVM(t *testing.T) *vm {
	v := &vm{t: t, agent: newFakeAgent(t), github: newGitHub(t)}
	dir, err := filepath.EvalSymlinks(t.TempDir()) // GitHub's client compares paths, and a Mac has a link there
	if err != nil {
		t.Fatal(err)
	}
	newRunner(t, dir)
	v.node = filepath.Join(dir, "externals", "node24", "bin", "node")
	v.Helper = &Helper{
		Boot:      api.Bootstrap{Version: 1, Instance: "i", AgentURL: v.agent.URL, Token: vmToken},
		RunnerDir: dir, StateDir: filepath.Join(dir, "state"), Log: slog.New(slog.NewTextHandler(t.Output(), nil)),
	}
	err = errors.Join(os.MkdirAll(v.workspace(), 0o755), os.Mkdir(filepath.Join(dir, "_work", "_temp"), 0o755))
	if err != nil {
		t.Fatal(err)
	}
	if v.forwarder, err = v.startForwarder(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := v.forwarder.setAssignment(testServerURL, nil); err != nil {
		t.Fatal(err)
	}
	redirectForwarderToTestServer(v.forwarder, testResultsURL, v.github)
	if err := v.installLauncher(v.forwarder.forwarding); err != nil {
		t.Fatal(err)
	}
	// This may be somebody's machine. Only tests that made provisions may mount anything.
	v.forwarder.volumes.unusable = errors.New("this is a test")
	return v
}

func newGitHub(t *testing.T) *httptest.Server {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "GitHub got %s %s from %q: %s", r.Method, r.RequestURI, r.Header.Get("User-Agent"), body)
	}))
	t.Cleanup(s.Close)
	return s
}

// newRunner fills dir with the parts of GitHub's runner that matter here.
func newRunner(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs symbolic links, which Windows reserves for administrators")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if node, err = filepath.EvalSymlinks(node); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"node24", "node24_alpine"} {
		externals := filepath.Join(dir, "externals", name)
		if err := errors.Join(
			os.MkdirAll(filepath.Join(externals, "bin"), 0o755),
			os.Symlink(node, filepath.Join(externals, "bin", "node")),
		); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "darwin" { // Homebrew's node looks here for its library
			if err := os.Symlink(filepath.Join(node, "../../lib"), filepath.Join(externals, "lib")); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// action returns a command as GitHub's runner starts JavaScript actions.
func (v *vm) action(args ...string) *exec.Cmd {
	cmd := exec.Command(v.path(v.node), args...)
	cmd.Dir = v.workspace()
	if v.container != 0 {
		cmd = exec.Command("nsenter", append([]string{"--target", strconv.Itoa(v.container), "--mount", "--wdns=" + v.path(v.workspace())}, cmd.Args...)...)
	}
	temp := filepath.Join(v.RunnerDir, "_work", "_temp")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + v.path(temp), "RUNNER_TEMP=" + v.path(temp),
		"GITHUB_WORKSPACE=" + v.path(v.workspace()), "GITHUB_REF=refs/heads/main", "GITHUB_SERVER_URL=https://github.com",
		"ACTIONS_CACHE_SERVICE_V2=True", "ACTIONS_RUNTIME_TOKEN=" + jobToken,
		"ACTIONS_RESULTS_URL=" + testResultsURL, "ACTIONS_CACHE_URL=" + testResultsURL + "cache/",
	}
	return cmd
}

// run runs a command and returns what it says.
func run(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

func TestLauncherRedirectsActions(t *testing.T) {
	v := newVM(t)
	const script = `
		const e = process.env
		console.log(JSON.stringify([e.ACTIONS_RESULTS_URL, e.ACTIONS_CACHE_URL, e.RUNHERD_URL, e.no_proxy ?? null, process.argv.slice(1)]))
		fetch(e.ACTIONS_RESULTS_URL + 'twirp/github.actions.results.api.v1.ArtifactService/X?a=b;c', {method: 'POST', body: 'hello'})
			.then(r => r.text()).then(console.log)`
	f := v.forwarder.URL
	want := fmt.Sprintf(`["%s/","%s/","%s",null,["a b","--c"]]`, f, f, f) + "\n" +
		`GitHub got POST /twirp/github.actions.results.api.v1.ArtifactService/X?a=b;c from "node": hello` + "\n"
	if got := run(t, v.action("--no-maglev", "-e", script, "--", "a b", "--c")); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}

	// Behind a proxy, neither the forwarder nor the agent may be asked for through it.
	cmd := v.action("-p", "process.env.no_proxy === process.env.NO_PROXY && process.env.no_proxy")
	cmd.Env = append(cmd.Env, "http_proxy=http://127.0.0.1:1", "no_proxy=a.example", "NO_PROXY=b.example")
	if got, want := run(t, cmd), "a.example,b.example,127.0.0.1,cache.runherd.internal\n"; got != want {
		t.Errorf("no_proxy is %q, want %q", got, want)
	}
	if err := v.forwarder.setAssignment(testServerURL, &api.Proxy{URL: "http://127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	cmd = v.action("-p", "process.env.no_proxy === process.env.NO_PROXY && process.env.no_proxy")
	cmd.Env = append(cmd.Env, "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=B.example, 127.0.0.1")
	if got, want := run(t, cmd), "B.example,127.0.0.1,cache.runherd.internal\n"; got != want {
		t.Errorf("NO_PROXY-only merge is %q, want %q", got, want)
	}
}

func TestLauncherLeavesTheRestAlone(t *testing.T) {
	v := newVM(t)
	const script = `console.log(process.env.ACTIONS_RESULTS_URL, process.env.RUNHERD_URL)`

	// The runner uses its node for other things too.
	cmd := exec.Command(v.node, "-e", script)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	if got := run(t, cmd); got != "undefined undefined\n" {
		t.Errorf("without the variables: %q", got)
	}

	// Whatever is wrong, the action has to run as it would without us.
	file := filepath.Join(v.RunnerDir, "externals", forwardingFile)
	good, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for what, content := range map[string]string{
		"nobody answers": strings.Replace(string(good), v.forwarder.URL, "http://127.0.0.1:1", 1),
		"wrong key":      strings.Replace(string(good), v.forwarder.Key.Reveal(), "x", 1),
		"damaged file":   "{",
	} {
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		got := run(t, v.action("-e", script))
		if !strings.HasSuffix(got, "\n"+testResultsURL+" undefined\n") || !strings.HasPrefix(got, "Runherd's cache is not available") {
			t.Errorf("%s: %q", what, got)
		}
	}
}

func TestLauncherIsTransparent(t *testing.T) {
	v := newVM(t)
	// Installing it again, as after a restart of the helper, must not lose the real node.
	if err := v.installLauncher(v.forwarder.forwarding); err != nil {
		t.Fatal(err)
	}
	cmd := v.action("-e", `
		process.stdin.on('data', d => process.stdout.write(process.pid + ' ' + d))
		process.on('SIGINT', () => process.exit(42))`)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(in, "ping")
	if got, _ := bufio.NewReader(out).ReadString('\n'); got != fmt.Sprintf("%d ping\n", cmd.Process.Pid) {
		t.Errorf("the action says %q, want its input and the number of the process that the runner started", got)
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if _ = cmd.Wait(); cmd.ProcessState.ExitCode() != 42 {
		t.Errorf("%v, want exit code 42 after an interrupt", cmd.ProcessState)
	}
}

// cacheAction runs a step of our own action, which brings GitHub's cache client
// along, and returns its log. What it writes for the runner stays until the next
// restore step.
func (v *vm) cacheAction(step string, inputs map[string]string, env ...string) string {
	v.t.Helper()
	script, err := filepath.Abs("../../actions/cache/dist/" + step + ".js")
	if err != nil {
		v.t.Fatal(err)
	}
	cmd := v.action(script)
	for _, name := range []string{"output", "state"} {
		file := filepath.Join(v.RunnerDir, "_work", "_temp", name)
		if step == "restore" {
			if err := os.WriteFile(file, nil, 0o666); err != nil {
				v.t.Fatal(err)
			}
		}
		cmd.Env = append(cmd.Env, "GITHUB_"+strings.ToUpper(name)+"="+v.path(file))
	}
	for name, value := range inputs {
		cmd.Env = append(cmd.Env, "INPUT_"+strings.ToUpper(name)+"="+value)
	}
	if step == "save" {
		cmd.Env = append(cmd.Env, "STATE_found="+v.written("state")["found"])
	}
	cmd.Env = append(cmd.Env, env...)
	log := run(v.t, cmd)
	v.t.Logf("%s:\n%s", step, log)
	return log
}

// written returns what the last action wrote into one of the runner's files.
func (v *vm) written(file string) map[string]string {
	b, err := os.ReadFile(filepath.Join(v.RunnerDir, "_work", "_temp", file))
	if err != nil {
		v.t.Fatal(err)
	}
	values := map[string]string{}
	lines := strings.Split(string(b), "\n")
	for i := 0; i+2 < len(lines); i += 3 { // name<<end, value, end
		name, _, _ := strings.Cut(lines[i], "<<")
		values[name] = lines[i+1]
	}
	return values
}

// TestCacheClient runs GitHub's own client against the forwarder, in both versions
// of the protocol and with files that need more than one block.
func TestCacheClient(t *testing.T) {
	for name, env := range map[string][]string{
		"v2": nil,
		"v1": {"GITHUB_SERVER_URL=https://ghes.example"},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVM(t)
			big := make([]byte, 5<<20)
			_, _ = rand.Read(big)
			file := filepath.Join(v.workspace(), "data", "file")
			if err := errors.Join(os.Mkdir(filepath.Dir(file), 0o755), os.WriteFile(file, big, 0o600)); err != nil {
				t.Fatal(err)
			}
			// A pattern is nothing for volumes, so this goes through GitHub's client.
			in := map[string]string{"path": "dat?", "key": "k-1", "restore-keys": "k-"}
			if log := v.cacheAction("restore", in, env...); !strings.Contains(log, "Cache not found for input keys: k-1, k-") || v.written("output")["cache-hit"] != "" {
				t.Fatal("there was a hit in an empty cache")
			}
			if log := v.cacheAction("save", in, env...); !strings.Contains(log, "Cache saved with key: k-1") {
				t.Fatal("not saved")
			}

			for key, hit := range map[string]string{"k-1": "true", "k-2": "false"} {
				if err := os.RemoveAll(filepath.Dir(file)); err != nil {
					t.Fatal(err)
				}
				in["key"] = key
				v.cacheAction("restore", in, env...)
				if got := v.written("output")["cache-hit"]; got != hit {
					t.Errorf("cache-hit is %q for the key %s, want %q", got, key, hit)
				}
				if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, big) {
					t.Errorf("what came back is not what was stored (%v)", err)
				}
			}
			for _, call := range v.agent.calls {
				if strings.Contains(call, "cache/volume") || strings.HasSuffix(call, "attach") {
					t.Errorf("a pattern was tried as a volume: %s", call)
				}
			}
		})
	}
}

// On other runners there is a cache like GitHub's, but nothing of ours. There the
// action uses that one, for directories too.
func TestActionElsewhere(t *testing.T) {
	v := newVM(t)
	cache := "ACTIONS_RESULTS_URL=" + v.forwarder.URL + "/"
	v.node = filepath.Join(filepath.Dir(v.node), nodeName) // without the launcher
	file := filepath.Join(v.workspace(), "node_modules", "file")
	if err := errors.Join(os.Mkdir(filepath.Dir(file), 0o755), os.WriteFile(file, []byte("x"), 0o600)); err != nil {
		t.Fatal(err)
	}
	in := map[string]string{"path": "node_modules\nmissing", "key": "k"}
	if log := v.cacheAction("restore", in, cache); !strings.Contains(log, "Cache not found for input keys: k") {
		t.Error("there was a hit in an empty cache")
	}
	if log := v.cacheAction("save", in, cache); !strings.Contains(log, "Cache saved with key: k") {
		t.Error("not saved")
	}
	if err := os.RemoveAll(filepath.Dir(file)); err != nil {
		t.Fatal(err)
	}
	v.cacheAction("restore", in, cache)
	if b, err := os.ReadFile(file); string(b) != "x" || v.written("output")["cache-hit"] != "true" {
		t.Errorf("the second job got %q, %v", b, err)
	}
	if log := v.cacheAction("save", in, cache); !strings.Contains(log, "Cache hit occurred on the primary key k") {
		t.Error("saved again")
	}
	if calls := strings.Join(v.agent.calls, " "); strings.Contains(calls, "volume") || strings.Contains(calls, "attach") {
		t.Errorf("the action tried volumes: %s", calls)
	}
}

// Without an agent, jobs go on without a cache, and without waiting for it.
func TestCacheClientWithoutAgent(t *testing.T) {
	for name, env := range map[string][]string{
		"v2": nil,
		"v1": {"GITHUB_SERVER_URL=https://ghes.example"},
	} {
		for how, answer := range map[string]http.HandlerFunc{
			"gone":   nil,
			"broken": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) },
			"dying": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				_, _ = io.WriteString(w, `{"ok":`)
				panic(http.ErrAbortHandler)
			},
		} {
			t.Run(name+" "+how, func(t *testing.T) {
				v := newVM(t)
				if answer == nil {
					v.agent.Close()
				}
				v.agent.Config.Handler = answer
				if err := os.Mkdir(filepath.Join(v.workspace(), "data"), 0o755); err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				in := map[string]string{"path": "dat?", "key": "k"}
				if log := v.cacheAction("restore", in, env...); !strings.Contains(log, "Cache not found") || strings.Contains(log, "::warning") {
					t.Error("not a normal miss")
				}
				if log := v.cacheAction("save", in, env...); !strings.Contains(log, "Failed to save: Unable to reserve cache") || strings.Contains(log, "::error") {
					t.Error("saving did not fail quietly")
				}
				if took := time.Since(start); took > 15*time.Second { // the toolkit would try again for much longer
					t.Errorf("this took %s", took)
				}
			})
		}
	}
}

// BuildKit fails the build when it cannot save something, so it is told that all is
// well. The job's log says otherwise.
func TestBuildKitWithoutAgent(t *testing.T) {
	v := newVM(t)
	if err := v.saveState(); err != nil {
		t.Fatal(err)
	}
	v.agent.Close()
	do := func(method, address string, body io.Reader) (status int, header http.Header, a struct {
		OK      bool
		URL     string `json:"signed_upload_url"`
		CacheID int
	}) {
		t.Helper()
		r, _ := http.NewRequest(method, address, body)
		r.Header.Set("User-Agent", "buildkit/v0.26")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			err = json.NewDecoder(resp.Body).Decode(&a)
		}
		if err != nil || resp.StatusCode >= 300 {
			t.Errorf("%s %s: %s, %v", method, address, resp.Status, err)
		}
		return resp.StatusCode, resp.Header, a
	}
	entry, layer := strings.NewReader(`{"key":"k","version":"v"}`), make([]byte, 5<<20)

	v2 := v.forwarder.URL + cacheV2
	if _, _, a := do("POST", v2+"GetCacheEntryDownloadURL", entry); a.OK {
		t.Error("found something without an agent")
	}
	_, _, a := do("POST", v2+"CreateCacheEntry", entry)
	if !a.OK {
		t.Error("an entry cannot be saved")
	}
	if _, h, _ := do("PUT", a.URL+"?comp=block&blockid=1", bytes.NewReader(layer)); h.Get("X-Ms-Request-Id") == "" {
		t.Error("BuildKit would crash")
	}
	if _, _, a := do("POST", v2+"FinalizeCacheEntryUpload", entry); !a.OK {
		t.Error("an entry was not saved")
	}

	v1 := v.forwarder.URL + cacheV1
	if status, _, _ := do("GET", v1+"cache?keys=k&version=v", nil); status != http.StatusNoContent {
		t.Error("found something without an agent")
	}
	_, _, a = do("POST", v1+"caches", entry)
	if a.CacheID == 0 {
		t.Error("an entry cannot be saved")
	}
	upload := fmt.Sprint(v1, "caches/", a.CacheID)
	do("PATCH", upload, bytes.NewReader(layer))
	do("POST", upload, strings.NewReader("{}"))

	var out strings.Builder
	if err := Hook(t.Context(), "completed", v.statePath(), &out); err != nil || !strings.Contains(out.String(), "could not save all of its cache") {
		t.Errorf("the job's log says %q, %v", out.String(), err)
	}
}

// Other clients, such as sccache, speak Protobuf.
func TestMissInProtobuf(t *testing.T) {
	v := newVM(t)
	v.agent.Close()
	resp, err := http.Post(v.forwarder.URL+"/"+cacheV2+"GetCacheEntryDownloadURL", "application/protobuf", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/protobuf" || len(body) > 0 {
		t.Errorf("got %s %v %q", resp.Status, resp.Header, body)
	}
}

func TestUpstreamNeedsTheKey(t *testing.T) {
	v := newVM(t)
	for body, want := range map[string]int{
		`{"results_url":"` + testResultsURL + `"}`:   204,
		`{"results_url":"https://results.example/"}`: 400,
		`{}`:                            204,
		`{"results_url":"nonsense"}`:    400,
		`{"results_url":"file:///etc"}`: 400,
		`{"results_url":"` + v.forwarder.URL + `/"}`: 400,
	} {
		for key, status := range map[api.Secret]int{v.forwarder.Key: want, "": 401, "wrong": 401} {
			r, _ := http.NewRequest("POST", v.forwarder.URL+"/_runherd/upstream", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+key.Reveal())
			resp, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != status {
				t.Errorf("%s with key %q: %s, want %d", body, key.Reveal(), resp.Status, status)
			}
		}
	}
}

// Requests that are not for the cache pass in both directions as they come, even
// after they were turned into something other than HTTP, and through a proxy.
func TestForwarderStreams(t *testing.T) {
	github := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := http.NewResponseController(w)
		if r.Header.Get("Upgrade") == "echo" {
			w.Header().Set("Connection", "Upgrade")
			w.Header().Set("Upgrade", "echo")
			w.WriteHeader(http.StatusSwitchingProtocols)
			conn, rw, err := c.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = io.Copy(conn, rw)
			return
		}
		_ = c.EnableFullDuplex()
		if r.URL.RawPath != "/a%2Fb//c" || r.URL.RawQuery != "x=1;y=%zz" || r.Header.Get("X-Forwarded-For") != "" {
			t.Errorf("GitHub was asked for %s with %v", r.RequestURI, r.Header)
		}
		buf := make([]byte, 100)
		for {
			n, err := r.Body.Read(buf)
			_, _ = w.Write(buf[:n])
			_ = c.Flush()
			if err != nil {
				return
			}
		}
	}))
	github.EnableHTTP2 = true
	github.StartTLS()
	defer github.Close()

	proxyTarget := func(host string) string {
		if canonicalHost(strings.Split(host, ":")[0]) == "results-receiver.actions.githubusercontent.com" {
			return github.Listener.Addr().String()
		}
		return host
	}
	var proxied atomic.Bool
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Header.Get("Proxy-Authorization") == "" {
			t.Errorf("the proxy got %s %s", r.Method, r.URL)
			return
		}
		proxied.Store(true)
		to, err := net.Dial("tcp", proxyTarget(r.Host))
		if err != nil {
			t.Error(err)
			return
		}
		from, _, _ := http.NewResponseController(w).Hijack()
		_, _ = io.WriteString(from, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(to, from); to.Close() }()
		_, _ = io.Copy(from, to)
		from.Close()
	}))
	defer proxy.Close()

	for _, via := range []string{"", strings.Replace(proxy.URL, "http://", "http://user:secret@", 1)} {
		f := newForwarder(&url.URL{Scheme: "http", Host: "127.0.0.1:1"}, vmToken, forwarding{URL: "http://self", Key: "key"}, "", slog.New(slog.DiscardHandler))
		var p *api.Proxy
		if via != "" {
			p = &api.Proxy{URL: via}
		}
		if err := f.setAssignment(testServerURL, p); err != nil {
			t.Fatal(err)
		}
		redirectForwarderToTestServer(f, testResultsURL, github)
		if via != "" {
			tr := f.toGitHub.Transport.(*http.Transport)
			resultsDial := tr.DialContext
			baseDial := (&net.Dialer{Timeout: 5 * time.Second}).DialContext
			proxyAddr := proxy.Listener.Addr().String()
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr == proxyAddr {
					return baseDial(ctx, network, addr)
				}
				return resultsDial(ctx, network, addr)
			}
		}
		front := httptest.NewServer(f)
		defer front.Close()
		r, _ := http.NewRequest("POST", front.URL+"/_runherd/upstream", strings.NewReader(`{"results_url":"`+testResultsURL+`","proxy":"`+via+`"}`))
		r.Header.Set("Authorization", "Bearer key")
		if resp, err := http.DefaultClient.Do(r); err != nil || resp.StatusCode != 204 {
			t.Fatal(resp, err)
		}

		body, send := io.Pipe()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		r, _ = http.NewRequestWithContext(ctx, "POST", front.URL, body)
		r.URL.Opaque = "/a%2Fb//c?x=1;y=%zz"
		go fmt.Fprint(send, "one")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		for _, next := range []string{"two", "three", ""} {
			buf := make([]byte, 100)
			n, _ := resp.Body.Read(buf)
			if n == 0 {
				t.Fatal("no answer while the request is still being sent")
			}
			if next == "" {
				send.Close()
			} else {
				fmt.Fprint(send, next)
			}
		}
		resp.Body.Close()

		conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprint(conn, "GET /socket HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		in := bufio.NewReader(conn)
		if resp, err := http.ReadResponse(in, nil); err != nil || resp.StatusCode != 101 {
			t.Fatal(resp, err)
		}
		fmt.Fprintln(conn, "echo")
		if got, err := in.ReadString('\n'); got != "echo\n" {
			t.Errorf("after the upgrade: %q, %v", got, err)
		}
		conn.Close()
	}
	if !proxied.Load() {
		t.Error("the proxy was not used")
	}
}

func TestHostsFile(t *testing.T) {
	old := "127.0.0.1 localhost\r\n10.0.0.9 cache.runherd.internal\n::1 localhost"
	want := "127.0.0.1 localhost\n::1 localhost\n10.213.0.1 cache.runherd.internal\n"
	if got := string(hostsFile([]byte(old), "10.213.0.1")); got != want {
		t.Errorf("got %q", got)
	}
}

func TestGitLabSetupFailureReported(t *testing.T) {
	var attempts atomic.Int32
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/guest/v1/exited" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var report api.RunnerExitedRequest
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil || report.ExitCode == 0 || !strings.Contains(report.Output, "exactly one key") {
			t.Errorf("exit report = %+v, error = %v", report, err)
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer agent.Close()
	h := &Helper{agent: newClient(api.Bootstrap{AgentURL: agent.URL})}
	defer h.agent.HTTP.CloseIdleConnections()
	// An empty assignment is refused before touching the user's SSH files.
	err := h.runGitLab(t.Context(), &api.GitLabAssignment{})
	if err == nil || !strings.Contains(err.Error(), "exactly one key") || attempts.Load() != 2 {
		t.Fatalf("setup error = %v, reports = %d", err, attempts.Load())
	}
}

func TestGitLabProxyFailureReportedFailClosed(t *testing.T) {
	exited := make(chan api.RunnerExitedRequest, 1)
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/guest/v1/hello":
			w.WriteHeader(http.StatusNoContent)
		case "/guest/v1/assignment":
			_ = json.NewEncoder(w).Encode(api.GuestAssignment{
				Proxy:      &api.Proxy{URL: "http://proxy.example:8080\ninjected=1"},
				Assignment: api.Assignment{GitLab: &api.GitLabAssignment{AuthorizedKey: "ssh-ed25519 AAAA test"}},
			})
		case "/guest/v1/exited":
			var report api.RunnerExitedRequest
			_ = json.NewDecoder(r.Body).Decode(&report)
			select {
			case exited <- report:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer agent.Close()
	dir := t.TempDir()
	h := &Helper{
		Boot:      api.Bootstrap{Version: 1, Instance: "i", AgentURL: agent.URL, Token: "tok"},
		RunnerDir: dir,
		StateDir:  filepath.Join(dir, "state"),
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	err := h.Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "set the proxy") {
		t.Fatalf("Helper.Run error = %v, want proxy setup failure", err)
	}
	select {
	case report := <-exited:
		if report.ExitCode == 0 || !strings.Contains(report.Output, "set the proxy") {
			t.Fatalf("unexpected exited report: %+v", report)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected /guest/v1/exited report for GitLab proxy failure")
	}
}

func TestGitLabListeningDoesNotReportFailure(t *testing.T) {
	// Simulate completed SSH setup without modifying any account's SSH files.
	setup := func(context.Context) error { return nil }

	// A transient failure while reporting readiness must not end the VM.
	t.Run("retries transient errors", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var listeningCalls, exitedCalls atomic.Int32
		agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/guest/v1/listening":
				if listeningCalls.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				// Cancel after the handler returns so the client reads the 204 first.
				time.AfterFunc(100*time.Millisecond, cancel)
			case "/guest/v1/exited":
				exitedCalls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
		}))
		defer agent.Close()
		h := &Helper{agent: newClient(api.Bootstrap{AgentURL: agent.URL})}
		defer h.agent.HTTP.CloseIdleConnections()
		err := h.runGitLabWith(ctx, setup)
		if err != nil {
			t.Fatalf("runGitLabWith error = %v", err)
		}
		if listeningCalls.Load() < 2 || exitedCalls.Load() != 0 {
			t.Fatalf("listening=%d exited=%d; want >=2 and 0", listeningCalls.Load(), exitedCalls.Load())
		}
	})

	// Even a permanent listening rejection must not trigger a false /exited report.
	t.Run("permanent error does not post exited", func(t *testing.T) {
		var exitedCalls atomic.Int32
		agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/guest/v1/listening":
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeConflict, Message: "gone"})
			case "/guest/v1/exited":
				exitedCalls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
		}))
		defer agent.Close()
		h := &Helper{agent: newClient(api.Bootstrap{AgentURL: agent.URL})}
		defer h.agent.HTTP.CloseIdleConnections()
		err := h.runGitLabWith(t.Context(), setup)
		if err == nil || exitedCalls.Load() != 0 {
			t.Fatalf("err=%v exited=%d; want error and 0 exited posts", err, exitedCalls.Load())
		}
	})
}

// TestHooks calls both hooks as GitHub's runner does, and with what the helper has
// left for them.
func TestHooks(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "owner/repo")
	t.Setenv("GITHUB_REPOSITORY_ID", "1")
	t.Setenv("GITHUB_EVENT_NAME", "push")
	t.Setenv("GITHUB_REF", "refs/heads/main")
	t.Setenv("GITHUB_EVENT_PATH", "")
	t.Setenv("GITHUB_RUN_ID", "100")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	t.Setenv("GITHUB_JOB", "test")
	t.Setenv("GITHUB_WORKFLOW", "ci")

	v := newVM(t)
	allow, asked := true, 0
	var peak api.JobCompletedRequest
	var started api.JobReport
	v.agent.mux.HandleFunc("POST /guest/v1/job-started", func(w http.ResponseWriter, r *http.Request) {
		if asked++; asked == 1 {
			panic(http.ErrAbortHandler) // as an agent that is being updated
		}
		_ = json.NewDecoder(r.Body).Decode(&started)
		_ = json.NewEncoder(w).Encode(api.JobStartedResponse{Allow: allow, Message: "Not here.", Lines: []string{"Welcome."}})
	})
	v.agent.mux.HandleFunc("POST /guest/v1/job-completed", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&peak)
		_ = json.NewEncoder(w).Encode(api.JobCompletedResponse{Lines: []string{"Goodbye."}})
	})
	v.problem("use the whole disk", errors.New("it is strange"))
	if err := v.saveState(); err != nil {
		t.Fatal(err)
	}
	if _, err := v.writeHooks(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v.StateDir, peakFile), []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v.StateDir, avgCPUFile), []byte("850"), 0o644); err != nil {
		t.Fatal(err)
	}

	hook := func(event string) (string, error) {
		var out bytes.Buffer
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		err := Hook(ctx, event, v.statePath(), &out)
		return out.String(), err
	}
	if got, err := hook("started"); got != "Runherd could not use the whole disk: it is strange\nWelcome.\n" || err != nil {
		t.Errorf("a job starts with %q, %v", got, err)
	}
	if got, err := hook("completed"); got != "Goodbye.\n" || err != nil || peak.PeakMemoryMiB != 1234 || peak.AvgCPUMilli != 850 {
		t.Errorf("a job ends with %q, %v, and reports %+v", got, err, peak)
	}
	allow = false
	if _, err := hook("started"); err == nil || err.Error() != "Not here." {
		t.Errorf("a job that must not run gets the error %v", err)
	}
	for _, tc := range []struct {
		name      string
		eventName string
		ref       string
		event     string
		want      string
	}{
		{
			name:      "push",
			eventName: "push",
			ref:       "refs/heads/main",
			event:     `{"repository": {"default_branch": "main"}}`,
			want:      "",
		},
		{
			name:      "pull_request fork",
			eventName: "pull_request",
			ref:       "refs/pull/1234/merge",
			event:     `{"pull_request": {"head": {"repo": {"full_name": "someone/fork"}}}}`,
			want:      "someone/fork",
		},
		{
			name:      "pull_request deleted fork",
			eventName: "pull_request",
			ref:       "refs/pull/1234/merge",
			event:     `{"pull_request": {"head": {"repo": null, "sha": "0123"}}, "number": 1234}`,
			want:      "unknown", // deleted since
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "event.json")
			if err := os.WriteFile(file, []byte(tc.event), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GITHUB_EVENT_NAME", tc.eventName)
			t.Setenv("GITHUB_REF", tc.ref)
			t.Setenv("GITHUB_EVENT_PATH", file)
			started = api.JobReport{}
			_, _ = hook("started")
			if started.HeadRepository != tc.want {
				t.Errorf("%s comes from %q, not %q", tc.event, started.HeadRepository, tc.want)
			}
		})
	}
	// Without an agent nobody can say whether a job may run, but one that has run is over.
	v.agent.Close()
	if _, err := hook("started"); err == nil {
		t.Error("a job may start without an agent")
	}
	if _, err := hook("completed"); err != nil {
		t.Errorf("a finished job fails: %v", err)
	}
}

// TestRunnerOutput has what the runner says arrive in pieces.
func TestRunnerOutput(t *testing.T) {
	heard := 0
	o := &runnerOutput{listening: func() { heard++ }}
	for _, s := range []string{"Connected to GitHub\n", "Runner connect error. Retrying", "14:00:00Z: Listening", " for", " Jobs\n", "Listening for Jobs\n"} {
		if n, err := o.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatal(n, err)
		}
		if want := strings.Contains(s, "Jobs"); want != (heard == 1) {
			t.Errorf("after %q: heard %d times", s, heard)
		}
	}
	_, _ = o.Write([]byte(strings.Repeat("x", 3000) + "the end"))
	if len(o.last) != 1000 || !strings.HasSuffix(string(o.last), "xthe end") {
		t.Errorf("the last words are %q", o.last)
	}
}

// TestLeftBehind has a job leave a program behind that still has the output.
func TestLeftBehind(t *testing.T) {
	v := newVM(t)
	err := os.WriteFile(filepath.Join(v.RunnerDir, "run.sh"), []byte("#!/bin/sh\nsleep 20 2>/dev/null &\n"), 0o755)
	if err := errors.Join(err, v.saveState()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if code := v.runGitHub(t.Context(), "jit", new(runnerOutput)); code != 0 || time.Since(start) > 15*time.Second {
		t.Errorf("the runner ended with %d after %v", code, time.Since(start))
	}
}

func TestWaitForSSH(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for _, says := range []string{"", "Not allowed at this time\r\n", "SSH-2.0-OpenSSH_9.6\r\n"} { // as while it starts
			if c, err := l.Accept(); err == nil {
				_, _ = io.WriteString(c, says)
				c.Close()
			}
		}
	}()
	if err := waitForSSH(t.Context(), l.Addr().String()); err != nil {
		t.Error(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := waitForSSH(ctx, "127.0.0.1:1"); err == nil {
		t.Error("nobody listens, and yet there is a server")
	}
}

func TestHelperRunWiresForwarderAssignment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell script runner")
	}
	for _, name := range proxyVarNames {
		t.Setenv(name, "")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	newRunner(t, dir)
	agent := newFakeAgent(t)
	var exited api.RunnerExitedRequest
	for route, answer := range map[string]any{
		"POST /guest/v1/hello":     nil,
		"POST /guest/v1/listening": nil,
		"GET /guest/v1/assignment": api.GuestAssignment{
			Assignment: api.Assignment{GitHub: &api.GitHubAssignment{
				JITConfig: "jit",
				ServerURL: testServerURL,
			}},
			Proxy: &api.Proxy{URL: "http://proxy.lan:3128"},
		},
		"POST /guest/v1/job-started":   api.JobStartedResponse{Allow: true},
		"POST /guest/v1/job-completed": api.JobCompletedResponse{},
		"POST /guest/v1/exited":        nil,
	} {
		agent.mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/guest/v1/exited" {
				_ = json.NewDecoder(r.Body).Decode(&exited)
			}
			if answer == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_ = json.NewEncoder(w).Encode(answer)
		})
	}
	script := `#!/bin/sh
set -eu
echo "2026-12-30 14:00:00Z: Listening for Jobs"
echo "hook_started=$ACTIONS_RUNNER_HOOK_JOB_STARTED"
echo "hook_completed=$ACTIONS_RUNNER_HOOK_JOB_COMPLETED"
echo "proxy=$https_proxy"
echo "allowed=$(ACTIONS_RESULTS_URL=` + testResultsURL + ` externals/node24/bin/node -p 'process.env.RUNHERD_URL || "none"')"
echo "denied=$(ACTIONS_RESULTS_URL=https://evil.example/ externals/node24/bin/node -p 'process.env.RUNHERD_URL || "none"')"
`
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h := &Helper{
		Boot:      api.Bootstrap{Version: 1, Instance: "i", AgentURL: agent.URL, Token: vmToken},
		RunnerDir: dir,
		StateDir:  filepath.Join(dir, "state"),
		Log:       slog.New(slog.NewTextHandler(t.Output(), nil)),
	}
	if err := h.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if exited.ExitCode != 0 {
		t.Fatalf("exited = %+v", exited)
	}
	if !strings.Contains(exited.Output, "proxy=http://proxy.lan:3128") {
		t.Errorf("proxy env missing: %q", exited.Output)
	}
	if !strings.Contains(exited.Output, "allowed=http://127.0.0.1:") {
		t.Errorf("allowed results URL was not redirected: %q", exited.Output)
	}
	if !strings.Contains(exited.Output, "denied=none") {
		t.Errorf("untrusted results URL was redirected: %q", exited.Output)
	}
	if strings.Contains(exited.Output, "Runherd could not") {
		t.Errorf("unexpected helper problem in job output: %q", exited.Output)
	}
	hookBody, err := os.ReadFile(filepath.Join(h.StateDir, "started.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(hookBody), filepath.Join(dir, "externals")) {
		t.Errorf("started hook references externals: %s", hookBody)
	}
}
