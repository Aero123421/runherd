//go:build windows

package store_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aero123421/runherd/internal/store"
)

func TestWindowsCopyAndVerifyRejectsUnsafeNames(t *testing.T) {
	ctx := t.Context()
	srcDir := t.TempDir()
	seedRunherdStore(t, srcDir, "k", "value")

	for _, name := range []string{
		store.File + "-wal.",
		store.File + "-wal ",
		store.File + "-shm.",
		store.File + "-journal ",
		"snap.db.",
		"snap.db ",
		"snap.db::$DATA",
		"CON",
		"con.db",
		"NUL.sqlite",
	} {
		dst := filepath.Join(srcDir, name)
		if err := store.Copy(ctx, srcDir, dst); !errors.Is(err, os.ErrInvalid) {
			t.Errorf("Copy(%q) = %v, want os.ErrInvalid", dst, err)
		}
	}

	snapDir := t.TempDir()
	snap := filepath.Join(snapDir, "snap.db")
	check(t, store.Copy(ctx, srcDir, snap))
	check(t, os.WriteFile(snap+"-wal", []byte("side"), 0o600))

	for _, bad := range []string{
		snap + ".",
		snap + " ",
		snap + "::$DATA",
		filepath.Join(snapDir, "CON.db"),
	} {
		if err := store.VerifySnapshot(ctx, bad, nil); !errors.Is(err, os.ErrInvalid) {
			t.Errorf("VerifySnapshot(%q) = %v, want os.ErrInvalid", bad, err)
		}
	}
}
