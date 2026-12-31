//go:build unix

package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Aero123421/runherd/internal/store"
)

func TestPrepareSetupForOwnershipCoordination(t *testing.T) {
	ctx := t.Context()

	t.Run("partial_state_never_resolves_owner", func(t *testing.T) {
		dir := realTempDir(t)
		cfg := testManagedConfig(t, dir)
		if err := store.Prepare(ctx, filepath.Join(dir, store.File)); err != nil {
			t.Fatal(err)
		}
		called := false
		err := PrepareSetupFor(ctx, cfg, func() (*SetupOwner, error) {
			called = true
			return &SetupOwner{UID: os.Geteuid(), GID: os.Getegid()}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "without master key") || called {
			t.Fatalf("err=%v called=%v", err, called)
		}
	})

	t.Run("complete_state_never_resolves_owner", func(t *testing.T) {
		cfg := testManagedConfig(t, realTempDir(t))
		if err := PrepareSetup(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		called := false
		err := PrepareSetupFor(ctx, cfg, func() (*SetupOwner, error) {
			called = true
			return &SetupOwner{UID: os.Geteuid(), GID: os.Getegid()}, nil
		})
		if err != nil || called {
			t.Fatalf("err=%v called=%v", err, called)
		}
	})

	t.Run("resolve_owner_error_leaves_no_dir", func(t *testing.T) {
		dir := filepath.Join(realTempDir(t), "custom")
		cfg := testManagedConfig(t, dir)
		wantErr := errors.New("no home dir")
		err := PrepareSetupFor(ctx, cfg, func() (*SetupOwner, error) { return nil, wantErr })
		if !errors.Is(err, wantErr) {
			t.Fatalf("err=%v, want %v", err, wantErr)
		}
		if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("created dir despite owner error: %v", statErr)
		}
	})

	t.Run("missing_custom_dir_created_and_owned", func(t *testing.T) {
		base := realTempDir(t)
		dir := filepath.Join(base, "nested", "custom")
		cfg := testManagedConfig(t, dir)
		wantUID, wantGID := os.Geteuid(), os.Getegid()
		if os.Geteuid() == 0 {
			wantUID, wantGID = 12345, 12345
		}
		err := PrepareSetupFor(ctx, cfg, func() (*SetupOwner, error) {
			return &SetupOwner{UID: wantUID, GID: wantGID, User: "runherd"}, nil
		})
		if err != nil {
			t.Fatalf("PrepareSetupFor: %v", err)
		}
		for p, wantPerm := range map[string]os.FileMode{
			filepath.Join(base, "nested"):  0o755,
			dir:                            0o700,
			filepath.Join(dir, store.File): 0o600,
			cfg.MasterKey.File:             0o600,
		} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if info.Mode().Perm() != wantPerm {
				t.Errorf("%s perm = %#o, want %#o", p, info.Mode().Perm(), wantPerm)
			}
			if p != filepath.Join(base, "nested") {
				st := info.Sys().(*syscall.Stat_t)
				if int(st.Uid) != wantUID || int(st.Gid) != wantGID {
					t.Errorf("%s owner = %d:%d, want %d:%d", p, st.Uid, st.Gid, wantUID, wantGID)
				}
			}
		}
	})

	t.Run("existing_custom_dir_owned_by_caller_refused", func(t *testing.T) {
		dir := realTempDir(t)
		cfg := testManagedConfig(t, dir)
		otherUID := os.Geteuid() + 1
		err := PrepareSetupFor(ctx, cfg, func() (*SetupOwner, error) {
			return &SetupOwner{UID: otherUID, GID: otherUID, User: "runherd", AllowAdoptExisting: false}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "refusing to adopt an existing directory") {
			t.Fatalf("err = %v", err)
		}
		for _, p := range []string{filepath.Join(dir, store.File), cfg.MasterKey.File} {
			if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("PrepareSetupFor created %s inside refused custom dir", p)
			}
		}
	})

	t.Run("existing_dir_with_adopt_allowed_root", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("only root can adopt directory to another uid")
		}
		dir := realTempDir(t)
		extra := filepath.Join(dir, "keep")
		if err := os.WriteFile(extra, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := testManagedConfig(t, dir)
		err := PrepareSetupFor(ctx, cfg, func() (*SetupOwner, error) {
			return &SetupOwner{UID: 12345, GID: 12345, User: "runherd", AllowAdoptExisting: true}, nil
		})
		if err != nil {
			t.Fatalf("PrepareSetupFor adopt: %v", err)
		}
		for _, p := range []string{dir, filepath.Join(dir, store.File), cfg.MasterKey.File} {
			st := mustStat(t, p).Sys().(*syscall.Stat_t)
			if st.Uid != 12345 || st.Gid != 12345 {
				t.Errorf("%s owner = %d:%d, want 12345:12345", p, st.Uid, st.Gid)
			}
		}
		// Unrelated file stays untouched.
		if st := mustStat(t, extra).Sys().(*syscall.Stat_t); st.Uid != 0 {
			t.Errorf("unrelated file owner changed to %d", st.Uid)
		}
	})

	t.Run("existing_empty_dir_owned_by_target_root", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("only root can prepare directory owned by another uid")
		}
		dir := realTempDir(t)
		if err := os.Chown(dir, 12345, 12345); err != nil {
			t.Fatal(err)
		}
		extra := filepath.Join(dir, "existing")
		if err := os.WriteFile(extra, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := testManagedConfig(t, dir)
		err := PrepareSetupFor(ctx, cfg, func() (*SetupOwner, error) {
			return &SetupOwner{UID: 12345, GID: 12345, User: "runherd", AllowAdoptExisting: false}, nil
		})
		if err != nil {
			t.Fatalf("PrepareSetupFor target-owned dir: %v", err)
		}
		for _, p := range []string{dir, filepath.Join(dir, store.File), cfg.MasterKey.File} {
			st := mustStat(t, p).Sys().(*syscall.Stat_t)
			if st.Uid != 12345 || st.Gid != 12345 {
				t.Errorf("%s owner = %d:%d, want 12345:12345", p, st.Uid, st.Gid)
			}
		}
		if st := mustStat(t, extra).Sys().(*syscall.Stat_t); st.Uid != 0 {
			t.Errorf("unrelated file owner changed to %d", st.Uid)
		}
	})

	t.Run("symlink_rejected", func(t *testing.T) {
		base := realTempDir(t)
		target := filepath.Join(base, "real")
		link := filepath.Join(base, "link")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		cfg := testManagedConfig(t, link)
		err := PrepareSetupFor(ctx, cfg, func() (*SetupOwner, error) {
			return &SetupOwner{UID: os.Geteuid(), GID: os.Getegid()}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "symlink") || !strings.Contains(err.Error(), link) {
			t.Fatalf("err = %v, want symlink rejection for %s", err, link)
		}
	})

	t.Run("root_and_dotdot_rejected", func(t *testing.T) {
		for _, bad := range []string{"/", realTempDir(t) + "/a/../b"} {
			cfg := testManagedConfig(t, realTempDir(t))
			cfg.DataDir = bad
			err := PrepareSetupFor(ctx, cfg, func() (*SetupOwner, error) {
				return &SetupOwner{UID: os.Geteuid(), GID: os.Getegid()}, nil
			})
			if err == nil {
				t.Errorf("PrepareSetupFor(%q) succeeded", bad)
			}
		}
	})
}

func realTempDir(t *testing.T) string {
	t.Helper()
	// Canonicalize temp root so strict no-symlink walks don't reject macOS
	// symlinked parents (e.g. /var -> /private/var).
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}
