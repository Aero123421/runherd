package guest

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

const (
	blockSize = 8 << 20

	// defaultWorkDir matches cmd/runherd-guest's Linux default runner directory.
	defaultWorkDir = "/opt/runherd/runner/_work"
	// containerWorkDir is where GitHub's runner mounts _work inside job containers.
	containerWorkDir = "/__w"

	lookupOnlyHeader = "X-Runherd-Lookup-Only"

	resolveBeneathNoSymlinks = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS
)

type pathLock struct {
	mu   sync.Mutex
	refs int
}

type volumes struct {
	mu        sync.Mutex
	pathLocks map[string]*pathLock
	workDir   string   // trusted runner _work directory on the host
	account   *account // job user for mkfs.erofs, or nil when not configured

	agent     *httpjson.Client
	log       *slog.Logger
	dir       string // on the VM's own disk, for what is written on top of volumes
	sysBlock  string // where the kernel describes disks
	dev       string // where it has the disks themselves
	mkfsErofs string // resolved absolute path to mkfs.erofs
	unusable  error  // why volumes do not work in this VM
	count     atomic.Int64
}

func probeVolumeSyscalls() error {
	rootFD, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open /: %w", err)
	}
	fd, err := unix.Openat2(rootFD, ".", &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlinks,
	})
	_ = unix.Close(rootFD)
	if err == nil {
		_ = unix.Close(fd)
	} else if errors.Is(err, unix.ENOSYS) {
		return errors.New("the kernel lacks openat2")
	}
	if _, err := unix.OpenTree(-1, "", 0); errors.Is(err, unix.ENOSYS) {
		return errors.New("the kernel lacks open_tree")
	}
	if err := unix.MoveMount(-1, "", -1, "", 0); errors.Is(err, unix.ENOSYS) {
		return errors.New("the kernel lacks move_mount")
	}
	if _, err := unix.PidfdOpen(-1, 0); errors.Is(err, unix.ENOSYS) {
		return errors.New("the kernel lacks pidfd_open")
	}
	return nil
}

func newVolumes(agent string, token api.Secret, log *slog.Logger) *volumes {
	transport := agentTransport()
	// Before it answers, the agent may have to fetch a volume from another machine.
	transport.ResponseHeaderTimeout = 10 * time.Minute
	v := &volumes{
		agent:     &httpjson.Client{HTTP: &http.Client{Transport: transport}, Base: agent, Token: token},
		log:       log,
		dir:       "/var/lib/runherd/volumes",
		workDir:   defaultWorkDir,
		sysBlock:  "/sys/block",
		dev:       "/dev",
		pathLocks: make(map[string]*pathLock),
	}
	mkfsPath, mkfsOK := systemBinaryPath("mkfs.erofs")
	switch {
	case os.Geteuid() != 0:
		v.unusable = errors.New("the guest helper does not run as root")
	case !mkfsOK:
		v.unusable = errors.New("the image lacks mkfs.erofs in standard system directories (package erofs-utils)")
	case !hasFilesystem("erofs"), !hasFilesystem("overlay"):
		v.unusable = errors.New("the kernel lacks EROFS or overlayfs")
	default:
		v.mkfsErofs = mkfsPath
		if err := probeVolumeSyscalls(); err != nil {
			v.unusable = err
		}
	}
	return v
}

// hasFilesystem reports whether the kernel can mount this kind of file system. It
// loads the module by itself when that happens for the first time.
func hasFilesystem(kind string) bool {
	if b, _ := os.ReadFile("/proc/filesystems"); bytes.Contains(b, []byte("\t"+kind+"\n")) {
		return true
	}
	var u unix.Utsname
	if unix.Uname(&u) != nil {
		return false
	}
	b, _ := os.ReadFile("/lib/modules/" + unix.ByteSliceToString(u.Release[:]) + "/modules.dep")
	return bytes.Contains(b, []byte("/"+kind+".ko"))
}

func (v *volumes) setWorkDir(dir string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.workDir = dir
}

func (v *volumes) setAccount(a *account) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.account = a
}

func (v *volumes) jobAccount() *account {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.account
}

