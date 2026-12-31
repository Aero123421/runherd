//go:build !darwin && !windows

package service

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// placedBinary tracks a binary placed by placeFileManaged so a later install
// failure can restore the previous binary (or remove the newly created one)
// only if the target file still matches what this call placed.
type placedBinary struct {
	dir         string
	name        string
	path        string
	bakName     string
	dev         uint64
	ino         uint64
	verifyOwner bool
	ownerUID    uint32
	managed     bool
}

func (p *placedBinary) commit() error {
	if p == nil || !p.managed {
		return nil
	}
	if p.bakName != "" {
		dirFD, err := openDirChain(p.dir, 0o755, false, p.verifyOwner, p.ownerUID)
		if err != nil {
			return err
		}
		err = unix.Unlinkat(dirFD, p.bakName, 0)
		if err != nil && !errors.Is(err, unix.ENOENT) {
			_ = unix.Close(dirFD)
			return &os.PathError{Op: "remove backup", Path: filepath.Join(p.dir, p.bakName), Err: err}
		}
		_ = unix.Fsync(dirFD)
		_ = unix.Close(dirFD)
		p.bakName = ""
	}
	p.managed = false
	return nil
}

func (p *placedBinary) rollback() error {
	if p == nil || !p.managed {
		return nil
	}
	dirFD, err := openDirChain(p.dir, 0o755, false, p.verifyOwner, p.ownerUID)
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)

	var curStat unix.Stat_t
	err = unix.Fstatat(dirFD, p.name, &curStat, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil {
		// Target disappeared or is unreadable; keep the backup intact and do
		// not blindly overwrite or delete.
		return &os.PathError{Op: "stat", Path: p.path, Err: err}
	}
	if uint64(curStat.Dev) != p.dev || uint64(curStat.Ino) != p.ino {
		// Another process replaced the binary; leave it alone and drop our backup.
		if p.bakName != "" {
			_ = unix.Unlinkat(dirFD, p.bakName, 0)
			_ = unix.Fsync(dirFD)
			p.bakName = ""
		}
		p.managed = false
		return fmt.Errorf("%s changed externally; refusing to roll back", p.path)
	}
	if p.bakName != "" {
		if err := unix.Renameat(dirFD, p.bakName, dirFD, p.name); err != nil {
			return &os.PathError{Op: "restore", Path: p.path, Err: err}
		}
		p.bakName = ""
	} else {
		if err := unix.Unlinkat(dirFD, p.name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return &os.PathError{Op: "remove", Path: p.path, Err: err}
		}
	}
	_ = unix.Fsync(dirFD)
	p.managed = false
	return nil
}

// openDirChain opens (and optionally creates) dir component-by-component using
// openat(O_NOFOLLOW) so symlinks are never traversed. Newly created directories
// receive perm via fchmod regardless of umask. When verifyOwner is true, every
// directory in the chain must be owned by ownerUID and must not be group- or
// world-writable.
func openDirChain(dir string, perm fs.FileMode, create, verifyOwner bool, ownerUID uint32) (int, error) {
	if dir == "" || !filepath.IsAbs(dir) || strings.ContainsRune(dir, 0) {
		return -1, fmt.Errorf("install directory %q must be a valid absolute path", dir)
	}
	rawParts := strings.Split(dir, "/")[1:]
	parts := make([]string, 0, len(rawParts))
	for _, part := range rawParts {
		if part == "" {
			continue
		}
		if part == ".." || (verifyOwner && part == ".") {
			return -1, fmt.Errorf("install directory %q contains unsafe path component %q", dir, part)
		}
		if part == "." {
			continue
		}
		parts = append(parts, part)
	}

	curFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: "/", Err: err}
	}
	if err := checkDirFD(curFD, "/", verifyOwner, ownerUID); err != nil {
		_ = unix.Close(curFD)
		return -1, err
	}

	prefix := "/"
	for _, part := range parts {
		nextPath := filepath.Join(prefix, part)
		nextFD, err := unix.Openat(curFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) && create {
			created := true
			if mkErr := unix.Mkdirat(curFD, part, uint32(perm)); mkErr != nil {
				if !errors.Is(mkErr, unix.EEXIST) {
					_ = unix.Close(curFD)
					return -1, &os.PathError{Op: "mkdir", Path: nextPath, Err: mkErr}
				}
				created = false
			}
			nextFD, err = unix.Openat(curFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				_ = unix.Close(curFD)
				return -1, &os.PathError{Op: "open", Path: nextPath, Err: err}
			}
			if created {
				if chErr := unix.Fchmod(nextFD, uint32(perm)); chErr != nil {
					_ = unix.Close(nextFD)
					_ = unix.Close(curFD)
					return -1, &os.PathError{Op: "chmod", Path: nextPath, Err: chErr}
				}
				_ = unix.Fsync(curFD)
			}
		} else if err != nil {
			_ = unix.Close(curFD)
			return -1, &os.PathError{Op: "open", Path: nextPath, Err: err}
		}
		if err := checkDirFD(nextFD, nextPath, verifyOwner, ownerUID); err != nil {
			_ = unix.Close(nextFD)
			_ = unix.Close(curFD)
			return -1, err
		}
		_ = unix.Close(curFD)
		curFD = nextFD
		prefix = nextPath
	}
	return curFD, nil
}

