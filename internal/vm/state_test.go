package vm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadStateDir(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, filepath.Join(file, "nested", "vms")} {
		if _, err := ReadStateDir(path); err == nil {
			t.Errorf("treated %s as empty", path)
		}
	}
	if entries, err := ReadStateDir(filepath.Join(dir, "missing", "vms")); err != nil || len(entries) != 0 {
		t.Errorf("missing directory: %v, %v", entries, err)
	}
	if entries, err := ReadStateDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "file" {
		t.Errorf("existing directory: %v, %v", entries, err)
	}
}
