package guest

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

// GitHub's runner starts JavaScript actions with a node of its own and tells
// them where GitHub's cache is. There is no setting for another cache, so this
// program takes the place of that node: it changes the two addresses and then
// becomes the real one.

// nodeName is what the real node is called next to the launcher.
const nodeName = "node-original"

// forwarding tells launchers where the forwarder is. The file lies among the
// runner's own programs, because those are all a job container sees of the VM.
type forwarding struct {
	URL string `json:"url"`
	// Key proves that a caller belongs to the job. Without protection by the
	// host, other machines can reach the forwarder too.
	Key api.Secret `json:"key"`
	// Direct lists hosts that must not be reached through a proxy.
	Direct []string `json:"direct"`
}

const forwardingFile = "runherd.json"

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// IsLauncher reports whether the program at path was started in place of node.
func IsLauncher(path string) bool { return strings.EqualFold(filepath.Base(path), exe("node")) }

// Launch runs the real node next to self with args and returns its exit code.
// On Unix it only returns when that fails.
func Launch(self string, args []string) (int, error) {
	dir := filepath.Dir(self)
	if os.Getenv("ACTIONS_RESULTS_URL")+os.Getenv("ACTIONS_CACHE_URL") != "" {
		if err := redirect(filepath.Join(dir, "..", "..", forwardingFile)); err != nil {
			fmt.Fprintln(os.Stderr, "Runherd's cache is not available, GitHub's own is used instead:", err)
		}
	}
	return become(filepath.Join(dir, exe(nodeName)), args)
}

// redirect points this process and what it starts at the forwarder. It changes
// nothing if anything goes wrong.
func redirect(file string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var f forwarding
	if err := json.Unmarshal(b, &f); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if os.Getenv("RUNHERD_URL") == f.URL {
		return nil // started by an action, which has been through this
	}
	results := os.Getenv("ACTIONS_RESULTS_URL")
	up := Upstream{ResultsURL: results}
	if results != "" {
		r, err := http.NewRequest(http.MethodGet, results, nil)
		if err != nil {
			return err
		}
		proxy, err := http.ProxyFromEnvironment(r)
		if err != nil { // the error would show a password
			return errors.New("the proxy in the environment is not a web address")
		}
		if proxy != nil {
			up.Proxy = api.Secret(proxy.String())
		}
	}
	// This also shows whether the forwarder can be reached from here.
	forwarder := &httpjson.Client{
		HTTP: &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}},
		Base: f.URL, Token: f.Key,
	}
	if _, err := forwarder.Do(context.Background(), http.MethodPost, "/_runherd/upstream", up, nil); err != nil {
		return err
	}

	os.Setenv("RUNHERD_URL", f.URL)
	os.Setenv("ACTIONS_CACHE_URL", f.URL+"/")
	if results != "" {
		os.Setenv("ACTIONS_RESULTS_URL", f.URL+"/")
	}
	if cmp.Or(os.Getenv("http_proxy"), os.Getenv("HTTP_PROXY"), os.Getenv("https_proxy"), os.Getenv("HTTPS_PROXY"), os.Getenv("all_proxy"), os.Getenv("ALL_PROXY")) != "" {
		direct := mergeNoProxy(os.Getenv("no_proxy"), os.Getenv("NO_PROXY"), strings.Join(f.Direct, ","))
		os.Setenv("no_proxy", direct)
		os.Setenv("NO_PROXY", direct)
	}
	return nil
}

// installLauncher puts this program in the place of every node that GitHub's
// runner brings along, and returns a separate path outside externals/ for
// runner hooks (or "" to keep the helper's own executable path). It may be
// repeated, and whenever it is interrupted, node works.
func (h *Helper) installLauncher(f forwarding) (string, error) {
	externals := filepath.Join(h.RunnerDir, "externals")
	nodes, err := filepath.Glob(filepath.Join(externals, "node*", "bin", exe("node")))
	if err != nil || len(nodes) == 0 {
		return "", err
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(f)
	if err != nil {
		return "", err
	}
	if err := replaceFile(filepath.Join(externals, forwardingFile), b, 0o644); err != nil {
		return "", err
	}
	// Every launcher is a link to this one copy inside externals/, which is all
	// job containers mount. Never use this copy for hooks.
	program := filepath.Join(externals, exe("runherd-guest"))
	if err := copyProgram(self, program); err != nil {
		return "", err
	}
	for _, node := range nodes {
		original := filepath.Join(filepath.Dir(node), exe(nodeName))
		if _, err := os.Lstat(original); errors.Is(err, fs.ErrNotExist) {
			if err := os.Link(node, original); err != nil {
				return "", err
			}
		}
		if err := replaceLink(program, node); err != nil {
			return "", err
		}
	}
	if h.account == nil || h.StateDir == "" {
		return "", nil
	}
	return h.installHookProgram(self)
}

// installHookProgram copies self into a dedicated directory under StateDir so
// job hooks never execute the copy stored inside the container-writable
// externals/ directory.
func (h *Helper) installHookProgram(self string) (string, error) {
	hookDir := filepath.Join(h.StateDir, "bin")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		return "", err
	}
	info, err := os.Lstat(hookDir)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("%s is not a regular directory", hookDir)
	}
	if err := os.Chmod(hookDir, 0o755); err != nil {
		return "", err
	}
	hookProgram := filepath.Join(hookDir, exe("runherd-guest"))
	if err := copyProgram(self, hookProgram); err != nil {
		return "", err
	}
	return hookProgram, nil
}

// replaceLink atomically replaces path with a new hard link to target without
// clobbering unrelated sibling files or leaving temp links behind on error.
func replaceLink(target, path string) error {
	dir, base := filepath.Dir(path), filepath.Base(path)
	var tmp string
	for {
		tmp = filepath.Join(dir, "."+base+".tmp-"+rand.Text())
		err := os.Link(target, tmp)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// replaceFile writes a file in such a way that nobody ever sees half of it.
func replaceFile(path string, data []byte, mode fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	remove := true
	defer func() {
		if remove {
			_ = os.Remove(tmp)
		}
	}()
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	// Not left to the umask or CreateTemp's 0600: other users have to read these files.
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	remove = false
	return nil
}

func copyProgram(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(to), "."+filepath.Base(to)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	remove := true
	defer func() {
		if remove {
			_ = os.Remove(tmp)
		}
	}()
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp, to); err != nil {
		return err
	}
	remove = false
	return nil
}
