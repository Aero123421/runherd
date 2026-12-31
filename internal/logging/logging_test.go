package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/config"
)

func TestOpen(t *testing.T) {
	// Nobody closes a log, and Windows does not remove open files, about which
	// t.TempDir would complain.
	dir, err := os.MkdirTemp("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "logs", "a.log")
	for i := range 2 { // a restart goes on in the same file
		if i == 1 {
			if err := os.WriteFile(path+".crash", []byte("panic: why"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		log, err := Open(config.Log{Level: "warn", Format: "json", File: path})
		if err != nil {
			t.Fatal(err)
		}
		log.Info("hidden")
		log.Warn("shown", "n", 1)
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.Count(string(b), `"msg":"shown","n":1}`) != 2 || strings.Contains(string(b), "hidden") || strings.Count(string(b), "crashed before") != 1 {
		t.Errorf("got %s, %v", b, err)
	}
	if b, err := os.ReadFile(path + ".crash"); string(b) != "panic: why" {
		t.Errorf("the reason of the last crash is %q, %v", b, err)
	}
}

func TestFileStaysSmall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	f, err := openFile(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer f.close()
	for range 50 {
		if _, err := f.Write([]byte("nine chars\n")); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{path, path + ".old"} {
		if st, err := os.Stat(p); err != nil || st.Size() == 0 || st.Size() > 100 {
			t.Errorf("%s: %v, %v", p, st, err)
		}
	}
}

func TestFileStaysSmallWhenRenameFailsAndRecovers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	// Block os.Rename(path, path+".old") with a non-empty directory.
	oldDir := path + ".old"
	if err := os.Mkdir(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openFile(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer f.close()
	for range 50 {
		if _, err := f.Write([]byte("nine chars\n")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.Write([]byte("latest\n")); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() == 0 || st.Size() > 100 {
		t.Fatalf("%s: size=%v err=%v, want 1..100", path, st, err)
	}
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), "latest\n") {
		t.Fatalf("latest line missing: %q, %v", b, err)
	}
	// Once the blocker is gone, normal rotation to .old resumes.
	if err := os.RemoveAll(oldDir); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if _, err := f.Write([]byte("after fix!\n")); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{path, oldDir} {
		if st, err := os.Stat(p); err != nil || st.Size() == 0 || st.Size() > 100 {
			t.Errorf("after recovery %s: %v, %v", p, st, err)
		}
	}
}

func TestFileRecoversAfterReopenFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.log")
	f, err := openFile(path+".initial", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer f.close()
	if _, err := f.Write([]byte(strings.Repeat("a", 90))); err != nil {
		t.Fatal(err)
	}
	// Rotate into a blocked path. Windows cannot unlink the open log, so
	// keep its handle live and give rotation a different destination.
	f.path = path
	if err := os.Mkdir(path+".old", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path+".old", "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(strings.Repeat("b", 20))); err == nil {
		t.Fatal("expected error when reopen fails")
	}
	if f.f != nil {
		t.Fatal("closed file handle remained set after reopen failure")
	}
	// Subsequent small writes also fail cleanly without touching a closed handle.
	if _, err := f.Write([]byte("tiny\n")); err == nil || strings.Contains(err.Error(), "already closed") {
		t.Fatalf("err = %v, want reopen error", err)
	}
	// Once the directory is cleared, logging recovers automatically.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("recovered\n")); err != nil {
		t.Fatalf("write after recovery failed: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "recovered\n" {
		t.Fatalf("got %q, %v", b, err)
	}
}

func TestFileOversizedRecord(t *testing.T) {
	t.Run("empty file caps single oversized write", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "a.log")
		f, err := openFile(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		defer f.close()
		big := strings.Repeat("x", 250) + "\n"
		n, err := f.Write([]byte(big))
		if err != nil || n != len(big) {
			t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(big))
		}
		st, err := os.Stat(path)
		if err != nil || st.Size() != 100 {
			t.Fatalf("size = %v, err = %v; want 100", st, err)
		}
		b, err := os.ReadFile(path)
		if err != nil || !strings.HasSuffix(string(b), string(truncatedSuffix)) {
			t.Fatalf("missing truncation marker: %q, %v", b, err)
		}
	})

	t.Run("non-empty file rotates before oversized write and stays capped", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "a.log")
		f, err := openFile(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		defer f.close()
		if _, err := f.Write([]byte("prior\n")); err != nil {
			t.Fatal(err)
		}
		big := strings.Repeat("y", 250)
		n, err := f.Write([]byte(big))
		if err != nil || n != len(big) {
			t.Fatalf("Write = %d, %v; want %d, nil", n, err, len(big))
		}
		if b, err := os.ReadFile(path + ".old"); err != nil || string(b) != "prior\n" {
			t.Fatalf("old log = %q, %v; want prior\\n", b, err)
		}
		if st, err := os.Stat(path); err != nil || st.Size() != 100 {
			t.Fatalf("size = %v, err = %v; want 100", st, err)
		}
		if _, err := f.Write([]byte("next\n")); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "next\n" {
			t.Fatalf("after follow-up rotate = %q, %v; want next\\n", b, err)
		}
		if st, err := os.Stat(path + ".old"); err != nil || st.Size() != 100 {
			t.Fatalf("rotated oversized old size = %v, err = %v; want 100", st, err)
		}
	})
}

func TestOpenCrashFile(t *testing.T) {
	t.Run("normal crash file preserved and reported", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "a.log.crash")
		if err := os.WriteFile(path, []byte("panic: boom"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, crashed, err := openCrashFile(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		if crashed.IsZero() {
			t.Fatal("expected crash timestamp for non-empty crash file")
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "panic: boom" {
			t.Fatalf("got %q, %v", b, err)
		}
	})

	t.Run("oversized crash file rotates when rename succeeds", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "a.log.crash")
		if err := os.WriteFile(path, []byte(strings.Repeat("z", 150)), 0o600); err != nil {
			t.Fatal(err)
		}
		f, _, err := openCrashFile(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		if st, err := os.Stat(path); err != nil || st.Size() != 0 {
			t.Fatalf("new crash size = %v, err = %v; want 0", st, err)
		}
		if st, err := os.Stat(path + ".old"); err != nil || st.Size() != 150 {
			t.Fatalf("old crash size = %v, err = %v; want 150", st, err)
		}
	})

	t.Run("oversized crash file truncates when rename fails", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "a.log.crash")
		if err := os.WriteFile(path, []byte(strings.Repeat("z", 150)), 0o600); err != nil {
			t.Fatal(err)
		}
		oldDir := path + ".old"
		if err := os.Mkdir(oldDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(oldDir, "keep"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, _, err := openCrashFile(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		if st, err := os.Stat(path); err != nil || st.Size() != 0 {
			t.Fatalf("truncated crash size = %v, err = %v; want 0", st, err)
		}
	})
}
