//go:build unix

package private

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// CheckDir validates path without creating directories or changing permissions.
// It rejects empty paths, the filesystem root, and aliases that resolve to it.
func CheckDir(path string) error {
	if path == "" {
		return &os.PathError{Op: "protect", Path: path, Err: fs.ErrInvalid}
	}
	return checkNotRoot(path)
}

func rootError(path string) error {
	return &os.PathError{
		Op:   "protect",
		Path: path,
		Err:  errors.New("refusing to change permissions on the filesystem root; choose a subdirectory"),
	}
}

func checkNotRootInfo(path string, info fs.FileInfo) error {
	root, err := os.Stat("/")
	if err != nil {
		return err
	}
	if os.SameFile(info, root) {
		return rootError(path)
	}
	return nil
}

func checkNotRootStat(path string, st *unix.Stat_t) error {
	var root unix.Stat_t
	if err := unix.Stat("/", &root); err != nil {
		return err
	}
	if st.Dev == root.Dev && st.Ino == root.Ino {
		return rootError(path)
	}
	return nil
}

func checkNotRoot(path string) error {
	if path == "" {
		return nil
	}
	if abs, err := filepath.Abs(path); err == nil && abs == "/" {
		return rootError(path)
	}
	info, err := os.Stat(path)
	if err == nil {
		return checkNotRootInfo(path, info)
	}
	if errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// If path does not exist yet and contains "..", an alias prefix (such as a
	// symlink to "/") followed by a missing directory and ".." still collapses
	// to the root once Dir creates the intermediate directory.
	if alias, err := aliasCollapsesToRoot(path); err != nil {
		return err
	} else if alias {
		return rootError(path)
	}
	return nil
}

