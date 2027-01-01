package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	"github.com/Aero123421/runherd/internal/private"
)

var sqliteSidecars = [...]string{"-wal", "-shm", "-journal"}

const sqliteHeader = "SQLite format 3\x00"

func copySnapshot(ctx context.Context, dir, path string, validate, check func(ctx context.Context, snapshotPath string) error) (err error) {
	if err := validateCopyDest(path); err != nil {
		return err
	}
	if dir == "" {
		dir = "."
	}
	// Resolve both the supplied directory and a possible database symlink
	// before SQLite derives its sidecar names. Preserve raw path semantics.
	from, err := resolveExistingPath(dir + string(filepath.Separator) + File)
	if err != nil {
		return err
	}
	srcInfo, err := os.Stat(from)
	if err != nil {
		return err
	}
	if srcInfo.IsDir() {
		return &os.PathError{Op: "copy", Path: from, Err: errors.New("is a directory")}
	}
	rawDstDir, dstBase := splitRawPath(path)
	realDstDir, err := filepath.EvalSymlinks(rawDstDir)
	if err != nil {
		return err
	}
	dstDir, err := filepath.Abs(realDstDir)
	if err != nil {
		return err
	}
	dstPath := filepath.Join(dstDir, dstBase)
	if _, err := os.Lstat(dstPath); err == nil {
		return &os.PathError{Op: "copy", Path: path, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Even when SQLite has closed and removed its companion files, it
	// will reuse these names the next time the source is opened.
	for _, suffix := range sqliteSidecars {
		if !matchesSidecarName(dstBase, filepath.Base(from), suffix) {
			continue
		}
		srcParent, err := os.Stat(filepath.Dir(from))
		if err != nil {
			return err
		}
		dstParent, err := os.Stat(dstDir)
		if err != nil {
			return err
		}
		if os.SameFile(srcParent, dstParent) {
			return fmt.Errorf("backup destination %s is reserved by SQLite for %s: %w", path, from, os.ErrInvalid)
		}
	}
	if err := checkNoDestSidecars(path, dstPath); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp(dstDir, ".runherd-backup-*")
	if err != nil {
		return err
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpDir); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove backup staging directory %s: %w", tmpDir, rmErr))
		}
	}()
	if err := private.Own(tmpDir); err != nil {
		return err
	}
	// It holds sealed secrets and everything people did.
	tmpPath := filepath.Join(tmpDir, "snapshot.db")
	if err := createPrivateFile(tmpPath); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// mode=rw reuses existing WAL/SHM files on an active database without
	// changing their owner, and cleans up temporary WAL/SHM files on close when
	// the source was cleanly stopped (mode=ro leaves them behind).
	db, err := sql.Open("sqlite", uri(from, "mode=rw&_pragma=busy_timeout(10000)"))
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "VACUUM INTO ?", tmpPath) // an empty file is fine
	if err = errors.Join(err, db.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if validate != nil {
		if err := validate(ctx, tmpPath); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if check != nil {
		if err := check(ctx, tmpPath); err != nil {
			return err
		}
	}
	if err := syncSnapshot(tmpPath); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return publishChecked(path, tmpPath, dstDir, dstPath, publishNoReplace)
}

func publishChecked(displayPath, tmpPath, dstDir, dstPath string, publish func(from, to string) error) error {
	// On Windows Lstat can defer reading the file ID until SameFile. At
	// rollback time the staging name is gone, so get the ID from a handle
	// and close it before the rename.
	staged, err := os.Open(tmpPath)
	if err != nil {
		return err
	}
	stagedInfo, err := staged.Stat()
	if err := errors.Join(err, staged.Close()); err != nil {
		return err
	}
	if err := checkNoDestSidecars(displayPath, dstPath); err != nil {
		return err
	}
	if err := publish(tmpPath, dstPath); err != nil {
		return err
	}
	// POSIX and Win32 cannot atomically check sibling names during rename/link.
	// Re-check before returning so a sidecar created in that window rolls back
	// our own published file instead of silently succeeding.
	if err := checkNoDestSidecars(displayPath, dstPath); err != nil {
		if rmErr := removeStagedMatch(stagedInfo, dstPath); rmErr != nil {
			err = errors.Join(err, rmErr)
		}
		return errors.Join(err, syncDir(dstDir))
	}
	return syncDir(dstDir)
}

func removeStagedMatch(want os.FileInfo, path string) error {
	got, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !os.SameFile(want, got) {
		return fmt.Errorf("backup destination %s changed before rollback", path)
	}
	return os.Remove(path)
}

func validateCopyDest(path string) error {
	if path == "" || os.IsPathSeparator(path[len(path)-1]) {
		return &os.PathError{Op: "copy", Path: path, Err: os.ErrInvalid}
	}
	if runtime.GOOS == "windows" {
		if err := validateWindowsPath("copy", path); err != nil {
			return err
		}
	}
	base := filepath.Base(path)
	if base == "." || base == ".." || (len(base) == 1 && os.IsPathSeparator(base[0])) || filepath.VolumeName(path) == path {
		return &os.PathError{Op: "copy", Path: path, Err: os.ErrInvalid}
	}
	return nil
}

func matchesSidecarName(dstBase, srcBase, suffix string) bool {
	if strings.EqualFold(dstBase, srcBase+suffix) {
		return true
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(normalizeWindowsName(dstBase), normalizeWindowsName(srcBase)+suffix)
	}
	return false
}

func normalizeWindowsName(name string) string {
	if i := strings.IndexByte(name, ':'); i >= 0 {
		name = name[:i]
	}
	return strings.TrimRightFunc(name, func(r rune) bool {
		return r == '.' || unicode.IsSpace(r)
	})
}

func isWinSep(b byte) bool { return b == '\\' || b == '/' }

func isASCIIAlpha(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }

func isWindowsReservedName(seg string) bool {
	if i := strings.IndexByte(seg, '.'); i >= 0 {
		seg = seg[:i]
	}
	seg = strings.ToUpper(strings.TrimRight(seg, " "))
	switch seg {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(seg) == 4 && (strings.HasPrefix(seg, "COM") || strings.HasPrefix(seg, "LPT")) {
		return seg[3] >= '1' && seg[3] <= '9'
	}
	return false
}

// windowsPathRest returns the path portion after a valid Windows drive, UNC,
// or extended-length (\\?\C:, \\?\UNC\server\share) prefix. It returns ok=false
// for malformed prefixes or device namespaces such as \\.\ or \\?\pipe\.
func windowsPathRest(path string) (rest string, ok bool) {
	if len(path) >= 2 && isWinSep(path[0]) && isWinSep(path[1]) {
		// Extended-length or device namespace prefix.
		if len(path) >= 4 && (path[2] == '?' || path[2] == '.') && isWinSep(path[3]) {
			if path[2] == '.' {
				return "", false
			}
			after := path[4:]
			if len(after) >= 2 && isASCIIAlpha(after[0]) && after[1] == ':' {
				return after[2:], true
			}
			if len(after) >= 4 && strings.EqualFold(after[:3], "UNC") && isWinSep(after[3]) {
				return skipUNCShare(after[4:])
			}
			return "", false
		}
		return skipUNCShare(path[2:])
	}
	if len(path) >= 2 && isASCIIAlpha(path[0]) && path[1] == ':' {
		return path[2:], true
	}
	return path, true
}

func skipUNCShare(s string) (string, bool) {
	i := 0
	serverStart := i
	for i < len(s) && !isWinSep(s[i]) {
		i++
	}
	server := s[serverStart:i]
	if server == "" || strings.IndexByte(server, ':') >= 0 || i >= len(s) {
		return "", false
	}
	for i < len(s) && isWinSep(s[i]) {
		i++
	}
	shareStart := i
	for i < len(s) && !isWinSep(s[i]) {
		i++
	}
	share := s[shareStart:i]
	if share == "" || strings.IndexByte(share, ':') >= 0 {
		return "", false
	}
	return s[i:], true
}

func validateWindowsPath(op, path string) error {
	rest, ok := windowsPathRest(path)
	if !ok || strings.IndexByte(rest, ':') >= 0 {
		return &os.PathError{Op: op, Path: path, Err: os.ErrInvalid}
	}
	for start := 0; start < len(rest); {
		for start < len(rest) && isWinSep(rest[start]) {
			start++
		}
		end := start
		for end < len(rest) && !isWinSep(rest[end]) {
			end++
		}
		if start == end {
			break
		}
		seg := rest[start:end]
		start = end
		if seg == "." || seg == ".." {
			continue
		}
		if strings.TrimRightFunc(seg, func(r rune) bool { return r == '.' || unicode.IsSpace(r) }) != seg {
			return &os.PathError{Op: op, Path: path, Err: os.ErrInvalid}
		}
		if isWindowsReservedName(seg) {
			return &os.PathError{Op: op, Path: path, Err: os.ErrInvalid}
		}
	}
	return nil
}

// splitRawPath splits path into parent directory and base element without
// calling filepath.Clean, preserving symlink/.. sequences for OS resolution.
func splitRawPath(path string) (dir, base string) {
	vol := filepath.VolumeName(path)
	rest := path[len(vol):]
	i := len(rest) - 1
	for i >= 0 && !os.IsPathSeparator(rest[i]) {
		i--
	}
	if i < 0 {
		return vol + ".", rest
	}
	base = rest[i+1:]
	dirEnd := i
	for dirEnd > 0 && os.IsPathSeparator(rest[dirEnd-1]) {
		dirEnd--
	}
	if dirEnd == 0 {
		return vol + rest[:1], base
	}
	return vol + rest[:dirEnd], base
}

func resolveExistingPath(path string) (string, error) {
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return filepath.Abs(realPath)
}

func checkNoDestSidecars(displayPath, dstPath string) error {
	for _, suffix := range sqliteSidecars {
		side := dstPath + suffix
		if _, err := os.Lstat(side); err == nil {
			return fmt.Errorf("backup destination %s has conflicting companion file %s: %w", displayPath, side, os.ErrExist)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// VerifySnapshot checks a standalone SQLite snapshot without modifying it or
// creating WAL/SHM sidecar files beside it. It rejects missing, empty,
// non-regular, or non-standalone files (those with companion -wal, -shm, or
// -journal files), verifies SQLite integrity with PRAGMA quick_check on a
// private temporary copy, opens that copy with OpenExisting without migrating
// or initializing it, and calls check if non-nil.
func VerifySnapshot(ctx context.Context, path string, check func(ctx context.Context, s *Store) error) (err error) {
	if path == "" {
		return &os.PathError{Op: "verify", Path: path, Err: os.ErrInvalid}
	}
	if runtime.GOOS == "windows" {
		if err := validateWindowsPath("verify", path); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	statInfo, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !statInfo.Mode().IsRegular() || statInfo.Size() == 0 {
		return fmt.Errorf("snapshot %s is empty or not a regular file", path)
	}
	realPath, err := resolveExistingPath(path)
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		if err := validateWindowsPath("verify", realPath); err != nil {
			return err
		}
	}
	realInfo, err := os.Stat(realPath)
	if err != nil {
		return err
	}
	if !realInfo.Mode().IsRegular() || realInfo.Size() == 0 || !os.SameFile(statInfo, realInfo) {
		return fmt.Errorf("snapshot %s is empty, not a regular file, or changed while opening", path)
	}
	if err := checkNoSidecars(path); err != nil {
		return err
	}
	if realPath != path {
		if err := checkNoSidecars(realPath); err != nil {
			return err
		}
	}
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	fdInfo, err := src.Stat()
	if err != nil {
		return err
	}
	if !fdInfo.Mode().IsRegular() || fdInfo.Size() == 0 || !os.SameFile(statInfo, fdInfo) || !os.SameFile(realInfo, fdInfo) {
		return fmt.Errorf("snapshot %s is empty, not a regular file, or changed while opening", path)
	}
	var hdr [len(sqliteHeader)]byte
	if err := readSQLiteHeader(src, hdr[:]); err != nil {
		return fmt.Errorf("snapshot %s: %w", path, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp("", "runherd-verify-*")
	if err != nil {
		return err
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpDir); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove verify staging directory %s: %w", tmpDir, rmErr))
		}
	}()
	if err := private.Own(tmpDir); err != nil {
		return err
	}
	tmpPath := filepath.Join(tmpDir, "snapshot.db")
	if err := createPrivateFile(tmpPath); err != nil {
		return err
	}
	dst, err := os.OpenFile(tmpPath, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = dst.Write(hdr[:])
	if err == nil {
		err = contextCopy(ctx, dst, src)
	}
	if err = errors.Join(err, dst.Close()); err != nil {
		return err
	}
	if err := quickCheck(ctx, tmpPath); err != nil {
		return fmt.Errorf("snapshot %s: %w", path, err)
	}
	s, err := openStore(ctx, "", tmpPath, openRecoveryVerified)
	if err != nil {
		return err
	}
	if check != nil {
		err = check(ctx, s)
	}
	return errors.Join(err, s.Close())
}

func checkNoSidecars(path string) error {
	for _, suffix := range sqliteSidecars {
		side := path + suffix
		if _, err := os.Lstat(side); err == nil {
			return fmt.Errorf("snapshot %s is not standalone: companion file %s exists", path, side)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func readSQLiteHeader(r io.Reader, buf []byte) error {
	if _, err := io.ReadFull(r, buf); err != nil || string(buf) != sqliteHeader {
		return errors.New("not a SQLite database")
	}
	return nil
}

func contextCopy(ctx context.Context, dst io.Writer, src io.Reader) error {
	buf := make([]byte, 32*1024)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return nil
			}
			return rerr
		}
	}
}

func quickCheck(ctx context.Context, path string) error {
	absPath, err := resolveExistingPath(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("SQLite snapshot is empty or not a regular file")
	}
	f, err := os.Open(absPath)
	if err != nil {
		return err
	}
	var hdr [len(sqliteHeader)]byte
	hdrErr := readSQLiteHeader(f, hdr[:])
	if err := errors.Join(hdrErr, f.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", uri(absPath, "mode=ro&_pragma=busy_timeout(10000)&_pragma=query_only(1)"))
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	return errors.Join(quickCheckDB(ctx, db), db.Close())
}

func quickCheckDB(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return fmt.Errorf("SQLite quick_check failed: %w", err)
	}
	const maxProblems = 5
	var count int
	var problems []string
	for rows.Next() {
		var msg string
		if err := rows.Scan(&msg); err != nil {
			return fmt.Errorf("SQLite quick_check failed: %w", errors.Join(err, rows.Close()))
		}
		count++
		if msg != "ok" && len(problems) < maxProblems {
			problems = append(problems, msg)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("SQLite quick_check failed: %w", err)
	}
	if count != 1 || len(problems) > 0 {
		if len(problems) == 0 {
			return fmt.Errorf("SQLite quick_check failed: returned %d rows (expected 1 \"ok\")", count)
		}
		return fmt.Errorf("SQLite quick_check failed: %s", strings.Join(problems, "; "))
	}
	return nil
}
