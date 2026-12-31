//go:build unix

package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/secrets"
)

type setupDir struct {
	fd      int
	path    string
	created bool
	handoff bool
}

func (d *setupDir) createKey(owner *SetupOwner) error {
	return secrets.CreateServiceKey(d.fd, owner.UID, owner.GID)
}

func (d *setupDir) close() {
	if d != nil && d.fd >= 0 {
		_ = unix.Close(d.fd)
		d.fd = -1
	}
}

func (d *setupDir) chown(owner *SetupOwner) error {
	if d == nil || owner == nil || !d.handoff {
		return nil
	}
	if err := unix.Fchown(d.fd, owner.UID, owner.GID); err != nil {
		return &os.PathError{Op: "chown", Path: d.path, Err: err}
	}
	return nil
}

func openSetupDir(path string, owner *SetupOwner) (res *setupDir, err error) {
	if path == "" || strings.ContainsRune(path, 0) || !filepath.IsAbs(path) {
		return nil, fmt.Errorf("data_dir %q must be an absolute path", path)
	}
	var parts []string
	for _, seg := range strings.Split(path, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return nil, &os.PathError{Op: "protect", Path: path, Err: errors.New("parent directory traversal (..) is not allowed")}
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return nil, &os.PathError{Op: "protect", Path: path, Err: errors.New("refusing to use the root directory")}
	}
	euid := uint32(os.Geteuid())
	targetUID := uint32(owner.UID)
	curFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: "/", Err: err}
	}
	defer func() {
		if err != nil && curFD >= 0 {
			_ = unix.Close(curFD)
		}
	}()
	if err = verifyAncestorFD(curFD, "/", euid); err != nil {
		return nil, err
	}
	curPath := "/"
	for i, seg := range parts {
		isLast := i == len(parts)-1
		nextPath := filepath.Join(curPath, seg)
		childFD, openErr := openDirAtNoFollow(curFD, seg)
		if errors.Is(openErr, unix.ELOOP) || (errors.Is(openErr, unix.ENOTDIR) && isSymlinkAt(curFD, seg)) {
			return nil, &os.PathError{Op: "open", Path: nextPath, Err: errors.New("symlink is not allowed")}
		}
		created := false
		if errors.Is(openErr, unix.ENOENT) {
			mode := uint32(0o755)
			if isLast {
				mode = 0o700
			}
			mkErr := unix.Mkdirat(curFD, seg, mode)
			if mkErr == nil {
				created = true
			} else if !errors.Is(mkErr, unix.EEXIST) {
				return nil, &os.PathError{Op: "mkdir", Path: nextPath, Err: mkErr}
			}
			childFD, openErr = openDirAtNoFollow(curFD, seg)
			if errors.Is(openErr, unix.ELOOP) || (errors.Is(openErr, unix.ENOTDIR) && isSymlinkAt(curFD, seg)) {
				return nil, &os.PathError{Op: "open", Path: nextPath, Err: errors.New("symlink is not allowed")}
			}
			if openErr != nil {
				return nil, &os.PathError{Op: "open", Path: nextPath, Err: openErr}
			}
			if created {
				if err = unix.Fchmod(childFD, mode); err != nil {
					_ = unix.Close(childFD)
					return nil, &os.PathError{Op: "chmod", Path: nextPath, Err: err}
				}
			}
		} else if openErr != nil {
			return nil, &os.PathError{Op: "open", Path: nextPath, Err: openErr}
		}
		if !isLast {
			if err = verifyAncestorFD(childFD, nextPath, euid); err != nil {
				_ = unix.Close(childFD)
				return nil, err
			}
			_ = unix.Close(curFD)
			curFD = childFD
			curPath = nextPath
			continue
		}
		var st unix.Stat_t
		if err = unix.Fstat(childFD, &st); err != nil {
			_ = unix.Close(childFD)
			return nil, &os.PathError{Op: "stat", Path: nextPath, Err: err}
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			_ = unix.Close(childFD)
			return nil, &os.PathError{Op: "open", Path: nextPath, Err: syscall.ENOTDIR}
		}
		var handoff bool
		switch {
		case created:
			if st.Uid != euid {
				_ = unix.Close(childFD)
				return nil, &os.PathError{Op: "protect", Path: nextPath, Err: errors.New("directory belongs to an untrusted user")}
			}
			handoff = true
		case st.Uid == targetUID:
			if st.Mode&0o077 != 0 {
				if err = unix.Fchmod(childFD, 0o700); err != nil {
					_ = unix.Close(childFD)
					return nil, &os.PathError{Op: "chmod", Path: nextPath, Err: err}
				}
			}
			handoff = false
		case st.Uid == euid && owner.AllowAdoptExisting:
			if st.Mode&0o077 != 0 {
				if err = unix.Fchmod(childFD, 0o700); err != nil {
					_ = unix.Close(childFD)
					return nil, &os.PathError{Op: "chmod", Path: nextPath, Err: err}
				}
			}
			handoff = true
		case st.Uid == euid:
			_ = unix.Close(childFD)
			name := owner.User
			if name == "" {
				name = fmt.Sprintf("uid %d", owner.UID)
			}
			return nil, fmt.Errorf("the server runs as the user %s, who does not own %s; refusing to adopt an existing directory. If nothing else uses that directory, run `sudo chown %s: %s`, or else choose another one", name, nextPath, name, nextPath)
		default:
			_ = unix.Close(childFD)
			return nil, &os.PathError{Op: "protect", Path: nextPath, Err: errors.New("directory belongs to an untrusted user")}
		}
		_ = unix.Close(curFD)
		curFD = -1
		return &setupDir{fd: childFD, path: nextPath, created: created, handoff: handoff}, nil
	}
	return nil, &os.PathError{Op: "open", Path: path, Err: fs.ErrInvalid}
}

func openDirAtNoFollow(parentFD int, seg string) (int, error) {
	return unix.Openat(parentFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func isSymlinkAt(parentFD int, seg string) bool {
	var st unix.Stat_t
	return unix.Fstatat(parentFD, seg, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK
}

func verifyAncestorFD(fd int, path string, euid uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return &os.PathError{Op: "open", Path: path, Err: syscall.ENOTDIR}
	}
	if st.Uid != euid && st.Uid != 0 {
		return &os.PathError{Op: "protect", Path: path, Err: errors.New("directory belongs to an untrusted user")}
	}
	return nil
}

func fchownRegularNoFollow(path string, owner *SetupOwner) error {
	if owner == nil {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err == nil {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || !ok || st.Nlink != 1 {
			err = fmt.Errorf("%s is not a standalone regular file", path)
		} else {
			err = f.Chown(owner.UID, owner.GID)
		}
	}
	return errors.Join(err, f.Close())
}
