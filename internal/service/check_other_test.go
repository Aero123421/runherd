//go:build !linux

package service

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckOther(t *testing.T) {
	dir := t.TempDir()
	if err := check(t.Context(), Definition{Role: Server, Writable: []string{dir}}); err != nil {
		t.Fatalf("writable dir failed: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("check left files behind: %v", entries)
	}
	missing := filepath.Join(dir, "missing")
	if err := check(t.Context(), Definition{Role: Server, Writable: []string{missing}}); err == nil {
		t.Fatal("expected error for missing directory")
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := check(t.Context(), Definition{Role: Server, Writable: []string{file}}); err == nil {
		t.Fatal("expected error for non-directory")
	}
}