func (v *volumes) trustedWorkDir() (string, error) {
	v.mu.Lock()
	dir := v.workDir
	v.mu.Unlock()
	if dir == "" || !filepath.IsAbs(dir) {
		return "", httpjson.Errorf(api.CodeUnsupported, "volumes have no trusted workspace")
	}
	return filepath.Clean(dir), nil
}

func (v *volumes) lockPath(key string) func() {
	v.mu.Lock()
	if v.pathLocks == nil {
		v.pathLocks = make(map[string]*pathLock)
	}
	l := v.pathLocks[key]
	if l == nil {
		l = &pathLock{}
		v.pathLocks[key] = l
	}
	l.refs++
	v.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		v.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(v.pathLocks, key)
		}
		v.mu.Unlock()
	}
}

// volumeTarget is a validated request path strictly inside a trusted workspace.
type volumeTarget struct {
	container bool
	workDir   string // cleaned trusted host _work directory
	wsRel     string // workspace path relative to workDir (e.g. "repo/repo")
	fullRel   string // target path relative to workDir (e.g. "repo/repo/node_modules")
}

// resolveRequest validates q purely in memory without touching the filesystem or
// /proc.
func (v *volumes) resolveRequest(q VolumeRequest) (volumeTarget, error) {
	if q.Workspace == "" || !filepath.IsAbs(q.Workspace) {
		return volumeTarget{}, httpjson.Errorf(api.CodeBadRequest, "workspace has to be an absolute path")
	}
	if strings.ContainsRune(q.Workspace, 0) || strings.ContainsRune(q.Path, 0) {
		return volumeTarget{}, httpjson.Errorf(api.CodeBadRequest, "invalid path")
	}
	for _, seg := range strings.Split(q.Workspace, "/") {
		if seg == ".." {
			return volumeTarget{}, httpjson.Errorf(api.CodeUnsupported, "%s is outside the workspace", q.Path)
		}
	}
	workDir, err := v.trustedWorkDir()
	if err != nil {
		return volumeTarget{}, err
	}
	cleanWS := filepath.Clean(q.Workspace)
	rawPath := q.Path
	if !filepath.IsAbs(rawPath) {
		rawPath = filepath.Join(cleanWS, rawPath)
	}
	cleanPath := filepath.Clean(rawPath)

	if wsRest, isContainer := below(containerWorkDir, cleanWS); isContainer {
		wsRel, ok := cleanWorkspaceRel(wsRest)
		if !ok {
			return volumeTarget{}, httpjson.Errorf(api.CodeUnsupported, "%s is outside the workspace", q.Path)
		}
		rel, inside := below(cleanWS, cleanPath)
		if !inside || rel == "" {
			if _, inWork := below(containerWorkDir, cleanPath); !inWork {
				return volumeTarget{}, httpjson.Errorf(api.CodeUnsupported, "%s only exists inside the job container", q.Path)
			}
			return volumeTarget{}, httpjson.Errorf(api.CodeUnsupported, "%s is outside the workspace", q.Path)
		}
		rel = strings.TrimPrefix(rel, "/")
		return volumeTarget{container: true, workDir: workDir, wsRel: wsRel, fullRel: wsRel + "/" + rel}, nil
	}

	wsRest, inside := below(workDir, cleanWS)
	if !inside {
		return volumeTarget{}, httpjson.Errorf(api.CodeUnsupported, "%s is outside the workspace", q.Path)
	}
	wsRel, ok := cleanWorkspaceRel(wsRest)
	if !ok {
		return volumeTarget{}, httpjson.Errorf(api.CodeUnsupported, "%s is outside the workspace", q.Path)
	}
	rel, inside := below(cleanWS, cleanPath)
	if !inside || rel == "" {
		return volumeTarget{}, httpjson.Errorf(api.CodeUnsupported, "%s is outside the workspace", q.Path)
	}
	rel = strings.TrimPrefix(rel, "/")
	return volumeTarget{container: false, workDir: workDir, wsRel: wsRel, fullRel: wsRel + "/" + rel}, nil
}

func cleanWorkspaceRel(rest string) (string, bool) {
	rest = strings.TrimPrefix(rest, "/")
	if rest == "" {
		return "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		return "", false
	}
	switch parts[0] {
	case "_actions", "_temp", "_tool", "_PipelineMapping", "_update":
		return "", false
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", false
		}
	}
	return rest, true
}

