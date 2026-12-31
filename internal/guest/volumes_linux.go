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
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

const blockSize = 8 << 20

type volumes struct {
	agent    *httpjson.Client
	log      *slog.Logger
	dir      string // on the VM's own disk, for what is written on top of volumes
	sysBlock string // where the kernel describes disks
	dev      string // where it has the disks themselves
	unusable error  // why volumes do not work in this VM
	count    atomic.Int64
}

func newVolumes(agent string, token api.Secret, log *slog.Logger) *volumes {
	transport := agentTransport()
	// Before it answers, the agent may have to fetch a volume from another machine.
	transport.ResponseHeaderTimeout = 10 * time.Minute
	v := &volumes{
		agent: &httpjson.Client{HTTP: &http.Client{Transport: transport}, Base: agent, Token: token},
		log:   log, dir: "/var/lib/runherd/volumes", sysBlock: "/sys/block", dev: "/dev",
	}
	switch _, err := exec.LookPath("mkfs.erofs"); {
	case os.Geteuid() != 0:
		v.unusable = errors.New("the guest helper does not run as root")
	case err != nil:
		v.unusable = errors.New("the image lacks mkfs.erofs (package erofs-utils)")
	case !hasFilesystem("erofs"), !hasFilesystem("overlay"):
		v.unusable = errors.New("the kernel lacks EROFS or overlayfs")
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

// locate finds the directory of the VM that the request is about.
func (v *volumes) locate(q VolumeRequest) (string, error) {
	if v.unusable != nil {
		return "", httpjson.Errorf(api.CodeUnsupported, "volumes do not work in this VM: %v", v.unusable)
	}
	path := q.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(q.Workspace, path)
	}
	if !filepath.IsAbs(path) {
		return "", httpjson.Errorf(api.CodeBadRequest, "workspace has to be an absolute path")
	}
	path = filepath.Clean(path)
	// GitHub's runner mounts its work directory there in every job container.
	const work = "/__w"
	if _, inside := below(work, q.Workspace); !inside {
		return path, nil
	}
	here, err := readMounts("self")
	if err != nil {
		return "", err
	}
	others, err := otherNamespaces()
	if err != nil {
		return "", err
	}
	for _, o := range others {
		defer o.file.Close()
		if p, ok := o.mounts.at(path); ok && o.mounts.has(work) {
			if paths := here.paths(p); len(paths) > 0 {
				return paths[0], nil
			}
		}
	}
	return "", httpjson.Errorf(api.CodeUnsupported, "%s only exists inside the job container", q.Path)
}

func (v *volumes) restore(ctx context.Context, token api.Secret, q VolumeRequest) (RestoreResponse, error) {
	path, err := v.locate(q)
	if err != nil {
		return RestoreResponse{}, err
	}
	if q.LookupOnly {
		a, err := v.call(ctx, "GetCacheEntryDownloadURL", token, cacheCall{Key: q.Key, RestoreKeys: q.RestoreKeys, Version: q.Version})
		return RestoreResponse{Hit: a.OK, MatchedKey: cmp.Or(a.MatchedKey, a.MatchedKey2)}, err
	}
	if err := mustBeEmpty(path); err != nil {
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
	if err := v.mount(disk, path); err != nil {
		return RestoreResponse{}, err
	}
	return RestoreResponse{Hit: true, MatchedKey: a.MatchedKey, Size: a.Size}, nil
}

func mustBeEmpty(path string) error {
	entries, err := os.ReadDir(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, unix.ENOTDIR):
		return httpjson.Errorf(api.CodeUnsupported, "%s is not a directory", path)
	case err == nil && len(entries) > 0:
		return httpjson.Errorf(api.CodeUnsupported, "%s exists and is not empty", path)
	}
	return err
}

func (v *volumes) waitForDisk(ctx context.Context, serial string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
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
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the disk %s with the volume did not appear", serial)
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// mount makes the volume on a disk appear at path, here and in all containers
// that see this path.
func (v *volumes) mount(disk, path string) (err error) {
	dir := filepath.Join(v.dir, strconv.FormatInt(v.count.Add(1), 10))
	image, upper, work := filepath.Join(dir, "image"), filepath.Join(dir, "upper"), filepath.Join(dir, "work")
	for _, d := range []string{image, upper, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if err := unix.Mount(disk, image, "erofs", unix.MS_RDONLY, ""); err != nil {
		return fmt.Errorf("mount the volume: %w", err)
	}
	defer func() {
		if err != nil {
			_ = unix.Unmount(image, unix.MNT_DETACH)
		}
	}()
	// Of the directory itself, an overlay shows what the upper layer has.
	var st unix.Stat_t
	if err := errors.Join(unix.Stat(image, &st), unix.Chown(upper, int(st.Uid), int(st.Gid)), unix.Chmod(upper, st.Mode&0o7777),
		unix.UtimesNano(upper, []unix.Timespec{st.Atim, st.Mtim})); err != nil {
		return fmt.Errorf("prepare the volume: %w", err)
	}

	if err := makeDir(path); err != nil {
		return err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return err
	}
	here, err := readMounts("self")
	if err != nil {
		return err
	}
	covered, ok := here.at(path)
	if !ok {
		return fmt.Errorf("find the file system of %s", path)
	}
	// redirect_dir allows directories to be renamed, index keeps files with several
	// names one file when they change, metacopy lets chmod and chown work without
	// copying the files, and volatile saves writing to disk at once what does not
	// outlive this VM anyway.
	options := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,redirect_dir=on,index=on,metacopy=on,volatile", image, upper, work)
	if err := unix.Mount("overlay", path, "overlay", 0, options); err != nil {
		return fmt.Errorf("mount the writable layer of the volume: %w", err)
	}

	others, err := otherNamespaces()
	for _, o := range others {
		defer o.file.Close()
		for _, inside := range o.mounts.paths(covered) {
			if failed := showMount(path, o, inside); failed != nil {
				err = errors.Join(err, fmt.Errorf("show the volume in a container: %w", failed))
			}
		}
	}
	if err != nil {
		_ = unix.Unmount(path, unix.MNT_DETACH)
	}
	return err
}

// makeDir creates path and what is missing above it. New directories belong to
// the owner of the one they are in.
func makeDir(path string) error {
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(path)
	if err := makeDir(parent); err != nil {
		return err
	}
	var st unix.Stat_t
	return errors.Join(unix.Stat(parent, &st), os.Mkdir(path, 0o755), os.Lchown(path, int(st.Uid), int(st.Gid)))
}

func (v *volumes) save(ctx context.Context, token api.Secret, q VolumeRequest) (SaveResponse, error) {
	path, err := v.locate(q)
	if err != nil {
		return SaveResponse{}, err
	}
	info, err := os.Stat(path)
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
		return SaveResponse{Message: cmp.Or(a.Message, "there is a volume with this key already")}, nil
	}

	if err := os.MkdirAll(v.dir, 0o755); err != nil {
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
	// some of them.
	out, err := exec.CommandContext(ctx, "mkfs.erofs", "--quiet", "-zlz4", "-C65536", "-x-1", image.Name(), path).CombinedOutput()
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
	OK          bool   `json:"ok"`
	Message     string `json:"message"`
	UploadURL   string `json:"signed_upload_url"`
	UploadURL2  string `json:"signedUploadUrl"`
	MatchedKey  string `json:"matched_key"`
	MatchedKey2 string `json:"matchedKey"`
}

// call makes a call to the cache service for volumes, which is GitHub's under
// another address.
func (v *volumes) call(ctx context.Context, method string, token api.Secret, in cacheCall) (cacheAnswer, error) {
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
	resp, err := v.agent.HTTP.Do(req)
	if err != nil {
		return a, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a)
		return a, err
	case http.StatusNotFound:
		return a, httpjson.Errorf(api.CodeUnsupported, "this machine has no cache for volumes")
	}
	return a, unexpected(resp)
}

func unexpected(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
	return fmt.Errorf("the cache answered %s: %s", resp.Status, bytes.TrimSpace(b))
}
