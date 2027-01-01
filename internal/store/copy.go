package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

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
		if !strings.EqualFold(dstBase, filepath.Base(from)+suffix) {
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
	if err := checkNoDestSidecars(path, dstPath); err != nil {
		return err
	}
	if err := publishNoReplace(tmpPath, dstPath); err != nil {
		return err
	}
	return syncDir(dstDir)
}

func validateCopyDest(path string) error {
	if path == "" || os.IsPathSeparator(path[len(path)-1]) {
		return &os.PathError{Op: "copy", Path: path, Err: os.ErrInvalid}
	}
	base := filepath.Base(path)
	if base == "." || base == ".." || (len(base) == 1 && os.IsPathSeparator(base[0])) || filepath.VolumeName(path) == path {
		return &os.PathError{Op: "copy", Path: path, Err: os.ErrInvalid}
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
	s, err := OpenExisting(ctx, "", tmpPath)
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
	rows, err := db.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return fmt.Errorf("SQLite quick_check failed: %w", errors.Join(err, db.Close()))
	}
	const maxProblems = 5
	var count int
	var problems []string
	for rows.Next() {
		var msg string
		if err := rows.Scan(&msg); err != nil {
			return fmt.Errorf("SQLite quick_check failed: %w", errors.Join(err, rows.Close(), db.Close()))
		}
		count++
		if msg != "ok" && len(problems) < maxProblems {
			problems = append(problems, msg)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close(), db.Close()); err != nil {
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
