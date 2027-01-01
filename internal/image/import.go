package image

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

const (
	partial              = ".part"            // the ending of a file that is still being copied
	importClaimPrefix    = ".runherd-import-" // private staging prefix inside Dir/import
	importConvertTimeout = 30 * time.Minute
	maxImportDiskGiB     = 64 << 10 // 64 TiB format limit matching disk.maxSize and hyperv.maxVHDXBytes
)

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
	if spec == nil || filepath.Base(name) != name || name == "." || name == ".." || strings.HasSuffix(name, partial) || strings.HasPrefix(name, importClaimPrefix) {
		return fmt.Errorf("the server has no image %q for this machine; it can take %s", name, strings.Join(names, ", "))
	}
	info, err := standalone(file)
	if err != nil {
		return err
	}
	if info.Size <= 0 || info.Size > maxImportDiskGiB<<30 {
		return fmt.Errorf("%s: virtual disk size %s must be positive and at most %d GiB", file, config.Bytes(info.Size), maxImportDiskGiB)
	}
	if info.Format == disk.Raw && !bootable(file) {
		return fmt.Errorf("%s is not a disk image; use a QCOW2, VHDX or raw file", file)
	}
	if info.Format != disk.Raw {
		validateCtx, cancel := context.WithTimeout(ctx, importConvertTimeout)
		defer cancel()
		if err := disk.Validate(validateCtx, file); err != nil {
			return err
		}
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
	return publishImport(ctx, filepath.Join(dir, importDir, name), in)
}

