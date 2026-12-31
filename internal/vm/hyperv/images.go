package hyperv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/vm"
)

const convertTimeout = 30 * time.Minute

var diskSpace = hostinfo.Space // tests may replace this

func checkImageSpace(dir string) func(written, needed int64) error {
	return func(written, needed int64) error {
		d, err := diskSpace(dir)
		if err != nil {
			return err
		}
		reserve := hostinfo.DiskReserve(d.Total)
		usable := max(d.Total-reserve, 0)
		if needed > usable || written > usable-needed {
			return fmt.Errorf("not enough space on the disk of %s to convert the image", dir)
		}
		if free := max(d.Free-reserve, 0); free < needed {
			return fmt.Errorf("not enough space on the disk of %s to convert the image", dir)
		}
		return nil
	}
}

// images prepares the files of vm.ImageFiles as the parents of differencing disks:
// VHDX files with that ending, which nobody changes. It implements vm.Images.
//
// The name of such a file is that of the image and that of the file it was made
// from. Files of images are stored under the digest of their content, so another
// content has another name.
type images struct {
	b    *Backend
	poke chan struct{}

	// Guarded by Backend.mu.
	wanted   []api.ImageSpec // nil until the server has told
	bases    map[string]base // by name of the image
	failures map[string]failure
}

type base struct {
	file   string
	digest string // of the image, for States
}

type failure struct {
	file    string
	message string
	at      time.Time
}

// Want implements vm.Images.
func (i *images) Want(s api.AgentSettings) {
	i.b.Options.Images.Want(s)
	i.b.mu.Lock()
	i.wanted = append([]api.ImageSpec{}, s.Images...)
	i.b.mu.Unlock()
	select {
	case i.poke <- struct{}{}:
	default:
	}
}

// States implements vm.Images. An image is ready as long as VMs can start from it,
// even when it is not the newest.
func (i *images) States() []api.ImageState {
	states := slices.Clone(i.b.Options.Images.States())
	i.b.mu.Lock()
	defer i.b.mu.Unlock()
	for n := range states {
		s := &states[n]
		if s.Phase != "ready" {
			continue
		}
		base, ok := i.bases[s.Name]
		failed := i.failures[s.Name]
		switch {
		case ok:
			s.Digest, s.Message = base.digest, failed.message
		case failed.message != "":
			s.Phase, s.Message = "failed", failed.message
		default:
			s.Phase, s.Message = "building", "converting it for Hyper-V"
		}
	}
	return states
}

// run works until ctx ends.
func (i *images) run(ctx context.Context) {
	for {
		i.b.mu.Lock()
		wanted := i.wanted
		i.b.mu.Unlock()
		if wanted != nil {
			for _, s := range i.b.Options.Images.States() {
				n := slices.IndexFunc(wanted, func(w api.ImageSpec) bool { return w.Name == s.Name })
				if n >= 0 && s.Phase == "ready" && ctx.Err() == nil {
					i.prepare(ctx, wanted[n], s.Digest)
				}
			}
			i.prune(wanted)
		}
		select {
		case <-ctx.Done():
			return
		case <-i.poke:
		case <-time.After(10 * time.Second):
		}
	}
}

// prepare makes sure that there is a base for the current file of an image.
func (i *images) prepare(ctx context.Context, spec api.ImageSpec, digest string) {
	i.b.mu.Lock()
	failed := i.failures[spec.Name]
	i.b.mu.Unlock()
	file, err := i.base(ctx, spec, failed)
	if ctx.Err() != nil {
		return
	}
	i.b.mu.Lock()
	defer i.b.mu.Unlock()
	if err == nil {
		delete(i.failures, spec.Name)
		i.bases[spec.Name] = base{file, digest}
		return
	}
	if err != errTooEarly {
		i.b.Log.Error("cannot prepare an image for Hyper-V", "image", spec.Name, "error", err)
		i.failures[spec.Name] = failure{file, err.Error(), time.Now()}
	}
}

var errTooEarly = errors.New("failed a moment ago")

