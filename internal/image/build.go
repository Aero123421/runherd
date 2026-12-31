package image

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aero123421/runherd/images/linux"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/iso"
	"github.com/Aero123421/runherd/internal/vm"
)

const (
	// buildTime bounds a whole build. The server gives up after an hour, so this
	// machine has to say earlier what went wrong.
	buildTime = 50 * time.Minute
	// diskGiB is the size of the disk that VMs see. The file only holds what is in
	// use, so this costs nothing.
	diskGiB     = 64
	maxDownload = 20 << 30 // far more than any cloud image has
	// workSpace is what a build needs on this machine's disk before it starts,
	// with some to spare: converting a large raw cloud image to QCOW2 holds both
	// files at once (32+ GiB for a 16 GiB raw image), and packing writes the result again.
	workSpace = 36 << 30
	// installSpace is the free space needed before booting the build VM for
	// installing packages and temporary build output.
	installSpace = 16 << 30
	// spaceOverhead leaves room for QCOW2 metadata, seed ISO, and console output.
	spaceOverhead = 64 << 20
)

// build makes an image and keeps the result for the server. A build that is
// stopped has no result: either nobody wants it any more, or this process ends and
// the next one starts anew.
func (m *Manager) build(ctx context.Context, spec api.ImageSpec) {
	id := spec.Build.ID
	m.o.Log.Info("building an image", "image", spec.Name, "build", id)
	limited, cancel := context.WithTimeoutCause(ctx, buildTime, fmt.Errorf("the build took longer than %s", buildTime))
	defer cancel()
	man, release, err := m.make(limited, spec)
	if err != nil && limited.Err() != nil {
		err = fmt.Errorf("%w: %w", context.Cause(limited), err)
	}
	m.mu.Lock()
	m.building, m.size = "", api.Resources{}
	stopped := ctx.Err() != nil
	if !stopped {
		m.built = id
	}
	m.mu.Unlock()
	r := &result{Name: spec.Name, Report: api.ImageBuiltRequest{Build: id, Manifest: man}, release: release}
	switch {
	case stopped:
		m.say(spec.Name, "", "")
		if release != nil {
			release()
		}
		return
	case err != nil:
		m.o.Log.Error("building an image failed", "image", spec.Name, "build", id, "error", err)
		r.Report.Error = err.Error()
	default:
		m.o.Log.Info("an image was built", "image", spec.Name, "build", id, "digest", man.Digest, "size", man.Size)
	}
	m.finish(r)
}