// Each writer owns its partial file. The last successful rename wins, and no
// writer can continue changing the inode another one handed to the agent.
func publishImport(ctx context.Context, to string, in io.Reader) error {
	tmp := filepath.Join(filepath.Dir(to), rand.Text()+partial)
	// The agent may run as another user, who has to be able to read the file.
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if err = out.Chmod(0o644); err == nil {
		_, err = io.Copy(out, reader{ctx, in})
	}
	if err = errors.Join(err, out.Sync(), out.Close(), ctx.Err()); err == nil {
		err = os.Rename(tmp, to)
	}
	if err != nil {
		_ = os.Remove(tmp)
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

type fileStamp struct {
	id      fileID
	modTime time.Time
	size    int64
}

func (a fileStamp) same(b fileStamp) bool {
	return a.id == b.id && a.modTime.Equal(b.modTime) && a.size == b.size
}

// stagedImport records the validated staging basename and file identity of an
// imported source file so restart recovery can reattach pending imports and
// remove accepted leftovers without trusting arbitrary paths from JSON.
type stagedImport struct {
	File    string          `json:"file"`
	ID      json.RawMessage `json:"id"`
	ModTime time.Time       `json:"mod_time"`
	Size    int64           `json:"size"`
}

func newStagedImport(base string, stamp fileStamp) *stagedImport {
	if _, ok := parseClaimName(base); !ok {
		return nil
	}
	id, err := marshalFileID(stamp.id)
	if err != nil {
		return nil
	}
	return &stagedImport{
		File:    base,
		ID:      id,
		ModTime: stamp.modTime,
		Size:    stamp.size,
	}
}

func (s *stagedImport) validate(resultName string) (base string, stamp fileStamp, ok bool) {
	if s == nil || s.File == "" || s.Size < 0 || s.ModTime.IsZero() {
		return "", fileStamp{}, false
	}
	if filepath.Base(s.File) != s.File || strings.ContainsAny(s.File, `/\`) {
		return "", fileStamp{}, false
	}
	claimName, ok := parseClaimName(s.File)
	if !ok || claimName != resultName {
		return "", fileStamp{}, false
	}
	id, ok := unmarshalFileID(s.ID)
	if !ok {
		return "", fileStamp{}, false
	}
	return s.File, fileStamp{id: id, modTime: s.ModTime, size: s.Size}, true
}

type importCleanup struct {
	path   string
	stamp  fileStamp
	staged bool
}

// nextImport returns the name of an image that somebody has put into Dir/import.
func (m *Manager) nextImport(now time.Time) string {
	dir := filepath.Join(m.o.Dir, importDir)
	files, _ := os.ReadDir(dir)
	var referenced map[string]bool
	if m.recovered && !m.importing {
		referenced = make(map[string]bool, len(m.kept.Results)*2)
		for _, r := range m.kept.Results {
			if r == nil {
				continue
			}
			if r.importFile != "" {
				referenced[filepath.Base(r.importFile)] = true
			}
			if r.Staged != nil && r.Staged.File != "" {
				referenced[r.Staged.File] = true
			}
		}
	}
	for _, f := range files {
		name := f.Name()
		if strings.HasPrefix(name, importClaimPrefix) {
			if m.recovered && !m.importing && !referenced[name] {
				if _, ok := parseClaimName(name); ok {
					if info, err := f.Info(); err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > time.Hour {
						path := filepath.Join(dir, name)
						if err := os.Remove(path); err == nil {
							m.o.Log.Warn("removed an orphaned staged import file", "dir", importDir, "file", name)
						} else if !errors.Is(err, fs.ErrNotExist) {
							m.o.Log.Warn("cannot remove an orphaned staged import file", "dir", importDir, "file", name, "error", err)
						}
					}
				}
			}
			continue
		}
		path := filepath.Join(dir, name)
		info, err := f.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		age := now.Sub(info.ModTime())
		if strings.HasSuffix(name, partial) {
			if age > time.Hour { // whoever copied it is gone
				_ = os.Remove(path)
			}
			continue
		}
		stamp, ok := stampFile(path, info)
		if !ok {
			continue
		}
		if prev, seen := m.imported[name]; seen && prev.same(stamp) {
			continue
		}
		switch {
		case age >= 0 && age < 2*time.Second: // somebody may be copying it here by hand
		case m.wanted(name) != nil:
			m.imported[name] = stamp
			return name
		case m.heard:
			m.imported[name] = stamp
			m.o.Log.Error("a file waits for its import, but the server has no image of that name for this machine", "dir", importDir, "file", name)
		}
	}
	return ""
}

// newClaimName returns a unique private staging filename in Dir/import.
func newClaimName(name string) (string, error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return importClaimPrefix + hex.EncodeToString(nonce[:]) + "-" + name, nil
}

// parseClaimName extracts the original image name from a staging filename
// produced by newClaimName.
func parseClaimName(file string) (string, bool) {
	rest, ok := strings.CutPrefix(file, importClaimPrefix)
	if !ok {
		return "", false
	}
	nonce, name, ok := strings.Cut(rest, "-")
	if !ok || len(nonce) != 16 || name == "" {
		return "", false
	}
	for i := range len(nonce) {
		c := nonce[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	if filepath.Base(name) != name || name == "." || name == ".." || strings.HasSuffix(name, partial) || strings.HasPrefix(name, importClaimPrefix) {
		return "", false
	}
	return name, true
}

// claimImport atomically renames orig to a private staging file in the same
// directory so conversion and cleanup only touch the claimed file.
func (m *Manager) claimImport(name, orig string) (staged string, stamp fileStamp, ok bool) {
	preInfo, err := os.Lstat(orig)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			m.o.Log.Warn("cannot inspect an imported file", "image", name, "error", err)
		}
		return "", fileStamp{}, false
	}
	if !preInfo.Mode().IsRegular() {
		return "", fileStamp{}, false
	}
	claim, err := newClaimName(name)
	if err != nil {
		m.o.Log.Warn("cannot prepare a staging name for an imported file", "image", name, "error", err)
		return "", fileStamp{}, false
	}
	staged = filepath.Join(filepath.Dir(orig), claim)
	if err := os.Rename(orig, staged); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			m.o.Log.Warn("cannot claim an imported file", "image", name, "error", err)
		}
		return "", fileStamp{}, false
	}
	info, err := os.Lstat(staged)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			m.o.Log.Warn("cannot inspect a claimed imported file", "image", name, "staged", staged, "error", err)
		}
		return "", fileStamp{}, false
	}
	// On Windows a path-based FileInfo can look up the file ID lazily. Capture
	// the identity before the file can be moved back to its original name.
	stamp, ok = stampFile(staged, info)
	if !ok {
		if restored, rErr := m.restoreImport(staged, orig); !restored {
			m.o.Log.Warn("cannot restore an unidentified import", "image", name, "staged", staged, "error", rErr)
		}
		return "", fileStamp{}, false
	}
	m.mu.Lock()
	m.imported[name] = stamp
	m.mu.Unlock()
	return staged, stamp, true
}

// restoreImport moves a privately staged import file back to orig without
// overwriting an existing entry at orig. It prefers OS-native no-replace rename
// so recovery works even when hard links are forbidden (such as Linux with
// protected_hardlinks=1 on a 0644 file owned by another user) or unsupported.
// If orig already refers to the same file (e.g. after a crash between Link and
// Remove), staged is removed.
func (m *Manager) restoreImport(staged, orig string) (bool, error) {
	if staged == "" || orig == "" {
		return false, nil
	}
	viaLink, err := renameNoReplace(staged, orig)
	if err == nil {
		if viaLink {
			if remErr := os.Remove(staged); remErr != nil && !errors.Is(remErr, fs.ErrNotExist) {
				m.o.Log.Warn("cannot remove staged import link after restoring it", "staged", staged, "error", remErr)
			}
		}
		return true, nil
	}
	if errors.Is(err, fs.ErrExist) {
		if stagedInfo, sErr := os.Lstat(staged); sErr == nil && stagedInfo.Mode().IsRegular() {
			if origInfo, oErr := os.Lstat(orig); oErr == nil && origInfo.Mode().IsRegular() {
				if sStamp, sOK := stampFile(staged, stagedInfo); sOK {
					if oStamp, oOK := stampFile(orig, origInfo); oOK && sStamp.id == oStamp.id {
						if remErr := os.Remove(staged); remErr != nil && !errors.Is(remErr, fs.ErrNotExist) {
							m.o.Log.Warn("cannot remove duplicate staged import link", "staged", staged, "error", remErr)
						}
						return true, nil
					}
				}
			}
		}
		return false, err
	}
	return false, err
}

// restoreStagedImport restores a privately staged import file back to its
// original import path only if its filename and identity still match r.
func (m *Manager) restoreStagedImport(r *result, why string) bool {
	if !r.importStaged || r.importFile == "" {
		return false
	}
	base := filepath.Base(r.importFile)
	origName, ok := parseClaimName(base)
	if !ok || origName != r.Name || filepath.Clean(r.importFile) != filepath.Join(m.o.Dir, importDir, base) {
		m.o.Log.Warn("ignoring invalid staged import path", "image", r.Name, "reason", why, "staged", r.importFile)
		return false
	}
	info, err := os.Lstat(r.importFile)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			m.o.Log.Warn("cannot inspect staged import file before restoring", "image", r.Name, "reason", why, "staged", r.importFile, "error", err)
		}
		return false
	}
	curStamp, ok := stampFile(r.importFile, info)
	if !ok || !r.importStamp.same(curStamp) {
		m.o.Log.Warn("kept modified staged import file without restoring", "image", r.Name, "reason", why, "staged", r.importFile)
		return false
	}
	orig := filepath.Join(m.o.Dir, importDir, origName)
	restored, rErr := m.restoreImport(r.importFile, orig)
	switch {
	case restored:
		return true
	case errors.Is(rErr, fs.ErrExist):
		m.o.Log.Warn("kept the import file at staging path because a replacement exists", "image", r.Name, "reason", why, "staged", r.importFile)
	default:
		m.o.Log.Warn("kept the import file at staging path because it could not be restored", "image", r.Name, "reason", why, "staged", r.importFile, "error", rErr)
	}
	return false
}

// recoverImportsLocked runs once, before settings or blob restoration can
// drop records for staged files. Reattach pending imports, remove accepted
// copies and return interrupted imports to their original names.
func (m *Manager) recoverImportsLocked() {
	if m.recovered {
		return
	}
	m.recovered = true
	dir := filepath.Join(m.o.Dir, importDir)

	claimed := map[string]bool{}
	pending := map[string]bool{}
	var dirty bool

	// Pass 1: validate persisted staged metadata and reattach pending imports.
	for _, r := range m.kept.Results {
		if r.Staged == nil {
			continue
		}
		if r.Report.Build != "" || r.Report.Error != "" || r.Report.Manifest == nil {
			m.o.Log.Warn("ignoring staged import metadata on non-import result", "image", r.Name)
			r.Staged = nil
			dirty = true
			continue
		}
		base, stamp, ok := r.Staged.validate(r.Name)
		if !ok {
			m.o.Log.Warn("ignoring invalid staged import metadata", "image", r.Name)
			r.Staged = nil
			dirty = true
			continue
		}
		if r.ID != "" {
			continue
		}
		if pending[base] {
			m.o.Log.Warn("ignoring duplicate pending staged import metadata", "image", r.Name, "staged", base)
			r.Staged = nil
			dirty = true
			continue
		}
		stagedPath := filepath.Join(dir, base)
		info, err := os.Lstat(stagedPath)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			r.Staged = nil
			dirty = true
		case err != nil:
			claimed[base] = true
			m.o.Log.Warn("cannot inspect pending staged import file", "image", r.Name, "staged", stagedPath, "error", err)
		default:
			curStamp, sOK := stampFile(stagedPath, info)
			if !sOK || !stamp.same(curStamp) {
				claimed[base] = true
				r.Staged = nil
				dirty = true
				m.o.Log.Warn("ignoring pending staged import file whose identity changed", "image", r.Name, "staged", stagedPath)
				continue
			}
			r.importFile = stagedPath
			r.importStamp = stamp
			r.importStaged = true
			m.imported[r.Name] = stamp
			claimed[base] = true
			pending[base] = true
		}
	}

	// Pass 2: clean accepted leftover staged files not claimed by a pending result.
	for _, r := range m.kept.Results {
		if r.Staged == nil || r.ID == "" {
			continue
		}
		base, stamp, ok := r.Staged.validate(r.Name)
		if !ok {
			r.Staged = nil
			dirty = true
			continue
		}
		if pending[base] {
			m.o.Log.Warn("not removing staged import file claimed by a pending result", "image", r.Name, "staged", base)
			r.Staged = nil
			dirty = true
			continue
		}
		claimed[base] = true
		stagedPath := filepath.Join(dir, base)
		if m.removeImportFile(stagedPath, stamp, true) {
			r.importFile, r.importStamp, r.importStaged, r.Staged = "", fileStamp{}, false, nil
			dirty = true
		} else {
			r.importFile, r.importStamp, r.importStaged = stagedPath, stamp, true
		}
	}

	if dirty {
		_ = m.save()
	}

	// Pass 3: restore any orphaned staged import files.
	files, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			m.o.Log.Warn("cannot scan import directory for recovery", "error", err)
		}
		return
	}
	for _, f := range files {
		if claimed[f.Name()] {
			continue
		}
		name, ok := parseClaimName(f.Name())
		if !ok {
			continue
		}
		info, err := f.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		staged := filepath.Join(dir, f.Name())
		orig := filepath.Join(dir, name)
		restored, rErr := m.restoreImport(staged, orig)
		switch {
		case restored:
			m.o.Log.Info("recovered an interrupted import file", "image", name)
		case errors.Is(rErr, fs.ErrExist):
			m.o.Log.Warn("kept an interrupted import file at staging path because a replacement exists", "image", name, "staged", staged)
		default:
			m.o.Log.Warn("cannot recover an interrupted import file", "image", name, "staged", staged, "error", rErr)
		}
	}
}

// removeImport removes an imported source file only if it is still the exact
// regular file that was processed. It atomically claims the path into a
// private staging name before removing it so a concurrent replacement at path
// is never unlinked.
func (m *Manager) removeImport(path string, expected fileStamp) {
	_ = m.removeImportFile(path, expected, false)
}

// removeImportFile verifies identity and atomically claims path before
// unlinking it. It returns true when path is removed, already gone, or no
// longer matches expected (so callers stop tracking unrelated replacements).
// It returns false on transient filesystem errors so cleanup can be retried.
func (m *Manager) removeImportFile(path string, expected fileStamp, staged bool) bool {
	if path == "" {
		return true
	}
	base := filepath.Base(path)
	claimBase := base
	if staged {
		origName, ok := parseClaimName(base)
		if !ok || filepath.Clean(path) != filepath.Join(m.o.Dir, importDir, base) {
			m.o.Log.Warn("ignoring invalid staged import path during cleanup", "staged", path)
			return true
		}
		claimBase = origName
	}
	cur, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true
		}
		m.o.Log.Warn("cannot remove an imported file", "error", err)
		return false
	}
	if stamp, ok := stampFile(path, cur); !ok || !expected.same(stamp) {
		return true
	}
	claim, err := newClaimName(claimBase)
	if err != nil {
		m.o.Log.Warn("cannot remove an imported file", "error", err)
		return false
	}
	claimPath := filepath.Join(filepath.Dir(path), claim)
	if err := os.Rename(path, claimPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true
		}
		m.o.Log.Warn("cannot remove an imported file", "error", err)
		return false
	}
	got, err := os.Lstat(claimPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true
		}
		m.o.Log.Warn("cannot inspect a claimed imported file", "error", err)
		return false
	}
	if stamp, ok := stampFile(claimPath, got); !ok || !expected.same(stamp) {
		if restored, rErr := m.restoreImport(claimPath, path); !restored {
			m.o.Log.Warn("kept replaced import file at staging path", "staged", claimPath, "path", path, "error", rErr)
		}
		return true
	}
	if err := os.Remove(claimPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		m.o.Log.Warn("cannot remove a staged imported file", "error", err)
		if restored, rErr := m.restoreImport(claimPath, path); !restored {
			m.o.Log.Warn("cannot restore staged imported file after failed remove", "staged", claimPath, "path", path, "error", rErr)
		}
		return false
	}
	return true
}

// take turns a file from Dir/import into a blob and keeps the result for the
// server.
func (m *Manager) take(ctx context.Context, name string) {
	defer func() {
		m.mu.Lock()
		m.importing = false
		m.mu.Unlock()
	}()
	orig := filepath.Join(m.o.Dir, importDir, name)
	m.mu.Lock()
	spec := m.wanted(name)
	m.mu.Unlock()
	if spec == nil {
		return
	}
	staged, stamp, ok := m.claimImport(name, orig)
	if !ok {
		return
	}
	restore := func(why string) {
		restored, rErr := m.restoreImport(staged, orig)
		switch {
		case restored:
			m.o.Log.Info("kept the imported file for another try", "image", name, "reason", why)
		case errors.Is(rErr, fs.ErrExist):
			m.o.Log.Warn("kept the imported file at staging path because a replacement exists", "image", name, "reason", why, "staged", staged)
		default:
			m.o.Log.Warn("kept the imported file at staging path because it could not be restored", "image", name, "reason", why, "staged", staged, "error", rErr)
		}
	}
	m.say(name, "building", "Preparing the imported image.")
	man, release, err := m.convert(ctx, *spec, staged)
	switch {
	case ctx.Err() != nil:
		if release != nil {
			release()
		}
		restore("interrupted")
		return // the next process takes it
	case err != nil:
		if release != nil {
			release()
		}
		m.o.Log.Error("cannot import an image", "image", name, "error", err)
		m.say(name, "failed", "The import failed: "+err.Error())
		restore("import failed")
		return
	default:
		r := &result{
			Name:         name,
			Report:       api.ImageBuiltRequest{Manifest: man},
			Staged:       newStagedImport(filepath.Base(staged), stamp),
			release:      release,
			importFile:   staged,
			importStamp:  stamp,
			importStaged: true,
		}
		if err := m.finishImport(r, orig); err != nil {
			m.o.Log.Warn("keeping the imported file because the image record could not be saved", "image", name, "error", err)
			return
		}
	}
}

func (m *Manager) convert(ctx context.Context, spec api.ImageSpec, file string) (*api.ImageManifest, func(), error) {
	info, err := standalone(file)
	if err != nil {
		return nil, nil, err
	}
	if info.Size <= 0 || info.Size > maxImportDiskGiB<<30 {
		return nil, nil, fmt.Errorf("%s: virtual disk size %s must be positive and at most %d GiB", file, config.Bytes(info.Size), maxImportDiskGiB)
	}
	format := disk.QCOW2
	if spec.Platform.OS == api.Windows {
		format = disk.VHDX
	}
	convertCtx, cancel := context.WithTimeout(ctx, importConvertTimeout)
	defer cancel()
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
		opts := disk.ConvertOptions{
			MaxLogicalSize: maxImportDiskGiB << 30,
			RejectBacking:  true,
			CheckSpace: func(written, needed int64) error {
				return m.fit(func() error { return enoughForWrite(m.o.Blobs.Space, m.o.Dir, written, needed) })
			},
		}
		if err := disk.ConvertWithOptions(convertCtx, to, format, file, opts); err != nil {
			return nil, nil, err
		}
		file = to
	} else if err := disk.Validate(convertCtx, file); err != nil {
		return nil, nil, err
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

// enoughForWrite checks both current free space and total usable filesystem
// capacity against an in-progress conversion write.
func enoughForWrite(space func(dir string) (hostinfo.Disk, error), dir string, written, needed int64) error {
	d, err := space(dir)
	if err != nil {
		return err
	}
	reserve := hostinfo.DiskReserve(d.Total)
	usable := max(d.Total-reserve, 0)
	if needed > usable || written > usable-needed {
		return fmt.Errorf("%w on the disk of %s: this would write %s, exceeding the usable capacity of %s besides a reserve of %s; delete something, or move data_dir to a larger disk",
			blob.ErrFull, dir, config.Bytes(written+needed), config.Bytes(usable), config.Bytes(reserve))
	}
	if free := max(d.Free-reserve, 0); free < needed {
		return fmt.Errorf("%w on the disk of %s: this takes %s, and %s are left besides a reserve of %s; delete something, or move data_dir to a larger disk",
			blob.ErrFull, dir, config.Bytes(needed), config.Bytes(free), config.Bytes(reserve))
	}
	return nil
}