func openTrustedWorkDir(workDir string) (int, string, error) {
	fd, err := unix.Open(workDir, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", classifyOpenErr(err, workDir)
	}
	realPath, err := fdPath(fd)
	if err != nil {
		_ = unix.Close(fd)
		return -1, "", err
	}
	return fd, realPath, nil
}

func fdPath(fd int) (string, error) {
	p, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(p, " (deleted)") {
		return "", httpjson.Errorf(api.CodeUnsupported, "the target directory was removed")
	}
	return p, nil
}

func openDirBeneath(dirfd int, rel string, flags int) (int, error) {
	return unix.Openat2(dirfd, rel, &unix.OpenHow{
		Flags:   uint64(flags | unix.O_DIRECTORY | unix.O_CLOEXEC),
		Resolve: resolveBeneathNoSymlinks,
	})
}

func classifyOpenErr(err error, displayPath string) error {
	switch {
	case errors.Is(err, unix.ELOOP):
		return httpjson.Errorf(api.CodeUnsupported, "%s contains a symlink", displayPath)
	case errors.Is(err, unix.EXDEV):
		return httpjson.Errorf(api.CodeUnsupported, "%s is outside the workspace", displayPath)
	case errors.Is(err, unix.ENOTDIR):
		return httpjson.Errorf(api.CodeUnsupported, "%s is not a directory", displayPath)
	}
	return err
}

func dupCloexec(fd int) (int, error) {
	return unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
}

// verifyTarget opens the trusted host _work directory without following a
// symlink at the final component and, for container workspaces, verifies that a
// container namespace actually shares that exact _work mount at /__w.
func (v *volumes) verifyTarget(t volumeTarget, displayPath string) (int, string, error) {
	workFD, realWorkDir, err := openTrustedWorkDir(t.workDir)
	if err != nil {
		return -1, "", err
	}
	if !t.container {
		return workFD, realWorkDir, nil
	}
	here, err := readMounts("self")
	if err != nil {
		_ = unix.Close(workFD)
		return -1, "", err
	}
	hostWork, ok := here.at(realWorkDir)
	if !ok {
		_ = unix.Close(workFD)
		return -1, "", httpjson.Errorf(api.CodeUnsupported, "%s only exists inside the job container", displayPath)
	}
	expectedWS := place{dev: hostWork.dev, path: filepath.Join(hostWork.path, t.wsRel)}
	containerWS := filepath.Join(containerWorkDir, t.wsRel)
	others, err := otherNamespaces()
	defer closeNamespaces(others)
	if err != nil {
		_ = unix.Close(workFD)
		return -1, "", err
	}
	for _, o := range others {
		if !o.mounts.has(containerWorkDir) {
			continue
		}
		cw, ok1 := o.mounts.at(containerWorkDir)
		cws, ok2 := o.mounts.at(containerWS)
		if ok1 && ok2 && cw == hostWork && cws == expectedWS {
			return workFD, realWorkDir, nil
		}
	}
	_ = unix.Close(workFD)
	return -1, "", httpjson.Errorf(api.CodeUnsupported, "%s only exists inside the job container", displayPath)
}

