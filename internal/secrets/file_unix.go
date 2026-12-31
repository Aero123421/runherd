//go:build unix

package secrets

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const maxKeyFileSize = 64 << 10

type dirEntry struct {
	fd   int
	path string
}

func closeStack(stack []dirEntry) {
	for i := len(stack) - 1; i >= 0; i-- {
		_ = unix.Close(stack[i].fd)
	}
}

func joinUnix(base, seg string) string {
	if base == "/" {
		return "/" + seg
	}
	return base + "/" + seg
}

// isAllowedRootAlias reports whether a root-level symlink matches a conventional
// macOS alias (/var -> /private/var or /tmp -> /private/tmp).
func isAllowedRootAlias(goos, curPath, seg, target string) bool {
	if goos != "darwin" || curPath != "/" {
		return false
	}
	if seg != "var" && seg != "tmp" {
		return false
	}
	return target == "private/"+seg || target == "/private/"+seg
}

func readlinkAt(parentFD int, seg string) (string, error) {
	buf := make([]byte, 256)
	for {
		n, err := unix.Readlinkat(parentFD, seg, buf)
		if err != nil {
			return "", err
		}
		if n < len(buf) {
			return string(buf[:n]), nil
		}
		if len(buf) >= 4096 {
			return "", errors.New("symlink target too long")
		}
		buf = make([]byte, len(buf)*2)
	}
}