func checkDirFD(fd int, path string, verifyOwner bool, ownerUID uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%s is not a directory", path)
	}
	if verifyOwner {
		if st.Uid != ownerUID {
			return fmt.Errorf("%s is owned by uid %d, want %d", path, st.Uid, ownerUID)
		}
		if st.Mode&0o022 != 0 {
			return fmt.Errorf("%s is writable by group or others (mode %#o)", path, st.Mode&0o7777)
		}
	}
	return nil
}

func placeFile(self, dir, name string) (string, error) {
	p, err := placeFileManaged(self, dir, name, false, 0, false)
	if err != nil {
		return "", err
	}
	return p.path, nil
}

func placeFileManaged(self, dir, name string, verifyOwner bool, ownerUID uint32, keepBackup bool) (*placedBinary, error) {
	if err := validatePlaceTarget(dir, name); err != nil {
		return nil, err
	}
	dirFD, err := openDirChain(dir, 0o755, true, verifyOwner, ownerUID)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dirFD)

	src, err := os.Open(self)
	if err != nil {
		return nil, err
	}
	defer src.Close()

	var tmpName string
	var tmp *os.File
	for range 5 {
		tok, err := randomToken()
		if err != nil {
			return nil, err
		}
		candidate := ".runherd." + tok + ".tmp"
		fd, err := unix.Openat(dirFD, candidate, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return nil, &os.PathError{Op: "create", Path: filepath.Join(dir, candidate), Err: err}
		}
		tmpName, tmp = candidate, os.NewFile(uintptr(fd), filepath.Join(dir, candidate))
		break
	}
	if tmp == nil {
		return nil, errors.New("could not create a unique temporary file")
	}

	var bakName string
	renamed := false
	defer func() {
		if !renamed {
			_ = unix.Unlinkat(dirFD, tmpName, 0)
			if bakName != "" {
				_ = unix.Unlinkat(dirFD, bakName, 0)
			}
		}
	}()

	var placedStat unix.Stat_t
	_, err = copyVerified(tmp, src)
	if err == nil {
		// Apply final permissions on the open fd so umask and path races cannot interfere.
		err = tmp.Chmod(0o755)
	}
	if err == nil {
		info, statErr := tmp.Stat()
		if statErr != nil {
			err = statErr
		} else if !info.Mode().IsRegular() || info.Mode().Perm() != 0o755 {
			err = fmt.Errorf("staged executable mode is %#o, want 0755", info.Mode().Perm())
		}
	}
	if err == nil {
		err = unix.Fstat(int(tmp.Fd()), &placedStat)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}

	if keepBackup {
		var oldStat unix.Stat_t
		err := unix.Fstatat(dirFD, name, &oldStat, unix.AT_SYMLINK_NOFOLLOW)
		if err == nil && oldStat.Mode&unix.S_IFMT == unix.S_IFREG {
			for range 5 {
				tok, terr := randomToken()
				if terr != nil {
					return nil, terr
				}
				candidate := ".runherd." + tok + ".bak"
				lerr := unix.Linkat(dirFD, name, dirFD, candidate, 0)
				if errors.Is(lerr, unix.EEXIST) {
					continue
				}
				if lerr != nil {
					return nil, &os.PathError{Op: "backup", Path: filepath.Join(dir, name), Err: lerr}
				}
				bakName = candidate
				break
			}
			if bakName == "" {
				return nil, errors.New("could not create a unique backup link")
			}
		} else if err != nil && !errors.Is(err, unix.ENOENT) {
			return nil, &os.PathError{Op: "stat", Path: filepath.Join(dir, name), Err: err}
		}
	}

	// POSIX rename replaces name atomically without ever leaving the target missing.
	if err := unix.Renameat(dirFD, tmpName, dirFD, name); err != nil {
		return nil, &os.PathError{Op: "rename", Path: filepath.Join(dir, name), Err: err}
	}
	renamed = true
	_ = unix.Fsync(dirFD)

	return &placedBinary{
		dir:         dir,
		name:        name,
		path:        filepath.Join(dir, name),
		bakName:     bakName,
		dev:         uint64(placedStat.Dev),
		ino:         uint64(placedStat.Ino),
		verifyOwner: verifyOwner,
		ownerUID:    ownerUID,
		managed:     keepBackup,
	}, nil
}