func (v *volumes) restore(ctx context.Context, token api.Secret, q VolumeRequest) (RestoreResponse, error) {
	if v.unusable != nil {
		return RestoreResponse{}, httpjson.Errorf(api.CodeUnsupported, "volumes do not work in this VM: %v", v.unusable)
	}
	if !validBearerToken(token) {
		return RestoreResponse{}, httpjson.Errorf(api.CodeUnauthorized, "a bearer token is required")
	}
	target, err := v.resolveRequest(q)
	if err != nil {
		return RestoreResponse{}, err
	}
	if q.LookupOnly {
		a, err := v.callWithHeader(ctx, "GetCacheEntryDownloadURL", token, cacheCall{Key: q.Key, RestoreKeys: q.RestoreKeys, Version: q.Version}, lookupOnlyHeader, "1")
		return RestoreResponse{Hit: a.OK, MatchedKey: cmp.Or(a.MatchedKey, a.MatchedKey2), Scope: a.Scope}, err
	}
	if err := v.checkVolumeAccess(ctx, token); err != nil {
		return RestoreResponse{}, err
	}
	workFD, realWorkDir, err := v.verifyTarget(target, q.Path)
	if err != nil {
		return RestoreResponse{}, err
	}
	defer unix.Close(workFD)

	unlock := v.lockPath(filepath.Join(realWorkDir, target.fullRel))
	defer unlock()

	if err := mustBeEmptyAt(workFD, target.fullRel, q.Path); err != nil {
		return RestoreResponse{}, err
	}
	var a api.AttachResponse
	if _, err := v.agent.Do(ctx, http.MethodPost, "/guest/v1/attach", api.AttachRequest{
		RuntimeToken: token, Key: q.Key, RestoreKeys: q.RestoreKeys, Version: q.Version,
	}, &a); err != nil || !a.Hit {
		return RestoreResponse{}, err
	}
	disk, err := v.waitForDisk(ctx, a.Serial)
	if err != nil {
		return RestoreResponse{}, err
	}
	if err := v.mountAt(disk, workFD, realWorkDir, target.fullRel, q.Path); err != nil {
		return RestoreResponse{}, err
	}
	return RestoreResponse{Hit: true, MatchedKey: a.MatchedKey, Size: a.Size}, nil
}

func mustBeEmptyAt(workFD int, rel, displayPath string) error {
	fd, err := openDirBeneath(workFD, rel, unix.O_RDONLY)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return classifyOpenErr(err, displayPath)
	}
	defer unix.Close(fd)
	return isEmptyFD(fd, displayPath)
}

func isEmptyFD(fd int, displayPath string) error {
	dup, err := dupCloexec(fd)
	if err != nil {
		return err
	}
	if _, err := unix.Seek(dup, 0, io.SeekStart); err != nil {
		_ = unix.Close(dup)
		return err
	}
	f := os.NewFile(uintptr(dup), displayPath)
	defer f.Close()
	names, err := f.Readdirnames(1)
	switch {
	case err == nil && len(names) > 0:
		return httpjson.Errorf(api.CodeUnsupported, "%s exists and is not empty", displayPath)
	case errors.Is(err, io.EOF):
		return nil
	default:
		return err
	}
}

func (v *volumes) waitForDisk(ctx context.Context, serial string) (string, error) {
	if serial == "" || strings.ContainsAny(serial, "/\x00") || strings.Contains(serial, "..") {
		return "", fmt.Errorf("invalid disk serial %q", serial)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	timer := time.NewTimer(2 * time.Millisecond)
	defer timer.Stop()
	for {
		files, err := filepath.Glob(filepath.Join(v.sysBlock, "*", "serial"))
		if err != nil {
			return "", err
		}
		for _, file := range files {
			b, _ := os.ReadFile(file)
			if strings.TrimSpace(string(b)) != serial {
				continue
			}
			// The kernel lists a disk a moment before anyone can open it.
			disk := filepath.Join(v.dev, filepath.Base(filepath.Dir(file)))
			if f, err := os.Open(disk); err == nil {
				f.Close()
				return disk, nil
			}
		}
		timer.Reset(2 * time.Millisecond)
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the disk %s with the volume did not appear", serial)
		case <-timer.C:
		}
	}
}

