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

// PrepareSetup initializes a fresh private SQLite database and default master
// key before installing the server service for the first time. It refuses to
// overwrite or recreate state when any database file, SQLite sidecar, or
// default master key already exists. PostgreSQL configurations are skipped.
func PrepareSetup(ctx context.Context, cfg config.Server) error {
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
		return fmt.Errorf("database %s exists without master key %s; refusing to generate a new master key. Restore the matching master key, or if an earlier setup was interrupted before creating the key, remove %s and run setup again", dbPath, cfg.MasterKey.File, dbPath)
	case !hasDB && hasKey:
		return fmt.Errorf("master key %s exists without database %s; refusing to initialize a new database. Check that data_dir %s is mounted or restore the matching database", cfg.MasterKey.File, dbPath, cfg.DataDir)
	case hasDB:
		return nil
	}
	if err := private.Ensure(cfg.DataDir, "runherd-server"); err != nil {
		return err
	}
	if err := store.Prepare(ctx, dbPath); err != nil {
		return err
	}
	if defaultKey {
		if _, err := secrets.Open(ctx, cfg.MasterKey, true); err != nil {
			_ = os.Remove(dbPath)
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
