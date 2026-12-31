package image

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

const partial = ".part" // the ending of a file that is still being copied

var diskSpace = hostinfo.Space // tests have their own

// Import hands an image file to the agent on this machine, whose Options.Dir is
// dir. The agent takes it in within seconds, or when it starts. The image is used
// once an administrator has activated it.
func Import(ctx context.Context, dir, name, file string) error {
	known, err := load(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("the agent on this machine has not talked to its server yet; start it, and try again")
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%w; run this as administrator, or with sudo", err)
	case err != nil:
		return err
	}
	var names []string
	var spec *api.ImageSpec
	for _, s := range known.Wanted {
		if s.Platform.OS != api.MacOS { // every Mac prepares those by itself
			names = append(names, s.Name)
			if s.Name == name {
				spec = &s
			}
		}
	}
	if spec == nil || filepath.Base(name) != name || strings.HasSuffix(name, partial) {
		return fmt.Errorf("the server has no image %q for this machine; it can take %s", name, strings.Join(names, ", "))
	}
	info, err := standalone(file)
	if err != nil {
		return err
	}
	if info.Format == disk.Raw && !bootable(file) {
		return fmt.Errorf("%s is not a disk image; use a QCOW2, VHDX or raw file", file)
	}
	in, err := os.Open(file)
	if err != nil {
		return err
	}
	defer in.Close()
	copied, err := in.Stat()
	if err != nil {
		return err
	}
	if err := enough(diskSpace, dir, copied.Size()); err != nil {
		return fmt.Errorf("%w, or let the cache use less with cache.tiers in agent.yaml", err)
	}
	to := filepath.Join(dir, importDir, name)
	// The agent may run as another user, who has to be able to read the file.
	out, err := os.OpenFile(to+partial, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, reader{ctx, in})
	if err = errors.Join(err, out.Sync(), out.Close()); err == nil {
		err = os.Rename(to+partial, to)
	}
	if err != nil {
		_ = os.Remove(to + partial)
		return fmt.Errorf("cannot copy the image: %w", err)
	}
	return nil
}

// bootable looks for the signature at the end of the first sector, which every
// partitioned disk has.
func bootable(file string) bool {
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [2]byte
	_, err = f.ReadAt(b[:], 510)
	return err == nil && b == [2]byte{0x55, 0xaa}
}

// nextImport returns the name of an image that somebody has put into Dir/import.
func (m *Manager) nextImport(now time.Time) string {
	files, _ := os.ReadDir(filepath.Join(m.o.Dir, importDir))
	for _, f := range files {
		name := f.Name()
		info, err := f.Info()
		if err != nil || !info.Mode().IsRegular() || m.imported[name].Equal(info.ModTime()) {
			continue
		}
		age := now.Sub(info.ModTime())
		switch {
		case strings.HasSuffix(name, partial):
			if age > time.Hour { // whoever copied it is gone
				_ = os.Remove(filepath.Join(m.o.Dir, importDir, name))
			}
		case age >= 0 && age < 2*time.Second: // somebody may be copying it here by hand
		case m.wanted(name) != nil:
			m.imported[name] = info.ModTime()
			return name
		case m.heard:
			m.imported[name] = info.ModTime()
			m.o.Log.Error("a file waits for its import, but the server has no image of that name for this machine", "dir", importDir, "file", name)
		}
	}
	return ""
}

// take turns a file from Dir/import into a blob and keeps the result for the
// server.
func (m *Manager) take(ctx context.Context, name string) {
	defer func() {
		m.mu.Lock()
		m.importing = false
		m.mu.Unlock()
	}()
	file := filepath.Join(m.o.Dir, importDir, name)
	m.mu.Lock()
	spec := m.wanted(name)
	m.mu.Unlock()
	if spec == nil {
		return
	}
	m.say(name, "building", "Preparing the imported image.")
	man, release, err := m.convert(ctx, *spec, file)
	switch {
	case ctx.Err() != nil:
		if release != nil {
			release()
		}
		return // the next process takes it
	case err != nil:
		m.o.Log.Error("cannot import an image", "image", name, "error", err)
		m.say(name, "failed", "The import failed: "+err.Error())
	default:
		m.finish(&result{Name: name, Report: api.ImageBuiltRequest{Manifest: man}, release: release})
	}
	if err := os.Remove(file); err != nil {
		m.o.Log.Warn("cannot remove an imported file", "error", err)
	}
}

func (m *Manager) convert(ctx context.Context, spec api.ImageSpec, file string) (*api.ImageManifest, func(), error) {
	info, err := standalone(file)
	if err != nil {
		return nil, nil, err
	}
	format := disk.QCOW2
	if spec.Platform.OS == api.Windows {
		format = disk.VHDX
	}
	if info.Format != format {
		from, err := os.Stat(file)
		if err == nil {
			// The copy is about as large, unless the file is compressed or mostly zeros.
			err = m.fit(func() error { return enough(m.o.Blobs.Space, m.o.Dir, from.Size()) })
		}
		if err != nil {
			return nil, nil, err
		}
		to := filepath.Join(m.o.Dir, workDir, "imported")
		defer os.Remove(to)
		if err := disk.Convert(ctx, to, format, file); err != nil {
			return nil, nil, err
		}
		file = to
	}
	b, release, err := m.store(ctx, file)
	if err != nil {
		return nil, nil, err
	}
	return &api.ImageManifest{
		Name: spec.Name, Platform: spec.Platform, Digest: b.Digest, Size: b.Size, DiskGiB: (info.Size + 1<<30 - 1) >> 30,
		Source: "imported", BuiltAt: time.Now().UTC(),
	}, release, nil
}