// make goes from a cloud image to a blob. The blob stays until release is called.
func (m *Manager) make(ctx context.Context, spec api.ImageSpec) (man *api.ImageManifest, release func(), err error) {
	if m.builder == nil {
		return nil, nil, errors.New("this machine has no hypervisor that can build images")
	}
	if spec.Platform.OS != api.Linux {
		return nil, nil, fmt.Errorf("this machine cannot build images for %s", spec.Platform)
	}
	if spec.Build == nil || !linux.ValidID(spec.Build.ID) {
		return nil, nil, errors.New("the build has an invalid ID")
	}
	room := m.room()
	if !api.CanBuild(room) {
		return nil, nil, fmt.Errorf("it takes a VM with at least 2 CPUs and 2GiB of memory, but on this machine VMs may only use %d and %s (see limits in agent.yaml)",
			room.CPU, config.Bytes(room.MemoryMiB)*config.MiB)
	}
	checkSpace := func(need int64) error {
		return m.fit(func() error { return enough(m.o.Blobs.Space, m.o.Dir, need) })
	}
	if err := checkSpace(workSpace); err != nil {
		return nil, nil, err
	}
	size := api.Resources{CPU: min(4, room.CPU), MemoryMiB: min(4<<10, room.MemoryMiB), DiskGiB: diskGiB}
	m.mu.Lock()
	m.size = size
	m.mu.Unlock()
	dir, err := os.MkdirTemp(filepath.Join(m.o.Dir, workDir), "build-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(dir)
	say := func(step string) { m.say(spec.Name, "building", "Building a new image: "+step+".") }

	say("downloading " + path.Base(spec.Build.Source))
	source, root := filepath.Join(dir, "source"), filepath.Join(dir, "disk.qcow2")
	sum, err := m.download(ctx, spec.Build.Source, source)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot download %s: %w", spec.Build.Source, err)
	}
	info, err := standalone(source)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", spec.Build.Source, err)
	}
	if info.Size <= 0 || info.Size > diskGiB<<30 {
		return nil, nil, fmt.Errorf("%s: the disk image is %s, which must be positive and at most %d GiB", spec.Build.Source, config.Bytes(info.Size), diskGiB)
	}
	if info.Format != disk.Raw {
		validateCtx, cancel := context.WithTimeout(ctx, importConvertTimeout)
		err := disk.Validate(validateCtx, source)
		cancel()
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", spec.Build.Source, err)
		}
	}
	srcInfo, err := os.Stat(source)
	if err != nil {
		return nil, nil, err
	}
	if err := checkSpace(srcInfo.Size() + spaceOverhead); err != nil {
		return nil, nil, err
	}
	convertOpts := disk.ConvertOptions{
		MaxLogicalSize: diskGiB << 30,
		MaxWritten:     (diskGiB << 30) + spaceOverhead,
		RejectBacking:  true,
		CheckSpace: func(written, needed int64) error {
			return m.fit(func() error { return enoughForWrite(m.o.Blobs.Space, m.o.Dir, written, needed) })
		},
	}
	convertCtx, cancel := context.WithTimeout(ctx, importConvertTimeout)
	err = disk.ConvertWithOptions(convertCtx, root, disk.QCOW2, source, convertOpts)
	cancel()
	if err != nil {
		return nil, nil, err
	}
	if err := disk.Grow(root, diskGiB<<30); err != nil {
		return nil, nil, fmt.Errorf("cannot give the image %d GiB: %w", diskGiB, err)
	}
	_ = os.Remove(source)
	if err := checkSpace(installSpace); err != nil {
		return nil, nil, err
	}

	say("installing software in a VM")
	seed, console := filepath.Join(dir, "seed.iso"), filepath.Join(dir, "console.log")
	if err := iso.Write(seed, linux.SeedLabel, linux.Seed(*spec.Build)...); err != nil {
		return nil, nil, err
	}
	err = m.builder.Build(ctx, vm.Build{ID: spec.Build.ID, Platform: spec.Platform, Resources: size, Disk: root, Seed: seed, Console: console})
	out := tail(console)
	if err != nil {
		return nil, nil, fmt.Errorf("the VM that installs the image failed: %w\n%s", err, lastLines(out))
	}
	installed, err := linux.Result(out, spec.Build.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("%w\n%s", err, lastLines(out))
	}
	m.o.Log.Info("installed in the image", "image", spec.Name, "versions", installed)

	say("packing")
	rootInfo, err := os.Stat(root)
	if err != nil {
		return nil, nil, err
	}
	if err := checkSpace(rootInfo.Size() + spaceOverhead); err != nil {
		return nil, nil, err
	}
	packed := filepath.Join(dir, "packed.qcow2")
	packCtx, cancel := context.WithTimeout(ctx, importConvertTimeout)
	err = disk.ConvertWithOptions(packCtx, packed, disk.QCOW2, root, convertOpts)
	cancel()
	if err != nil {
		return nil, nil, err
	}
	_ = os.Remove(root)
	_ = os.Remove(seed)
	_ = os.Remove(console)
	b, release, err := m.store(ctx, packed)
	if err != nil {
		return nil, nil, err
	}
	return &api.ImageManifest{
		Name: spec.Name, Platform: spec.Platform, Digest: b.Digest, Size: b.Size, DiskGiB: diskGiB,
		RunnerVersion: installed["runner"], Source: spec.Build.Source, SourceDigest: sum, BuiltAt: time.Now().UTC(),
	}, release, nil
}

// standalone makes sure that a disk image does not refer to other files: they would
// be read from this machine and end up in the image.
func standalone(file string) (disk.Info, error) {
	info, err := disk.Stat(file)
	if err == nil && info.Backing != "" {
		err = fmt.Errorf("the image is only the difference to another file (%s); convert it to a complete one first", info.Backing)
	}
	return info, err
}

// store puts a file into the blob store and keeps it there until release is called.
func (m *Manager) store(ctx context.Context, file string) (b api.BlobState, release func(), err error) {
	f, err := os.Open(file)
	if err != nil {
		return b, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return b, nil, err
	}
	var w *blob.Writer
	if err := m.fit(func() (err error) { w, err = m.o.Blobs.Create(info.Size()); return err }); err != nil {
		return b, nil, explain(err)
	}
	defer w.Abort()
	if _, err := io.Copy(w, reader{ctx, f}); err != nil {
		return b, nil, explain(err)
	}
	if b, err = w.Commit(info.Size()); err != nil {
		return b, nil, explain(err)
	}
	_, release, err = m.o.Blobs.Pin(ctx, b.Digest)
	if err != nil {
		return b, nil, err
	}
	return b, release, nil
}