// mountAt makes the volume on a disk appear at rel beneath workFD, here and in
// all containers that see that path.
func (v *volumes) mountAt(disk string, workFD int, realWorkDir, rel, displayPath string) (err error) {
	if err := os.MkdirAll(v.dir, 0o700); err != nil {
		return err
	}
	dir := filepath.Join(v.dir, strconv.FormatInt(v.count.Add(1), 10))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	image, upper, work := filepath.Join(dir, "image"), filepath.Join(dir, "upper"), filepath.Join(dir, "work")
	for _, d := range []string{image, upper, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			_ = os.RemoveAll(dir)
			return err
		}
	}
	erofsMounted := false
	defer func() {
		if err == nil {
			return
		}
		if erofsMounted {
			if uerr := unix.Unmount(image, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW); uerr != nil && !errors.Is(uerr, unix.EINVAL) && !errors.Is(uerr, unix.ENOENT) {
				err = errors.Join(err, fmt.Errorf("unmount the volume image: %w", uerr))
				return
			}
		}
		_ = os.RemoveAll(dir)
	}()
	if err := unix.Mount(disk, image, "erofs", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV, ""); err != nil {
		return fmt.Errorf("mount the volume: %w", err)
	}
	erofsMounted = true

	// Of the directory itself, an overlay shows what the upper layer has.
	if err := copyDirMeta(image, upper); err != nil {
		return fmt.Errorf("prepare the volume: %w", err)
	}

	// Only create the target directories after the EROFS image mounts cleanly, so
	// a broken image leaves nothing behind.
	targetFD, created, err := ensureDirAt(workFD, rel, displayPath)
	if err != nil {
		return err
	}
	defer closeCreatedDirs(created)
	defer func() {
		if err != nil {
			rollbackCreatedDirs(created)
		}
	}()
	defer unix.Close(targetFD)

	// Re-check emptiness now that the slow disk fetch is complete.
	if err := isEmptyFD(targetFD, displayPath); err != nil {
		return err
	}
	targetPath, err := fdPath(targetFD)
	if err != nil {
		return err
	}
	if _, inside := below(realWorkDir, targetPath); !inside {
		return httpjson.Errorf(api.CodeUnsupported, "%s is outside the workspace", displayPath)
	}
	here, err := readMounts("self")
	if err != nil {
		return err
	}
	if here.has(targetPath) {
		return httpjson.Errorf(api.CodeUnsupported, "%s already has a mount", displayPath)
	}
	covered, ok := here.at(targetPath)
	if !ok {
		return fmt.Errorf("find the file system of %s", targetPath)
	}
	var preSt unix.Stat_t
	if err := unix.Fstat(targetFD, &preSt); err != nil {
		return err
	}
	// redirect_dir allows directories to be renamed, index keeps files with several
	// names one file when they change, metacopy lets chmod and chown work without
	// copying the files, and volatile saves writing to disk at once what does not
	// outlive this VM anyway.
	options := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,redirect_dir=on,index=on,metacopy=on,volatile", image, upper, work)
	targetMount := "/proc/self/fd/" + strconv.Itoa(targetFD)
	if err := unix.Mount("overlay", targetMount, "overlay", unix.MS_NOSUID|unix.MS_NODEV, options); err != nil {
		return fmt.Errorf("mount the writable layer of the volume: %w", err)
	}
	defer func() {
		if err != nil {
			if uerr := unix.Unmount(targetPath, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW); uerr != nil && !errors.Is(uerr, unix.EINVAL) && !errors.Is(uerr, unix.ENOENT) {
				err = errors.Join(err, fmt.Errorf("unmount the volume overlay: %w", uerr))
			}
		}
	}()

	overlayFD, err := openDirBeneath(workFD, rel, unix.O_PATH)
	if err != nil {
		return classifyOpenErr(err, displayPath)
	}
	defer unix.Close(overlayFD)
	var postSt unix.Stat_t
	if err := unix.Fstat(overlayFD, &postSt); err != nil {
		return err
	}
	var fsInfo unix.Statfs_t
	if err := unix.Fstatfs(overlayFD, &fsInfo); err != nil {
		return err
	}
	if postSt.Dev == preSt.Dev || fsInfo.Type != unix.OVERLAYFS_SUPER_MAGIC {
		return httpjson.Errorf(api.CodeUnsupported, "%s changed while mounting", displayPath)
	}

	others, err := otherNamespaces()
	defer closeNamespaces(others)
	if err != nil {
		return err
	}
	return propagateMounts(others, covered, func(o namespace, inside string) error {
		return showMountFD(overlayFD, o, inside)
	}, unshowMount)
}

