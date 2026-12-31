//go:build unix

package private

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// Dir makes a directory for the current user only, unless it exists. If those above
// it are missing as well, everybody may enter them, whatever the umask says: other
// accounts may get directories of their own there.
func Dir(path string) error {
	var above []string
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		above = append(above, p)
	}
	err := os.MkdirAll(path, 0o700)
	for _, p := range above {
		if e := os.Chmod(p, 0o755); err == nil {
			err = e
		}
	}
	return err
}

// Own is like Dir, but for a directory that nobody else has anything to do with. One
// that exists loses the rights that others had.
func Own(path string) error {
	if err := checkNotRoot(path); err != nil {
		return err
	}
	if err := Dir(path); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := checkNotRootInfo(path, info); err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 == 0 {
		return nil
	}
	return os.Chmod(path, 0o700)
}

// Ensure is like Own on Unix. On Windows, an existing directory is validated
// without modifying its ACL so service permissions for service are preserved.
func Ensure(path, _ string) error {
	return Own(path)
}

func replace(from, to string) error { return os.Rename(from, to) }
