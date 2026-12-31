//go:build unix

package tart

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/vm"
)

const convertTimeout = 30 * time.Minute

func (b *Backend) checkConvertSpace(dir string) func(written, needed int64) error {
	space := b.o.Space
	if space == nil {
		space = hostinfo.Space
	}
	return func(written, needed int64) error {
		d, err := space(dir)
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

// linuxImage returns the VM to clone for a guest with a Linux image. Tart cannot
// read QCOW2 files, so each one is converted once, before its first guest.
func (b *Backend) linuxImage(ctx context.Context, image string) (string, error) {
	path, release, err := b.o.Images.File(image)
	if err != nil {
		return "", err
	}
	defer release()
	name := linuxName(image, path)
	b.convert.Lock()
	defer b.convert.Unlock()
	if b.exists(name) {
		return name, nil
	}
	b.tidy(ctx)
	const work = workPrefix + "linux"
	if err = b.createLinux(ctx, work, path); err == nil {
		_, err = b.tart(ctx, "rename", work, name)
	}
	if err != nil {
		return "", errors.Join(fmt.Errorf("could not convert the image %s: %w", image, err), b.remove(context.WithoutCancel(ctx), work))
	}
	return name, nil
}

// linuxName is the name of the VM for a file. Files of images never change; a new
// version is another file.
func linuxName(image, path string) string {
	return imageName(linuxPrefix, image, fmt.Sprintf("%x", sha256.Sum256([]byte(path)))[:16])
}

// createLinux makes a VM with the content of a QCOW2 file as its disk.
func (b *Backend) createLinux(ctx context.Context, name, file string) error {
	// The file came from somewhere else. One that refers to other files would let a
	// guest read them.
	info, err := disk.Stat(file)
	if err != nil {
		return err
	}
	if info.Backing != "" {
		return fmt.Errorf("%s is only the difference to another file (%s); an image has to be complete", file, info.Backing)
	}
	if _, err := b.tart(ctx, "create", "--linux", "--disk-size=1", name); err != nil {
		return err
	}
	raw := filepath.Join(b.vmDir(name), "disk.img")
	if err := os.Remove(raw); err != nil {
		return err
	}
	convertCtx, cancel := context.WithTimeout(ctx, convertTimeout)
	defer cancel()
	return disk.ConvertWithOptions(convertCtx, raw, disk.Raw, file, disk.ConvertOptions{
		RejectBacking: true,
		CheckSpace:    b.checkConvertSpace(b.vmDir(name)),
	})
}

// Build implements vm.Builder. The disk keeps its size, and the guest has the same
// network as one that runs a job.
func (b *Backend) Build(ctx context.Context, job vm.Build) (err error) {
	if job.Platform != (api.Platform{OS: api.Linux, Arch: api.ARM64}) {
		return vm.ErrUnsupported
	}
	if !validID(job.ID) {
		return fmt.Errorf("invalid build ID %q", job.ID)
	}
	name := workPrefix + "build-" + job.ID
	if !validWorkName(name) {
		return fmt.Errorf("invalid build VM name %q", name)
	}
	b.tidy(ctx)
	defer func() { err = errors.Join(err, b.remove(context.WithoutCancel(ctx), name)) }()
	if err := b.createLinux(ctx, name, job.Disk); err != nil {
		return err
	}
	if err := b.configure(ctx, name, api.Resources{CPU: job.Resources.CPU, MemoryMiB: job.Resources.MemoryMiB}); err != nil {
		return err
	}
	if err := b.runBuild(ctx, name, job); err != nil {
		return err
	}
	// Next to the old disk, which may be on another file system than the VM.
	result := job.Disk + ".new"
	if err := os.RemoveAll(result); err != nil {
		return err
	}
	// The guest can have written anything to its disk, also what makes it look like
	// an image that is based on any file of this Mac.
	raw := filepath.Join(b.vmDir(name), "disk.img")
	info, err := disk.Stat(raw)
	if err != nil {
		return err
	}
	if info.Format != disk.Raw {
		return fmt.Errorf("the VM made its disk look like a %s file; no system starts from that", info.Format)
	}
	convertCtx, cancel := context.WithTimeout(ctx, convertTimeout)
	defer cancel()
	if err := disk.ConvertWithOptions(convertCtx, result, disk.QCOW2, raw, disk.ConvertOptions{
		RejectBacking: true,
		CheckSpace:    b.checkConvertSpace(filepath.Dir(result)),
	}); err != nil {
		return err
	}
	return os.Rename(result, job.Disk)
}

// DestroyBuild stops and removes a Linux image-build VM (runherd-work-build-<id>).
func (b *Backend) DestroyBuild(ctx context.Context, id string) error {
	if !validID(id) {
		return fmt.Errorf("invalid build ID %q", id)
	}
	name := workPrefix + "build-" + id
	if !validWorkName(name) {
		return fmt.Errorf("invalid build VM name %q", name)
	}
	return b.remove(ctx, name)
}

// runBuild runs the VM until its guest switches it off.
func (b *Backend) runBuild(ctx context.Context, name string, job vm.Build) (err error) {
	out, err := os.Create(job.Console)
	if err != nil {
		return err
	}
	defer out.Close()
	log := vm.NewConsoleLog(out, vm.DefaultConsoleLimit, vm.DefaultConsoleTail)
	serial, finish, err := b.console(log)
	if err != nil {
		return err
	}
	defer func() {
		finish() // returns when everything is in the log
		err = errors.Join(err, log.Flush())
	}()
	m, err := b.boot(ctx, name, "--serial-path="+serial, "--disk="+job.Seed+":ro")
	if err != nil {
		return err
	}
	select {
	case <-m.done:
		if m.err != nil {
			return m.failure()
		}
		return nil
	case <-ctx.Done():
		// The console ends with the VM.
		return errors.Join(ctx.Err(), b.stop(context.WithoutCancel(ctx), name))
	}
}