func copyDirMeta(src, dst string) error {
	srcFD, err := unix.Open(src, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(srcFD)
	dstFD, err := unix.Open(dst, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dstFD)
	var st unix.Stat_t
	if err := unix.Fstat(srcFD, &st); err != nil {
		return err
	}
	if err := errors.Join(unix.Fchown(dstFD, int(st.Uid), int(st.Gid)), unix.Fchmod(dstFD, st.Mode&0o7777)); err != nil {
		return err
	}
	return unix.UtimesNanoAt(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(dstFD), []unix.Timespec{st.Atim, st.Mtim}, 0)
}

type createdDir struct {
	parentFD int
	name     string
}

func rollbackCreatedDirs(created []createdDir) {
	for i := len(created) - 1; i >= 0; i-- {
		_ = unix.Unlinkat(created[i].parentFD, created[i].name, unix.AT_REMOVEDIR)
	}
}

func closeCreatedDirs(created []createdDir) {
	for _, c := range created {
		_ = unix.Close(c.parentFD)
	}
}

// ensureDirAt opens or creates rel beneath rootFD without following symlinks.
// Newly created directories inherit the owner of their parent and are returned
// so the caller can remove them in reverse order if a later step fails.
// Concurrent creation (EEXIST) is retried safely.
func ensureDirAt(rootFD int, rel, displayPath string) (int, []createdDir, error) {
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return -1, nil, httpjson.Errorf(api.CodeUnsupported, "%s is outside the workspace", displayPath)
		}
	}
	curFD, err := dupCloexec(rootFD)
	if err != nil {
		return -1, nil, err
	}
	var created []createdDir
	fail := func(e error) (int, []createdDir, error) {
		_ = unix.Close(curFD)
		rollbackCreatedDirs(created)
		closeCreatedDirs(created)
		return -1, nil, e
	}
	for _, part := range parts {
		nextFD := -1
		for range 4 {
			fd, err := openDirBeneath(curFD, part, unix.O_RDONLY)
			if err == nil {
				nextFD = fd
				break
			}
			if !errors.Is(err, unix.ENOENT) {
				return fail(classifyOpenErr(err, displayPath))
			}
			var st unix.Stat_t
			if err := unix.Fstat(curFD, &st); err != nil {
				return fail(err)
			}
			if err := unix.Mkdirat(curFD, part, 0o755); err != nil {
				if errors.Is(err, unix.EEXIST) {
					continue
				}
				return fail(err)
			}
			fd, err = openDirBeneath(curFD, part, unix.O_RDONLY)
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			if err != nil {
				_ = unix.Unlinkat(curFD, part, unix.AT_REMOVEDIR)
				return fail(classifyOpenErr(err, displayPath))
			}
			if err := unix.Fchown(fd, int(st.Uid), int(st.Gid)); err != nil {
				_ = unix.Close(fd)
				_ = unix.Unlinkat(curFD, part, unix.AT_REMOVEDIR)
				return fail(err)
			}
			parentDup, err := dupCloexec(curFD)
			if err != nil {
				_ = unix.Close(fd)
				_ = unix.Unlinkat(curFD, part, unix.AT_REMOVEDIR)
				return fail(err)
			}
			created = append(created, createdDir{parentFD: parentDup, name: part})
			nextFD = fd
			break
		}
		if nextFD < 0 {
			return fail(fmt.Errorf("could not create %s", displayPath))
		}
		_ = unix.Close(curFD)
		curFD = nextFD
	}
	return curFD, created, nil
}