// base returns the base for an image and makes it unless it exists.
func (i *images) base(ctx context.Context, spec api.ImageSpec, failed failure) (file string, err error) {
	if failed.file == "" && time.Since(failed.at) < 5*time.Minute {
		return "", errTooEarly
	}
	if !validName.MatchString(spec.Name) {
		return "", fmt.Errorf("%q cannot be the name of an image", spec.Name)
	}
	src, release, err := i.b.Options.Images.File(spec.Name)
	if err != nil {
		return "", err
	}
	defer release()
	file = spec.Name + "@" + strings.TrimSuffix(filepath.Base(src), filepath.Ext(src)) + ".vhdx"
	dst := i.b.path("images", file)
	if _, err := os.Stat(dst); err == nil {
		return file, nil
	}
	if failed.file == file && time.Since(failed.at) < 5*time.Minute {
		return "", errTooEarly
	}
	want := disk.QCOW2
	if spec.Platform.OS == api.Windows {
		want = disk.VHDX
	}
	// The file came from somewhere else. One that refers to other files would let a
	// guest read them.
	info, err := disk.Stat(src)
	if err != nil {
		return file, err
	}
	if info.Format != want || info.Backing != "" {
		return file, fmt.Errorf("an image for %s must be a %s file that needs no other file", spec.Platform.OS, strings.ToUpper(string(want)))
	}
	part := dst + ".part"
	if err := os.Remove(part); err != nil && !errors.Is(err, os.ErrNotExist) {
		return file, err
	}
	defer os.Remove(part)
	start := time.Now()
	convertCtx, cancel := context.WithTimeout(ctx, convertTimeout)
	defer cancel()
	if want == disk.QCOW2 {
		err = disk.ConvertWithOptions(convertCtx, part, disk.VHDX, src, disk.ConvertOptions{
			RejectBacking: true,
			CheckSpace:    checkImageSpace(i.b.path("images")),
		})
	} else if err = disk.Validate(convertCtx, src); err == nil && os.Link(src, part) != nil { // it is on another volume
		err = copyFile(convertCtx, part, src)
	}
	if err != nil {
		return file, err
	}
	if err := retry(ctx, func() error { return os.Rename(part, dst) }); err != nil {
		return file, err
	}
	i.b.Log.Info("prepared an image for Hyper-V", "image", spec.Name, "took", time.Since(start).Round(time.Second))
	return file, nil
}

// prune deletes what no VM and no image needs any more.
func (i *images) prune(wanted []api.ImageSpec) {
	entries, err := os.ReadDir(i.b.path("images"))
	if err != nil {
		return
	}
	i.b.reloadBroken()
	// Under the lock, so that no VM starts from a base that is about to go.
	i.b.mu.Lock()
	defer i.b.mu.Unlock()
	keep := map[string]bool{}
	for _, r := range i.b.vms {
		if r.Base != "" {
			keep[r.Base] = true
		}
	}
	for name, base := range i.bases {
		if slices.ContainsFunc(wanted, func(s api.ImageSpec) bool { return s.Name == name }) {
			keep[base.file] = true
		} else {
			delete(i.bases, name)
		}
	}
	if i.hasUnknownVM() {
		return
	}
	for _, e := range entries {
		name, _, _ := strings.Cut(e.Name(), "@")
		// While the file of an image is on its way, such as after a restart, nobody
		// knows yet which of its bases is the right one.
		unknown := i.bases[name].file == "" && slices.ContainsFunc(wanted, func(s api.ImageSpec) bool { return s.Name == name })
		if !keep[e.Name()] && !unknown {
			os.Remove(i.b.path("images", e.Name())) // or later, when it is still open
		}
	}
}

// hasUnknownVM reports whether any VM directory cannot have its parent image
// determined (corrupt/unreadable record, missing vm.json, or directory read error).
// Caller must hold i.b.mu.
func (i *images) hasUnknownVM() bool {
	if len(i.b.broken) > 0 {
		return true
	}
	for _, r := range i.b.vms {
		if !r.Build && r.Base == "" {
			return true
		}
	}
	vmEntries, err := vm.ReadStateDir(i.b.path("vms"))
	if err != nil {
		return true
	}
	for _, e := range vmEntries {
		if !validName.MatchString(e.Name()) {
			continue
		}
		if !e.IsDir() && e.Type()&os.ModeSymlink == 0 {
			continue
		}
		if _, ok := i.b.vms[e.Name()]; !ok {
			return true
		}
	}
	return false
}

// copyFile copies src to a new file dst.
func copyFile(ctx context.Context, dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	defer context.AfterFunc(ctx, func() { in.Close() })() // ends the copy
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Sync(), out.Close(), ctx.Err())
}

// flush makes sure that a file is on the disk before it gets the name by which
// others trust it.
func flush(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