func aliasCollapsesToRoot(path string) (bool, error) {
	if !strings.Contains(path, "..") {
		return false, nil
	}
	raw := path
	if !filepath.IsAbs(raw) {
		wd, err := os.Getwd()
		if err != nil {
			return false, err
		}
		raw = wd + "/" + raw
	}
	var parts []string
	for _, seg := range strings.Split(raw, "/") {
		if seg != "" {
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 {
		return true, nil
	}
	for i := len(parts); i >= 1; i-- {
		prefix := "/" + strings.Join(parts[:i], "/")
		resolved, err := filepath.EvalSymlinks(prefix)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return false, err
		}
		rest := parts[i:]
		candidate := filepath.Clean(filepath.Join(append([]string{resolved}, rest...)...))
		if candidate == "/" {
			return true, nil
		}
		if info, err := os.Stat(candidate); err == nil {
			root, err := os.Stat("/")
			if err != nil {
				return false, err
			}
			return os.SameFile(info, root), nil
		}
		return false, nil
	}
	return false, nil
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

func splitRawPath(path string) ([]string, error) {
	if path == "" || strings.ContainsRune(path, 0) {
		return nil, &os.PathError{Op: "open", Path: path, Err: fs.ErrInvalid}
	}
	raw := path
	if !strings.HasPrefix(raw, "/") {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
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
	return parts, nil
}

func openDirAt(parentFD int, seg string) (int, error) {
	return unix.Openat(parentFD, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func verifyDirFD(fd int, path string, euid uint32, allowRoot bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return &os.PathError{Op: "open", Path: path, Err: syscall.ENOTDIR}
	}
	if st.Uid != euid && !(allowRoot && st.Uid == 0) {
		return &os.PathError{Op: "protect", Path: path, Err: errors.New("directory belongs to an untrusted user")}
	}
	return nil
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
	if err := verifyDirFD(privFD, "/private", euid, true); err != nil {
		_ = unix.Close(privFD)
		return -1, -1, err
	}
	targetFD, err = openDirAt(privFD, seg)
	if err != nil {
		_ = unix.Close(privFD)
		return -1, -1, err
	}
	if err := verifyDirFD(targetFD, "/private/"+seg, euid, true); err != nil {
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

// openDirNoSymlink walks path from "/" using openat with O_NOFOLLOW, checking
// that every component is a real directory owned by the current user or root
// (except conventional macOS /var -> /private/var and /tmp -> /private/tmp).
// When create is true, missing intermediate directories are created with mode
// 0755 and the target directory with leafMode (via fchmod on the open fd).
func openDirNoSymlink(path string, create bool, leafMode uint32, allowRootOwner bool) (fd int, err error) {
	parts, err := splitRawPath(path)
	if err != nil {
		return -1, err
	}
	euid := uint32(os.Geteuid())
	rootFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: "/", Err: err}
	}
	stack := []dirEntry{{fd: rootFD, path: "/"}}
	defer func() {
		if err != nil {
			closeStack(stack)
		}
	}()
	if err = verifyDirFD(rootFD, "/", euid, len(parts) > 0 || allowRootOwner); err != nil {
		return -1, err
	}
	createdAny := false
	for i, seg := range parts {
		cur := stack[len(stack)-1]
		if seg == ".." {
			if createdAny {
				return -1, &os.PathError{Op: "protect", Path: path, Err: errors.New("parent directory traversal (..) through a missing directory is not allowed")}
			}
			if len(stack) > 1 {
				_ = unix.Close(cur.fd)
				stack = stack[:len(stack)-1]
			}
			continue
		}
		isLast := i == len(parts)-1
		nextPath := joinUnix(cur.path, seg)
		allowRoot := !isLast || allowRootOwner
		childFD, openErr := openDirAt(cur.fd, seg)
		if errors.Is(openErr, unix.ELOOP) || (errors.Is(openErr, unix.ENOTDIR) && isSymlinkAt(cur.fd, seg)) {
			if cur.path == "/" {
				if privFD, targetFD, aliasErr := openAllowedRootAlias(cur.fd, seg, euid); aliasErr == nil {
					if isLast && !allowRootOwner {
						_ = unix.Close(targetFD)
						_ = unix.Close(privFD)
						return -1, &os.PathError{Op: "protect", Path: nextPath, Err: errors.New("directory belongs to an untrusted user")}
					}
					stack = append(stack, dirEntry{fd: privFD, path: "/private"}, dirEntry{fd: targetFD, path: "/private/" + seg})
					continue
				}
			}
			return -1, &os.PathError{Op: "open", Path: nextPath, Err: errors.New("symlink is not allowed")}
		}
		if errors.Is(openErr, unix.ENOENT) {
			if slices.Contains(parts[i+1:], "..") {
				return -1, &os.PathError{Op: "protect", Path: path, Err: errors.New("parent directory traversal (..) through a missing directory is not allowed")}
			}
			if !create {
				return -1, &os.PathError{Op: "open", Path: nextPath, Err: fs.ErrNotExist}
			}
			mode := uint32(0o755)
			if isLast {
				mode = leafMode
			}
			created := true
			mkErr := unix.Mkdirat(cur.fd, seg, mode)
			if errors.Is(mkErr, unix.EEXIST) {
				created = false
				mkErr = nil
			}
			if mkErr != nil {
				return -1, &os.PathError{Op: "mkdir", Path: nextPath, Err: mkErr}
			}
			childFD, openErr = openDirAt(cur.fd, seg)
			if errors.Is(openErr, unix.ELOOP) || (errors.Is(openErr, unix.ENOTDIR) && isSymlinkAt(cur.fd, seg)) {
				return -1, &os.PathError{Op: "open", Path: nextPath, Err: errors.New("symlink is not allowed")}
			}
			if openErr != nil {
				return -1, &os.PathError{Op: "open", Path: nextPath, Err: openErr}
			}
			if err = verifyDirFD(childFD, nextPath, euid, !created && allowRoot); err != nil {
				_ = unix.Close(childFD)
				return -1, err
			}
			if created {
				createdAny = true
				if err = unix.Fchmod(childFD, mode); err != nil {
					_ = unix.Close(childFD)
					return -1, &os.PathError{Op: "chmod", Path: nextPath, Err: err}
				}
			}
			stack = append(stack, dirEntry{fd: childFD, path: nextPath})
			continue
		}
		if openErr != nil {
			return -1, &os.PathError{Op: "open", Path: nextPath, Err: openErr}
		}
		if err = verifyDirFD(childFD, nextPath, euid, allowRoot); err != nil {
			_ = unix.Close(childFD)
			return -1, err
		}
		stack = append(stack, dirEntry{fd: childFD, path: nextPath})
	}
	leaf := stack[len(stack)-1].fd
	closeStack(stack[:len(stack)-1])
	return leaf, nil
}

// CheckDirCreation verifies the existing components with the same ownership
// and link checks as Dir, without creating missing directories. Dir rechecks
// the path when it actually creates it.
func CheckDirCreation(path string) error {
	if err := checkNotRoot(path); err != nil {
		return err
	}
	fd, err := openDirNoSymlink(path, false, 0, true)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return checkNotRootStat(path, &st)
}

// Dir makes a directory for the current user only, unless it exists. If those above
// it are missing as well, everybody may enter them, whatever the umask says: other
// accounts may get directories of their own there.
func Dir(path string) error {
	if err := checkNotRoot(path); err != nil {
		return err
	}
	fd, err := openDirNoSymlink(path, true, 0o700, true)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return checkNotRootStat(path, &st)
}

// Own is like Dir, but for a directory that nobody else has anything to do with. One
// that exists loses the rights that others had.
func Own(path string) error {
	if err := checkNotRoot(path); err != nil {
		return err
	}
	fd, err := openDirNoSymlink(path, true, 0o700, false)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if err := checkNotRootStat(path, &st); err != nil {
		return err
	}
	if st.Uid != uint32(os.Geteuid()) {
		return &os.PathError{Op: "protect", Path: path, Err: errors.New("directory belongs to an untrusted user")}
	}
	if st.Mode&0o077 == 0 {
		return nil
	}
	if err := unix.Fchmod(fd, 0o700); err != nil {
		return &os.PathError{Op: "chmod", Path: path, Err: err}
	}
	return nil
}

// Ensure is like Own on Unix. On Windows, an existing directory is validated
// without modifying its ACL so service permissions for service are preserved.
func Ensure(path, _ string) error {
	return Own(path)
}

func replace(from, to string) error { return os.Rename(from, to) }