func (v *volumes) save(ctx context.Context, token api.Secret, q VolumeRequest) (SaveResponse, error) {
	if v.unusable != nil {
		return SaveResponse{}, httpjson.Errorf(api.CodeUnsupported, "volumes do not work in this VM: %v", v.unusable)
	}
	if !validBearerToken(token) {
		return SaveResponse{}, httpjson.Errorf(api.CodeUnauthorized, "a bearer token is required")
	}
	target, err := v.resolveRequest(q)
	if err != nil {
		return SaveResponse{}, err
	}
	if err := v.checkVolumeAccess(ctx, token); err != nil {
		return SaveResponse{}, err
	}
	workFD, realWorkDir, err := v.verifyTarget(target, q.Path)
	if err != nil {
		return SaveResponse{}, err
	}
	defer unix.Close(workFD)

	dirFD, err := openDirBeneath(workFD, target.fullRel, unix.O_RDONLY)
	if err != nil {
		return SaveResponse{}, classifyOpenErr(err, q.Path)
	}
	dirFile := os.NewFile(uintptr(dirFD), q.Path)
	defer dirFile.Close()

	resolved, err := fdPath(dirFD)
	if err != nil {
		return SaveResponse{}, err
	}
	if _, inside := below(realWorkDir, resolved); !inside {
		return SaveResponse{}, httpjson.Errorf(api.CodeUnsupported, "%s is outside the workspace", q.Path)
	}
	info, err := dirFile.Stat()
	if err != nil {
		return SaveResponse{}, err
	}
	if !info.IsDir() {
		return SaveResponse{}, httpjson.Errorf(api.CodeUnsupported, "%s is not a directory", q.Path)
	}
	a, err := v.call(ctx, "CreateCacheEntry", token, cacheCall{Key: q.Key, Version: q.Version})
	if err != nil {
		return SaveResponse{}, err
	}
	if !a.OK {
		return SaveResponse{AlreadyExists: a.conflict, Message: cmp.Or(a.Message, "there is a volume with this key already")}, nil
	}

	if err := os.MkdirAll(v.dir, 0o700); err != nil {
		return SaveResponse{}, err
	}
	image, err := os.CreateTemp(v.dir, "save-")
	if err != nil {
		return SaveResponse{}, err
	}
	defer os.Remove(image.Name())
	defer image.Close()
	// LZ4 is unpacked faster than disks deliver, and blocks of 64 KiB suit small and
	// large files alike. Extended attributes stay out, because overlayfs would act on
	// some of them. Passing /proc/self/fd/3/. keeps mkfs.erofs pinned to the
	// validated directory inode without re-resolving path components.
	mkfs := v.mkfsErofs
	if mkfs == "" {
		var ok bool
		if mkfs, ok = systemBinaryPath("mkfs.erofs"); !ok {
			return SaveResponse{}, errors.New("mkfs.erofs not found in standard system directories")
		}
	}
	cmd, err := v.prepareMkfsCmd(ctx, mkfs, dirFile, image)
	if err != nil {
		return SaveResponse{}, err
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return SaveResponse{}, fmt.Errorf("mkfs.erofs: %w: %s", err, bytes.TrimSpace(out[max(0, len(out)-500):]))
	}
	if info, err = image.Stat(); err != nil {
		return SaveResponse{}, err
	}
	if err := v.upload(ctx, cmp.Or(a.UploadURL, a.UploadURL2), image, info.Size()); err != nil {
		return SaveResponse{}, fmt.Errorf("store the volume: %w", err)
	}
	a, err = v.call(ctx, "FinalizeCacheEntryUpload", token, cacheCall{Key: q.Key, Version: q.Version, SizeBytes: info.Size()})
	return SaveResponse{Saved: a.OK, Message: a.Message, Size: info.Size()}, err
}

// prepareMkfsCmd builds the mkfs.erofs command. When a job account is set,
// mkfs.erofs runs as that user with a clean environment so symlinks or races
// inside the saved tree cannot read root-only files. The output image remains
// inside v.dir (0700 root) and is passed as an fchowned file descriptor at
// /proc/self/fd/4 so the job user never gains access to v.dir or other mounts.
func (v *volumes) prepareMkfsCmd(ctx context.Context, mkfs string, dirFile, image *os.File) (*exec.Cmd, error) {
	outPath := image.Name()
	extra := []*os.File{dirFile}
	acct := v.jobAccount()
	if acct != nil {
		if err := image.Chown(int(acct.credential.Uid), int(acct.credential.Gid)); err != nil {
			return nil, fmt.Errorf("assign volume image to job user: %w", err)
		}
		outPath = "/proc/self/fd/4"
		extra = append(extra, image)
	}
	cmd := exec.CommandContext(ctx, mkfs, "--quiet", "-zlz4", "-C65536", "-x-1", outPath, "/proc/self/fd/3/.")
	cmd.ExtraFiles = extra
	if acct != nil {
		acct.use(cmd)
	}
	return cmd, nil
}

