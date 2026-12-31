package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

// NewManaged prepares a server started by a service manager. For SQLite, it
// requires an already-initialized database and an existing master key so a
// missing or unmounted data directory never initializes a fresh identity.
// PostgreSQL behavior matches New.
func NewManaged(ctx context.Context, cfg config.Server, log *slog.Logger) (*Server, error) {
	if cfg.Database != "" {
		return New(ctx, cfg, log)
	}
	dbPath := filepath.Join(cfg.DataDir, store.File)
	db, err := store.OpenManaged(ctx, "", dbPath)
	if err != nil {
		return nil, fmt.Errorf("managed server startup refused because database is unavailable or uninitialized (if this is a new install, run `runherd setup` first; otherwise check that data_dir %s is mounted): %w", cfg.DataDir, err)
	}
	box, err := secrets.Open(ctx, cfg.MasterKey, false)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("managed server requires the existing master key: %w", err)
	}
	if _, err := pki.Exists(ctx, db, box); err != nil {
		db.Close()
		return nil, err
	}
	if err := private.Ensure(cfg.DataDir, "runherd-server"); err != nil {
		db.Close()
		return nil, err
	}
	return &Server{cfg: cfg, log: log, db: db, box: box, Addr: make(chan string, 1), ready: make(chan struct{})}, nil
}

// SetupOwner specifies the dedicated service account that should own a freshly
// initialized SQLite data directory and the files created inside it.
type SetupOwner struct {
	UID                int
	GID                int
	User               string
	AllowAdoptExisting bool
}

// CheckManagedState verifies that a SQLite server's data directory has an
// initialized database and required default master key before installing a
// standalone server service. It is read-only and skips PostgreSQL.
func CheckManagedState(cfg config.Server) error {
	if cfg.Database != "" {
		return nil
	}
	dbPath := filepath.Join(cfg.DataDir, store.File)
	hasDB, err := checkSetupDBState(dbPath)
	if err != nil {
		return err
	}
	defaultKey := isDefaultMasterKey(cfg)
	hasKey := false
	if defaultKey {
		hasKey, err = checkSetupKeyState(cfg.MasterKey.File)
		if err != nil {
			return err
		}
	}
	switch {
	case hasDB && defaultKey && !hasKey:
		return fmt.Errorf("database %s exists without master key %s. Check the mount and restore the matching master key before installing the service", dbPath, cfg.MasterKey.File)
	case !hasDB && hasKey:
		return fmt.Errorf("master key %s exists without database %s; refusing to install server service. Check that data_dir %s is mounted or restore the matching database", cfg.MasterKey.File, dbPath, cfg.DataDir)
	case !hasDB:
		return fmt.Errorf("database %s is not initialized; run `runherd setup` (or `runherd setup --server-only`) first to initialize a new server, or check that data_dir %s is mounted", dbPath, cfg.DataDir)
	default:
		return nil
	}
}

// PrepareSetup initializes a fresh private SQLite database and default master
// key before installing the server service for the first time. It refuses to
// overwrite or recreate state when any database file, SQLite sidecar, or
// default master key already exists. PostgreSQL configurations are skipped.
func PrepareSetup(ctx context.Context, cfg config.Server) error {
	return PrepareSetupFor(ctx, cfg, nil)
}

// PrepareSetupFor is like PrepareSetup, and when resolveOwner is provided and
// returns a non-nil SetupOwner, safely coordinates initial ownership of a newly
// created data directory (or one already owned by that account, or explicitly
// allowed to be adopted) and only the files created inside it. resolveOwner is
// only called after verifying fresh initialization is actually needed.
func PrepareSetupFor(ctx context.Context, cfg config.Server, resolveOwner func() (*SetupOwner, error)) error {
	if cfg.Database != "" {
		return nil
	}
	dbPath := filepath.Join(cfg.DataDir, store.File)
	hasDB, err := checkSetupDBState(dbPath)
	if err != nil {
		return err
	}
	defaultKey := isDefaultMasterKey(cfg)
	hasKey := false
	if defaultKey {
		hasKey, err = checkSetupKeyState(cfg.MasterKey.File)
		if err != nil {
			return err
		}
	}
	switch {
	case hasDB && defaultKey && !hasKey:
		return fmt.Errorf("database %s exists without master key %s. Check the mount and restore the matching master key before running setup", dbPath, cfg.MasterKey.File)
	case !hasDB && hasKey:
		return fmt.Errorf("master key %s exists without database %s; refusing to initialize a new database. Check that data_dir %s is mounted or restore the matching database", cfg.MasterKey.File, dbPath, cfg.DataDir)
	case hasDB:
		return nil
	}
	var owner *SetupOwner
	if resolveOwner != nil {
		owner, err = resolveOwner()
		if err != nil {
			return err
		}
	}
	var dir *setupDir
	if owner != nil {
		dir, err = openSetupDir(cfg.DataDir, owner)
		if err != nil {
			return err
		}
		defer dir.close()
	} else if err := private.Ensure(cfg.DataDir, "runherd-server"); err != nil {
		return err
	}
	cleanup := func(removeKey bool) {
		if removeKey {
			_ = os.Remove(cfg.MasterKey.File)
		}
		_ = os.Remove(dbPath)
		if dir != nil && dir.created {
			_ = os.Remove(dir.path)
		}
	}
	if err := store.Prepare(ctx, dbPath); err != nil {
		if dir != nil && dir.created {
			_ = os.Remove(dir.path)
		}
		return err
	}
	if defaultKey {
		if _, err := secrets.Open(ctx, cfg.MasterKey, true); err != nil {
			cleanup(false)
			return err
		}
	}
	if owner != nil {
		if err := fchownRegularNoFollow(dbPath, owner); err != nil {
			cleanup(defaultKey)
			return err
		}
		if defaultKey {
			if err := fchownRegularNoFollow(cfg.MasterKey.File, owner); err != nil {
				cleanup(true)
				return err
			}
		}
		if err := dir.chown(owner); err != nil {
			cleanup(defaultKey)
			return err
		}
	}
	return nil
}

func isDefaultMasterKey(cfg config.Server) bool {
	return len(cfg.MasterKey.Command) == 0 &&
		cfg.MasterKey.File != "" &&
		filepath.Clean(cfg.MasterKey.File) == filepath.Join(filepath.Clean(cfg.DataDir), "master.key")
}

func checkSetupDBState(dbPath string) (bool, error) {
	if _, err := os.Lstat(dbPath); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			side := dbPath + suffix
			if _, serr := os.Lstat(side); serr == nil {
				return false, fmt.Errorf("database %s is missing but companion file %s exists; refusing to initialize a new database", dbPath, side)
			} else if !errors.Is(serr, fs.ErrNotExist) {
				return false, serr
			}
		}
		return false, nil
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return false, fmt.Errorf("database %s exists but cannot be accessed: %w", dbPath, err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return false, fmt.Errorf("database %s is empty or not a regular file; refusing to overwrite or start with it", dbPath)
	}
	return true, nil
}

func checkSetupKeyState(path string) (bool, error) {
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("master key %s exists but cannot be accessed: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return false, fmt.Errorf("master key %s is empty or not a regular file; refusing to overwrite or start with it", path)
	}
	return true, nil
}