// reader stops when its context ends.
type reader struct {
	ctx context.Context
	io.Reader
}

func (r reader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// download gets a cloud image and checks it against the list of checksums that
// stands next to it. It returns the checksum.
func (m *Manager) download(ctx context.Context, source, file string) (string, error) {
	u, err := url.Parse(source)
	if err != nil || u.Scheme != "https" {
		return "", errors.New("the source of an image must be an address that starts with https://")
	}
	want, h, err := m.checksum(ctx, u)
	if err != nil {
		return "", err
	}
	body, err := m.open(ctx, source)
	if err != nil {
		return "", err
	}
	defer body.Close()
	f, err := os.Create(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, maxDownload+1))
	switch got := hex.EncodeToString(h.Sum(nil)); {
	case err != nil:
		return "", err
	case n > maxDownload:
		return "", errors.New("it is too big for a cloud image")
	case got != want:
		return "", fmt.Errorf("its checksum is %s, but the list next to it says %s", got, want)
	}
	if h.Size() == sha512.Size {
		return "sha512:" + want, f.Close()
	}
	return "sha256:" + want, f.Close()
}

// checksum finds the published checksum of a file, and the hash to compare it with.
// Ubuntu publishes SHA256SUMS, Debian SHA512SUMS.
func (m *Manager) checksum(ctx context.Context, u *url.URL) (string, hash.Hash, error) {
	var errs []error
	for _, list := range []struct {
		name string
		h    hash.Hash
	}{{"SHA256SUMS", sha256.New()}, {"SHA512SUMS", sha512.New()}} {
		next := *u
		next.Path, next.RawPath, next.RawQuery = path.Join(path.Dir(u.Path), list.name), "", ""
		body, err := m.open(ctx, next.String())
		if err != nil {
			errs = append(errs, err)
			continue
		}
		lines := bufio.NewScanner(io.LimitReader(body, 1<<20))
		for lines.Scan() {
			// "<sum> *<name>" or "<sum>  <name>"
			sum, name, _ := strings.Cut(lines.Text(), " ")
			if strings.TrimLeft(name, " *") == path.Base(u.Path) && isHex(sum, list.h.Size()) {
				body.Close()
				return strings.ToLower(sum), list.h, nil
			}
		}
		scanErr := lines.Err()
		body.Close()
		if scanErr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", next.String(), scanErr))
		} else {
			errs = append(errs, fmt.Errorf("%s does not list %s", next.String(), path.Base(u.Path)))
		}
	}
	return "", nil, fmt.Errorf("there is no checksum for it, neither in SHA256SUMS nor in SHA512SUMS next to it: %w", errors.Join(errs...))
}

func isHex(s string, digestBytes int) bool {
	if len(s) != 2*digestBytes {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}

func (m *Manager) open(ctx context.Context, address string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	client := *m.o.HTTP
	prev := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("%s leads to %s, which is not https", address, req.URL)
		}
		if prev != nil {
			return prev(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode != http.StatusOK:
		err = fmt.Errorf("%s: %s", address, resp.Status)
	case resp.Request.URL.Scheme != "https":
		err = fmt.Errorf("%s leads to %s, which is not https", address, resp.Request.URL)
	default:
		return resp.Body, nil
	}
	resp.Body.Close()
	return nil, err
}

// tail returns the end of a file as text without control characters. The guest
// decides how much there is.
func tail(file string) []byte {
	const most = 64 << 10
	f, err := os.Open(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > most {
		_, _ = f.Seek(-most, io.SeekEnd)
	}
	b, _ := io.ReadAll(io.LimitReader(f, most))
	return bytes.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r >= ' ' && r != 0x7f {
			return r
		}
		return -1
	}, bytes.ToValidUTF8(b, []byte("?")))
}

// lastLines is what goes into an error message.
func lastLines(console []byte) string {
	const most = 3000
	b := bytes.TrimSpace(console)
	if len(b) > most {
		b = b[len(b)-most:]
		b = b[bytes.IndexByte(b, '\n')+1:] // not from the middle of a line
	}
	if len(b) == 0 {
		return "Its console shows nothing."
	}
	return "The end of its console:\n" + string(b)
}