// upload stores a file at a signed address in the way of Azure's block blobs, with
// block names as its own libraries choose them.
func (v *volumes) upload(ctx context.Context, address string, file io.ReaderAt, size int64) error {
	u, err := url.Parse(address)
	if err != nil {
		return err
	}
	put := func(ctx context.Context, body io.Reader, length int64, query ...string) error {
		to := *u
		q := to.Query()
		for i := 0; i < len(query); i += 2 {
			q.Set(query[i], query[i+1])
		}
		to.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, to.String(), body)
		if err != nil {
			return err
		}
		req.ContentLength = length
		resp, err := v.agent.HTTP.Do(req)
		if err != nil {
			return errors.Unwrap(err) // the rest is the address, which lets anyone write
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return unexpected(resp)
		}
		return nil
	}

	prefix := fmt.Sprintf("%.36s", rand.Text()+rand.Text())
	list := bytes.NewBufferString("<?xml version=\"1.0\" encoding=\"utf-8\"?><BlockList>")
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(6)
	for n := int64(0); n*blockSize < size; n++ {
		id := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%s%012d", prefix, n))
		fmt.Fprintf(list, "<Latest>%s</Latest>", id)
		length := min(blockSize, size-n*blockSize)
		g.Go(func() error {
			return put(gctx, io.NewSectionReader(file, n*blockSize, length), length, "comp", "block", "blockid", id)
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	list.WriteString("</BlockList>")
	return put(ctx, list, int64(list.Len()), "comp", "blocklist")
}

// cacheCall has the fields of all requests to GitHub's cache service.
type cacheCall struct {
	Key         string   `json:"key"`
	RestoreKeys []string `json:"restore_keys,omitempty"`
	Version     string   `json:"version"`
	SizeBytes   int64    `json:"size_bytes,omitempty,string"`
}

// cacheAnswer has the fields of all answers. Protobuf allows two spellings of
// every name in JSON.
type cacheAnswer struct {
	conflict    bool    // CreateCacheEntry returned HTTP 409.
	OK          bool    `json:"ok"`
	Message     string  `json:"message"`
	UploadURL   string  `json:"signed_upload_url"`
	UploadURL2  string  `json:"signedUploadUrl"`
	MatchedKey  string  `json:"matched_key"`
	MatchedKey2 string  `json:"matchedKey"`
	Scope       *string `json:"scope,omitempty"`
}

// checkVolumeAccess asks the agent and server to validate the running job's
// token and VM identity before touching the work directory or container
// namespaces.
func (v *volumes) checkVolumeAccess(ctx context.Context, token api.Secret) error {
	a, err := v.call(ctx, "CheckVolumeAccess", token, cacheCall{})
	if err != nil {
		return err
	}
	if !a.OK {
		if a.Message == "" {
			return httpjson.Errorf(api.CodeUnsupported, "this machine has no cache for volumes")
		}
		return httpjson.Errorf(api.CodeUnavailable, "%s", a.Message)
	}
	return nil
}

// call makes a call to the cache service for volumes, which is GitHub's under
// another address.
func (v *volumes) call(ctx context.Context, method string, token api.Secret, in cacheCall) (cacheAnswer, error) {
	return v.callWithHeader(ctx, method, token, in, "", "")
}

func (v *volumes) callWithHeader(ctx context.Context, method string, token api.Secret, in cacheCall, header, value string) (cacheAnswer, error) {
	var a cacheAnswer
	body, err := json.Marshal(in)
	if err != nil {
		return a, err
	}
	address := strings.TrimRight(v.agent.Base, "/") + "/guest/v1/cache/volume" + cacheV2 + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return a, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token.Reveal())
	req.Header.Set("X-Runherd-Token", v.agent.Token.Reveal())
	if header != "" {
		req.Header.Set(header, value)
	}
	resp, err := v.agent.HTTP.Do(req)
	if err != nil {
		return a, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a)
		return a, err
	case http.StatusForbidden:
		if method == "CheckVolumeAccess" {
			var tw struct {
				Msg string `json:"msg"`
			}
			_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tw)
			return a, httpjson.Errorf(api.CodeForbidden, "%s", cmp.Or(tw.Msg, "volume cache access was refused"))
		}
	case http.StatusNotFound:
		return a, httpjson.Errorf(api.CodeUnsupported, "this machine has no cache for volumes")
	case http.StatusConflict:
		if method == "CreateCacheEntry" {
			var tw struct {
				Msg string `json:"msg"`
			}
			_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tw)
			return cacheAnswer{conflict: true, Message: cmp.Or(tw.Msg, "there is a volume with this key already")}, nil
		}
	}
	return a, unexpected(resp)
}

func unexpected(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
	return fmt.Errorf("the cache answered %s: %s", resp.Status, bytes.TrimSpace(b))
}
