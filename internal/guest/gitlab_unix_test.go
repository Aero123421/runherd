//go:build !windows

package guest

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAuthorizeKeysHardening(t *testing.T) {
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@runherd"

	t.Run("creates secure ssh dir and authorized_keys", func(t *testing.T) {
		home := t.TempDir()
		if err := authorizeKeys(home, key, nil); err != nil {
			t.Fatal(err)
		}
		sshDir := filepath.Join(home, ".ssh")
		info, err := os.Lstat(sshDir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf(".ssh mode = %o, want 0700", info.Mode().Perm())
		}
		authFile := filepath.Join(sshDir, "authorized_keys")
		finfo, err := os.Lstat(authFile)
		if err != nil {
			t.Fatal(err)
		}
		if finfo.Mode().Perm() != 0o600 {
			t.Fatalf("authorized_keys mode = %o, want 0600", finfo.Mode().Perm())
		}
		got, err := os.ReadFile(authFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != key+"\n" {
			t.Fatalf("authorized_keys = %q, want %q", got, key+"\n")
		}
	})

	t.Run("tightens overly permissive existing ssh dir", func(t *testing.T) {
		home := t.TempDir()
		sshDir := filepath.Join(home, ".ssh")
		if err := os.Mkdir(sshDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := authorizeKeys(home, key, nil); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(sshDir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf(".ssh mode = %o, want 0700", info.Mode().Perm())
		}
	})

	t.Run("rejects symlinked ssh dir", func(t *testing.T) {
		home := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(home, ".ssh")); err != nil {
			t.Fatal(err)
		}
		if err := authorizeKeys(home, key, nil); err == nil {
			t.Fatal("expected symlinked .ssh to be rejected")
		}
		if _, err := os.Stat(filepath.Join(outside, "authorized_keys")); err == nil {
			t.Fatal("authorized_keys was written through symlinked .ssh")
		}
	})

	t.Run("rejects regular file at ssh dir path", func(t *testing.T) {
		home := t.TempDir()
		if err := os.WriteFile(filepath.Join(home, ".ssh"), []byte("not a dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := authorizeKeys(home, key, nil); err == nil {
			t.Fatal("expected non-directory .ssh to be rejected")
		}
	})

	t.Run("replaces symlinked authorized_keys without following", func(t *testing.T) {
		home := t.TempDir()
		sshDir := filepath.Join(home, ".ssh")
		if err := os.Mkdir(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		victim := filepath.Join(t.TempDir(), "victim")
		if err := os.WriteFile(victim, []byte("original"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(sshDir, "authorized_keys")); err != nil {
			t.Fatal(err)
		}
		if err := authorizeKeys(home, key, nil); err != nil {
			t.Fatal(err)
		}
		gotVictim, err := os.ReadFile(victim)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotVictim) != "original" {
			t.Fatalf("victim file was modified through symlink: %q", gotVictim)
		}
	})
}

func TestValidSSHOwner(t *testing.T) {
	if !validSSHOwner(0, true, 1000, 0) {
		t.Error("root-owned .ssh should be accepted when running as root for target user")
	}
	if !validSSHOwner(1000, true, 1000, 0) {
		t.Error("target-owned .ssh should be accepted when running as root for target user")
	}
	if validSSHOwner(1001, true, 1000, 0) {
		t.Error("other-user-owned .ssh should be rejected when running as root")
	}
	if !validSSHOwner(1000, false, 0, 1000) {
		t.Error("self-owned .ssh should be accepted when running unprivileged")
	}
	if validSSHOwner(1001, false, 0, 1000) {
		t.Error("other-user-owned .ssh should be rejected when running unprivileged")
	}
}

func TestSystemBinaryPathIgnoresPATH(t *testing.T) {
	fakeDir := t.TempDir()
	fakeBin := filepath.Join(fakeDir, "runherd-fake-tool")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeDir)
	if p, ok := systemBinaryPath("runherd-fake-tool"); ok {
		t.Fatalf("systemBinaryPath resolved untrusted PATH binary: %q", p)
	}
	if p, ok := systemBinaryPath("sh"); !ok || !filepath.IsAbs(p) {
		t.Fatalf("systemBinaryPath(sh) = %q, %v; want absolute path", p, ok)
	}
}