func openDirAt(parentFD int, seg string) (int, error) {
	return unix.Openat(parentFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func verifyParentFD(fd int, path string, euid uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return &os.PathError{Op: "open", Path: path, Err: syscall.ENOTDIR}
	}
	if st.Uid != euid && st.Uid != 0 {
		return &os.PathError{Op: "open", Path: path, Err: errors.New("directory belongs to an untrusted user")}
	}
	return nil
}

func openAllowedRootAlias(rootFD int, seg string, euid uint32) (privFD, targetFD int, err error) {
	var st unix.Stat_t
	if err := unix.Fstatat(rootFD, seg, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return -1, -1, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFLNK || st.Uid != 0 {
		return -1, -1, unix.ELOOP
	}
	target, err := readlinkAt(rootFD, seg)
	if err != nil {
		return -1, -1, err
	}
	if !isAllowedRootAlias(runtime.GOOS, "/", seg, target) {
		return -1, -1, unix.ELOOP
	}
	privFD, err = openDirAt(rootFD, "private")
	if err != nil {
		return -1, -1, err
	}
	if err := verifyParentFD(privFD, "/private", euid); err != nil {
		_ = unix.Close(privFD)
		return -1, -1, err
	}
	targetFD, err = openDirAt(privFD, seg)
	if err != nil {
		_ = unix.Close(privFD)
		return -1, -1, err
	}
	if err := verifyParentFD(targetFD, "/private/"+seg, euid); err != nil {
		_ = unix.Close(targetFD)
		_ = unix.Close(privFD)
		return -1, -1, err
	}
	return privFD, targetFD, nil
}

func isSymlinkAt(parentFD int, seg string) bool {
	var st unix.Stat_t
	return unix.Fstatat(parentFD, seg, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK
}

// openParentNoSymlink opens the parent directory of path without following
// symlinks (except conventional macOS /var -> /private/var and /tmp -> /private/tmp)
// and verifies every ancestor is owned by the current user or root.
func openParentNoSymlink(path string) (parentFD int, base string, err error) {
	if path == "" || strings.ContainsRune(path, 0) || strings.HasSuffix(path, "/") {
		return -1, "", &os.PathError{Op: "open", Path: path, Err: fs.ErrInvalid}
	}
	raw := path
	if !strings.HasPrefix(raw, "/") {
		wd, err := os.Getwd()
		if err != nil {
			return -1, "", err
		}
		raw = wd + "/" + raw
	}
	var parts []string
	for _, seg := range strings.Split(raw, "/") {
		if seg == "" || seg == "." {
			continue
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return -1, "", &os.PathError{Op: "open", Path: path, Err: fs.ErrInvalid}
	}
	base = parts[len(parts)-1]
	if base == "" || base == "." || base == ".." {
		return -1, "", &os.PathError{Op: "open", Path: path, Err: fs.ErrInvalid}
	}
	dirParts := parts[:len(parts)-1]
	euid := uint32(os.Geteuid())
	rootFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", &os.PathError{Op: "open", Path: "/", Err: err}
	}
	stack := []dirEntry{{fd: rootFD, path: "/"}}
	defer func() {
		if err != nil {
			closeStack(stack)
		}
	}()
	if err = verifyParentFD(rootFD, "/", euid); err != nil {
		return -1, "", err
	}
	for _, seg := range dirParts {
		cur := stack[len(stack)-1]
		if seg == ".." {
			if len(stack) > 1 {
				_ = unix.Close(cur.fd)
				stack = stack[:len(stack)-1]
			}
			continue
		}
		nextPath := joinUnix(cur.path, seg)
		childFD, openErr := openDirAt(cur.fd, seg)
		if errors.Is(openErr, unix.ELOOP) || (errors.Is(openErr, unix.ENOTDIR) && isSymlinkAt(cur.fd, seg)) {
			if cur.path == "/" {
				if privFD, targetFD, aliasErr := openAllowedRootAlias(cur.fd, seg, euid); aliasErr == nil {
					stack = append(stack, dirEntry{fd: privFD, path: "/private"}, dirEntry{fd: targetFD, path: "/private/" + seg})
					continue
				}
			}
			return -1, "", &os.PathError{Op: "open", Path: nextPath, Err: errors.New("symlink is not allowed")}
		}
		if errors.Is(openErr, unix.ENOENT) {
			return -1, "", &os.PathError{Op: "open", Path: nextPath, Err: fs.ErrNotExist}
		}
		if openErr != nil {
			return -1, "", &os.PathError{Op: "open", Path: nextPath, Err: openErr}
		}
		if err = verifyParentFD(childFD, nextPath, euid); err != nil {
			_ = unix.Close(childFD)
			return -1, "", err
		}
		stack = append(stack, dirEntry{fd: childFD, path: nextPath})
	}
	parentFD = stack[len(stack)-1].fd
	closeStack(stack[:len(stack)-1])
	return parentFD, base, nil
}

func inGroup(gid uint32) bool {
	if uint32(os.Getegid()) == gid {
		return true
	}
	groups, err := os.Getgroups()
	if err != nil {
		return false
	}
	for _, g := range groups {
		if uint32(g) == gid {
			return true
		}
	}
	return false
}

// isPermittedRootGroupRead reports whether st describes a Linux root-managed
// service-group-readable key file (as configured by service letRead:
// root:<service-group> 0640 or 0440 in a root-owned non-group/world-writable dir).
func isPermittedRootGroupRead(goos string, parentSt, fileSt unix.Stat_t, euid uint32, memberOfGroup bool) bool {
	if goos != "linux" {
		return false
	}
	if fileSt.Uid != 0 || fileSt.Gid == 0 {
		return false
	}
	perm := fileSt.Mode & 0o777
	if perm&0o037 != 0 || perm&0o040 == 0 {
		return false
	}
	if parentSt.Uid != 0 || parentSt.Mode&0o022 != 0 {
		return false
	}
	return euid == 0 || memberOfGroup
}

func verifyKeyFileStat(path string, parentSt, st unix.Stat_t, euid uint32) error {
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("%s must be a regular file", path)
	}
	perm := st.Mode & 0o777
	if st.Uid == euid && perm&0o077 == 0 {
		return nil
	}
	if isPermittedRootGroupRead(runtime.GOOS, parentSt, st, euid, inGroup(st.Gid)) {
		return nil
	}
	return fmt.Errorf("%s has insecure ownership or permissions (uid %d, gid %d, mode %04o)", path, st.Uid, st.Gid, perm)
}

func readKeyFile(path string) ([]byte, error) {
	parentFD, base, err := openParentNoSymlink(path)
	if err != nil {
		return nil, err
	}
	defer unix.Close(parentFD)
	var parentSt unix.Stat_t
	if err := unix.Fstat(parentFD, &parentSt); err != nil {
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	fd, err := unix.Openat(parentFD, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, fmt.Errorf("%s must not be a symlink", path)
	}
	if errors.Is(err, unix.ENOENT) {
		return nil, &os.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	if errors.Is(err, unix.EISDIR) {
		return nil, fmt.Errorf("%s must be a regular file", path)
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if err := verifyKeyFileStat(path, parentSt, st, uint32(os.Geteuid())); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxKeyFileSize {
		return nil, fmt.Errorf("%s is too large", path)
	}
	return data, nil
}

func writeKeyFile(path string, data []byte) error {
	parentFD, base, err := openParentNoSymlink(path)
	if err != nil {
		return err
	}
	defer unix.Close(parentFD)
	return writeKeyFileAt(parentFD, base, path, data, -1, -1)
}

// CreateServiceKey creates the default key in the private data directory
// already opened and verified by setup. The directory may already belong to
// the service account. Assign the new file using the same descriptor we wrote.
func CreateServiceKey(dirFD, uid, gid int) error {
	_, data := newKey()
	return writeKeyFileAt(dirFD, "master.key", "master.key", data, uid, gid)
}

func writeKeyFileAt(parentFD int, base, path string, data []byte, uid, gid int) error {
	fd, err := unix.Openat(parentFD, base, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if errors.Is(err, unix.ELOOP) {
		return fmt.Errorf("%s must not be a symlink", path)
	}
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		_ = unix.Unlinkat(parentFD, base, 0)
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != uint32(os.Geteuid()) {
		_ = unix.Close(fd)
		_ = unix.Unlinkat(parentFD, base, 0)
		return fmt.Errorf("%s has unexpected file type or owner", path)
	}
	if err := unix.Fchmod(fd, 0o600); err != nil {
		_ = unix.Close(fd)
		_ = unix.Unlinkat(parentFD, base, 0)
		return &os.PathError{Op: "chmod", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	_, err = f.Write(data)
	if err == nil && uid >= 0 {
		err = f.Chown(uid, gid)
	}
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		_ = unix.Unlinkat(parentFD, base, 0)
		return err
	}
	return nil
}
