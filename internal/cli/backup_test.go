package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

type backupFixture struct {
	dataDir    string
	configPath string
	keyPath    string
	keyText    string
	fp         string
}

func seedBackupFixture(t *testing.T, withCA, withSigning bool) backupFixture {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	keyPath := filepath.Join(dataDir, "master.key")
	box, err := secrets.Open(ctx, config.KeySource{File: keyPath}, true)
	if err != nil {
		t.Fatal(err)
	}
	rawKey, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, "", filepath.Join(dataDir, store.File))
	if err != nil {
		t.Fatal(err)
	}
	var fp string
	switch {
	case withCA && withSigning:
		ca, err := pki.Open(ctx, s, box)
		if err != nil {
			s.Close()
			t.Fatal(err)
		}
		fp = ca.Fingerprint()
	case withCA || withSigning:
		if _, err := pki.Open(ctx, s, box); err != nil {
			s.Close()
			t.Fatal(err)
		}
		drop := "pki.signing"
		if !withCA {
			drop = "pki.ca"
		}
		if err := s.Set(ctx, drop, nil); err != nil {
			s.Close()
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	cfgPath := writeServerConfig(t, "data_dir: "+dataDir+"\nmaster_key:\n  file: "+keyPath+"\n")
	return backupFixture{
		dataDir:    dataDir,
		configPath: cfgPath,
		keyPath:    keyPath,
		keyText:    strings.TrimSpace(string(rawKey)),
		fp:         fp,
	}
}

func writeServerConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "server.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = Run(t.Context(), args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

func assertNoBackupStaging(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".runherd-backup-") {
			t.Errorf("leftover staging entry %q in %s", e.Name(), dir)
		}
	}
}

func TestBackupCommand(t *testing.T) {
	t.Run("valid_and_verify", func(t *testing.T) {
		f := seedBackupFixture(t, true, true)
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "runherd.db")

		code, out, errOut := runCLI(t, "backup", dst, "--config", f.configPath)
		if code != 0 {
			t.Fatalf("backup exit=%d stdout=%q stderr=%q", code, out, errOut)
		}
		if !strings.Contains(out, dst+" is complete.") || !strings.Contains(out, f.keyPath) {
			t.Fatalf("unexpected backup output: %q", out)
		}
		info, err := os.Lstat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("backup mode = %o, want 600", info.Mode().Perm())
		}
		assertNoBackupStaging(t, dstDir)

		code, out, errOut = runCLI(t, "backup", "verify", dst, "--config", f.configPath)
		if code != 0 {
			t.Fatalf("verify exit=%d stdout=%q stderr=%q", code, out, errOut)
		}
		if !strings.Contains(out, f.fp) || strings.Contains(out, f.keyText) || strings.Contains(errOut, f.keyText) {
			t.Fatalf("unexpected verify output: stdout=%q stderr=%q", out, errOut)
		}
	})

	t.Run("literal_file_prefix", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("colon is not a valid filename character on Windows")
		}
		f := seedBackupFixture(t, true, true)
		dir := t.TempDir()
		t.Chdir(dir)
		const dst = "file:archive.db"
		if code, _, stderr := runCLI(t, "backup", dst, "--config", f.configPath); code != 0 {
			t.Fatalf("backup failed: %s", stderr)
		}
		if code, out, stderr := runCLI(t, "backup", "verify", filepath.Join(dir, dst), "--config", f.configPath); code != 0 || !strings.Contains(out, f.fp) {
			t.Fatalf("verify: %s %s", out, stderr)
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) != 1 || files[0].Name() != dst {
			t.Fatalf("unexpected backup contents %v: %v", files, err)
		}
	})

	t.Run("backup_does_not_require_master_key", func(t *testing.T) {
		f := seedBackupFixture(t, true, true)
		if err := os.Remove(f.keyPath); err != nil {
			t.Fatal(err)
		}
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "nokey.db")
		code, out, errOut := runCLI(t, "backup", dst, "--config", f.configPath)
		if code != 0 {
			t.Fatalf("backup without master key exit=%d stdout=%q stderr=%q", code, out, errOut)
		}
		if _, err := os.Stat(f.keyPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("backup created master key: %v", err)
		}
		assertNoBackupStaging(t, dstDir)
	})

	t.Run("refuses_existing_backup", func(t *testing.T) {
		f := seedBackupFixture(t, true, true)
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "existing.db")
		if err := os.WriteFile(dst, []byte("keep-old"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, _, _ := runCLI(t, "backup", dst, "--config", f.configPath)
		if code == 0 {
			t.Fatal("backup overwrote existing file")
		}
		if got, err := os.ReadFile(dst); err != nil || string(got) != "keep-old" {
			t.Fatalf("existing file changed: %q, %v", got, err)
		}
		assertNoBackupStaging(t, dstDir)
	})

	t.Run("rejects_missing_or_empty_pki_and_uninitialized_db", func(t *testing.T) {
		cases := []struct {
			name   string
			setup  func(t *testing.T) string
			expect string
		}{
			{
				name: "missing_both_pki",
				setup: func(t *testing.T) string {
					return seedBackupFixture(t, false, false).configPath
				},
				expect: "pki.ca",
			},
			{
				name: "missing_signing",
				setup: func(t *testing.T) string {
					return seedBackupFixture(t, true, false).configPath
				},
				expect: "pki.signing",
			},
			{
				name: "missing_ca",
				setup: func(t *testing.T) string {
					return seedBackupFixture(t, false, true).configPath
				},
				expect: "pki.ca",
			},
			{
				name: "empty_ca",
				setup: func(t *testing.T) string {
					f := seedBackupFixture(t, true, true)
					s, err := store.Open(t.Context(), "", filepath.Join(f.dataDir, store.File))
					if err != nil {
						t.Fatal(err)
					}
					if err := s.Set(t.Context(), "pki.ca", []byte{}); err != nil {
						s.Close()
						t.Fatal(err)
					}
					s.Close()
					return f.configPath
				},
				expect: "pki.ca",
			},
			{
				name: "empty_signing",
				setup: func(t *testing.T) string {
					f := seedBackupFixture(t, true, true)
					s, err := store.Open(t.Context(), "", filepath.Join(f.dataDir, store.File))
					if err != nil {
						t.Fatal(err)
					}
					if err := s.Set(t.Context(), "pki.signing", []byte{}); err != nil {
						s.Close()
						t.Fatal(err)
					}
					s.Close()
					return f.configPath
				},
				expect: "pki.signing",
			},
			{
				name: "empty_file",
				setup: func(t *testing.T) string {
					dir := t.TempDir()
					if err := os.WriteFile(filepath.Join(dir, store.File), nil, 0600); err != nil {
						t.Fatal(err)
					}
					return writeServerConfig(t, "data_dir: "+dir+"\n")
				},
				expect: "initialized",
			},
			{
				name: "uninitialized_generic_sqlite",
				setup: func(t *testing.T) string {
					dir := t.TempDir()
					db, err := sql.Open("sqlite", filepath.Join(dir, store.File))
					if err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec("CREATE TABLE demo (id INTEGER PRIMARY KEY)"); err != nil {
						db.Close()
						t.Fatal(err)
					}
					db.Close()
					return writeServerConfig(t, "data_dir: "+dir+"\n")
				},
				expect: "initialized",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfgPath := tc.setup(t)
				dstDir := t.TempDir()
				dst := filepath.Join(dstDir, "should-not-exist.db")
				code, _, errOut := runCLI(t, "backup", dst, "--config", cfgPath)
				if code == 0 {
					t.Fatalf("backup unexpectedly succeeded (stderr=%q)", errOut)
				}
				if !strings.Contains(errOut, tc.expect) {
					t.Errorf("stderr = %q, want substring %q", errOut, tc.expect)
				}
				if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("partial backup published: %v", err)
				}
				assertNoBackupStaging(t, dstDir)
			})
		}
	})

	t.Run("postgres_and_args_and_dot_slash_verify", func(t *testing.T) {
		pgCfg := writeServerConfig(t, "database: postgres://user:pass@127.0.0.1:5432/runherd\n")
		code, _, errOut := runCLI(t, "backup", filepath.Join(t.TempDir(), "pg.db"), "--config", pgCfg)
		if code == 0 || !strings.Contains(errOut, "pg_dump") {
			t.Fatalf("postgres backup: code=%d stderr=%q", code, errOut)
		}
		if code, _, _ := runCLI(t, "backup"); code == 0 {
			t.Error("backup with no args succeeded")
		}
		if code, _, _ := runCLI(t, "backup", "verify"); code == 0 {
			t.Error("backup verify with no file succeeded")
		}
		f := seedBackupFixture(t, true, true)
		workDir := t.TempDir()
		t.Chdir(workDir)
		code, out, errOut := runCLI(t, "backup", "./verify", "--config", f.configPath)
		if code != 0 {
			t.Fatalf("backup ./verify exit=%d stdout=%q stderr=%q", code, out, errOut)
		}
		if _, err := os.Stat(filepath.Join(workDir, "verify")); err != nil {
			t.Fatalf("expected ./verify snapshot: %v", err)
		}
	})
}

func TestBackupVerifyCommand(t *testing.T) {
	makeBackup := func(t *testing.T) (backupFixture, string) {
		t.Helper()
		f := seedBackupFixture(t, true, true)
		snap := filepath.Join(t.TempDir(), "snap.db")
		if err := store.Copy(t.Context(), f.dataDir, snap); err != nil {
			t.Fatal(err)
		}
		return f, snap
	}

	t.Run("flag_orders_and_json", func(t *testing.T) {
		f, snap := makeBackup(t)
		for _, args := range [][]string{
			{"backup", "verify", snap, "--config", f.configPath},
			{"backup", "verify", "--config", f.configPath, snap},
			{"backup", "--config", f.configPath, "verify", snap},
		} {
			code, out, errOut := runCLI(t, args...)
			if code != 0 || !strings.Contains(out, f.fp) {
				t.Fatalf("args=%v code=%d stdout=%q stderr=%q", args, code, out, errOut)
			}
			if strings.Contains(out, f.keyText) || strings.Contains(errOut, f.keyText) {
				t.Fatalf("secret leaked for args=%v", args)
			}
		}
		code, out, errOut := runCLI(t, "backup", "verify", snap, "--config", f.configPath, "--json")
		if code != 0 {
			t.Fatalf("json exit=%d stdout=%q stderr=%q", code, out, errOut)
		}
		var got struct {
			File          string `json:"file"`
			Valid         bool   `json:"valid"`
			CAFingerprint string `json:"ca_fingerprint"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("invalid json %q: %v", out, err)
		}
		if got.File != snap || !got.Valid || got.CAFingerprint != f.fp {
			t.Fatalf("unexpected json: %+v", got)
		}
		if strings.Contains(out, f.keyText) || strings.Contains(errOut, f.keyText) {
			t.Fatal("secret leaked in json output")
		}
	})

	t.Run("closed_wal_snapshot_unchanged", func(t *testing.T) {
		f := seedBackupFixture(t, true, true)
		walPath := filepath.Join(f.dataDir, store.File)
		beforeBytes, err := os.ReadFile(walPath)
		if err != nil {
			t.Fatal(err)
		}
		beforeInfo, err := os.Stat(walPath)
		if err != nil {
			t.Fatal(err)
		}
		code, _, errOut := runCLI(t, "backup", "verify", walPath, "--config", f.configPath)
		if code != 0 {
			t.Fatalf("verify closed wal exit=%d stderr=%q", code, errOut)
		}
		afterBytes, err := os.ReadFile(walPath)
		if err != nil {
			t.Fatal(err)
		}
		afterInfo, err := os.Stat(walPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(beforeBytes, afterBytes) || !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
			t.Fatal("verify modified the supplied WAL snapshot")
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(walPath + suffix); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("verify created sidecar %s%s: %v", walPath, suffix, err)
			}
		}
	})

	t.Run("wrong_and_missing_master_key", func(t *testing.T) {
		f, snap := makeBackup(t)
		beforeBytes, err := os.ReadFile(snap)
		if err != nil {
			t.Fatal(err)
		}

		// Missing master key must fail and must never create a key file.
		missingKey := filepath.Join(t.TempDir(), "missing.key")
		missingCfg := writeServerConfig(t, "data_dir: "+f.dataDir+"\nmaster_key:\n  file: "+missingKey+"\n")
		code, out, errOut := runCLI(t, "backup", "verify", snap, "--config", missingCfg)
		if code == 0 {
			t.Fatal("verify succeeded with missing master key")
		}
		if _, err := os.Lstat(missingKey); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("verify created master key file: %v", err)
		}
		if strings.Contains(out, f.keyText) || strings.Contains(errOut, f.keyText) {
			t.Fatal("secret leaked on missing master key")
		}

		// Wrong master key must fail and never log either key.
		wrongDir := t.TempDir()
		wrongKeyPath := filepath.Join(wrongDir, "master.key")
		if _, err := secrets.Open(t.Context(), config.KeySource{File: wrongKeyPath}, true); err != nil {
			t.Fatal(err)
		}
		wrongKeyRaw, err := os.ReadFile(wrongKeyPath)
		if err != nil {
			t.Fatal(err)
		}
		wrongKeyText := strings.TrimSpace(string(wrongKeyRaw))
		wrongCfg := writeServerConfig(t, "data_dir: "+f.dataDir+"\nmaster_key:\n  file: "+wrongKeyPath+"\n")
		code, out, errOut = runCLI(t, "backup", "verify", snap, "--config", wrongCfg)
		if code == 0 || !strings.Contains(errOut, "master key") {
			t.Fatalf("wrong key verify: code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		for _, secret := range []string{f.keyText, wrongKeyText} {
			if strings.Contains(out, secret) || strings.Contains(errOut, secret) {
				t.Fatal("master key leaked in verify output")
			}
		}
		if afterBytes, err := os.ReadFile(snap); err != nil || !bytes.Equal(beforeBytes, afterBytes) {
			t.Fatal("verify modified snapshot on key mismatch")
		}
	})

	t.Run("missing_corrupt_uninitialized_and_sidecars", func(t *testing.T) {
		f, snap := makeBackup(t)

		// Missing file must not be created.
		missingSnap := filepath.Join(t.TempDir(), "missing.db")
		if code, _, _ := runCLI(t, "backup", "verify", missingSnap, "--config", f.configPath); code == 0 {
			t.Error("verify succeeded on missing file")
		}
		if _, err := os.Lstat(missingSnap); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("verify created missing snapshot: %v", err)
		}

		// Empty file must remain empty.
		emptySnap := filepath.Join(t.TempDir(), "empty.db")
		if err := os.WriteFile(emptySnap, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, _ := runCLI(t, "backup", "verify", emptySnap, "--config", f.configPath); code == 0 {
			t.Error("verify succeeded on empty file")
		}
		if info, err := os.Stat(emptySnap); err != nil || info.Size() != 0 {
			t.Errorf("empty file changed: info=%v err=%v", info, err)
		}

		// Non-SQLite file.
		garbage := filepath.Join(t.TempDir(), "garbage.db")
		if err := os.WriteFile(garbage, []byte("plain text"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, _ := runCLI(t, "backup", "verify", garbage, "--config", f.configPath); code == 0 {
			t.Error("verify succeeded on non-SQLite file")
		}

		// Companion WAL file must be rejected as non-standalone.
		walSnap := filepath.Join(t.TempDir(), "live.db")
		if err := store.Copy(t.Context(), f.dataDir, walSnap); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(walSnap+"-wal", []byte("wal"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errOut := runCLI(t, "backup", "verify", walSnap, "--config", f.configPath); code == 0 || !strings.Contains(errOut, "not standalone") {
			t.Errorf("verify with -wal: code=%d stderr=%q", code, errOut)
		}

		// Corrupt SQLite snapshot must fail quick_check without modifying file.
		corruptDir := t.TempDir()
		corruptSnap := filepath.Join(corruptDir, "corrupt.db")
		if err := store.Copy(t.Context(), f.dataDir, corruptSnap); err != nil {
			t.Fatal(err)
		}
		rawCorrupt, err := os.ReadFile(corruptSnap)
		if err != nil {
			t.Fatal(err)
		}
		for i := len(rawCorrupt) / 2; i < len(rawCorrupt)/2+256 && i < len(rawCorrupt); i++ {
			rawCorrupt[i] ^= 0xff
		}
		if err := os.WriteFile(corruptSnap, rawCorrupt, 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, errOut := runCLI(t, "backup", "verify", corruptSnap, "--config", f.configPath); code == 0 {
			t.Error("verify succeeded on corrupt snapshot")
		} else if !strings.Contains(errOut, "quick_check") {
			t.Logf("corrupt snapshot rejected with: %q", errOut)
		}
		if afterCorrupt, err := os.ReadFile(corruptSnap); err != nil || !bytes.Equal(rawCorrupt, afterCorrupt) {
			t.Error("verify modified corrupt snapshot")
		}

		// Uninitialized Runherd schema (missing pki.ca/pki.signing) must fail without generating keys.
		uninit := seedBackupFixture(t, false, false)
		uninitSnap := filepath.Join(t.TempDir(), "uninit.db")
		if err := store.Copy(t.Context(), uninit.dataDir, uninitSnap); err != nil {
			t.Fatal(err)
		}
		beforeUninit, err := os.ReadFile(uninitSnap)
		if err != nil {
			t.Fatal(err)
		}
		if code, _, errOut := runCLI(t, "backup", "verify", uninitSnap, "--config", uninit.configPath); code == 0 || !strings.Contains(errOut, "pki.ca") {
			t.Errorf("verify uninitialized: code=%d stderr=%q", code, errOut)
		}
		if afterUninit, err := os.ReadFile(uninitSnap); err != nil || !bytes.Equal(beforeUninit, afterUninit) {
			t.Error("verify modified uninitialized snapshot")
		}

		// Missing pki.signing only must fail without generating it.
		noSign := seedBackupFixture(t, true, false)
		noSignSnap := filepath.Join(t.TempDir(), "nosign.db")
		if err := store.Copy(t.Context(), noSign.dataDir, noSignSnap); err != nil {
			t.Fatal(err)
		}
		if code, _, errOut := runCLI(t, "backup", "verify", noSignSnap, "--config", noSign.configPath); code == 0 || !strings.Contains(errOut, "pki.signing") {
			t.Errorf("verify missing signing: code=%d stderr=%q", code, errOut)
		}

		// Corrupted pki.signing sealed blob must fail without logging secrets.
		badSign := seedBackupFixture(t, true, true)
		s, err := store.Open(t.Context(), "", filepath.Join(badSign.dataDir, store.File))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Set(t.Context(), "pki.signing", []byte{1, 2, 3, 4}); err != nil {
			s.Close()
			t.Fatal(err)
		}
		s.Close()
		badSignSnap := filepath.Join(t.TempDir(), "badsign.db")
		if err := store.Copy(t.Context(), badSign.dataDir, badSignSnap); err != nil {
			t.Fatal(err)
		}
		if code, out, errOut := runCLI(t, "backup", "verify", badSignSnap, "--config", badSign.configPath); code == 0 ||
			strings.Contains(out, badSign.keyText) || strings.Contains(errOut, badSign.keyText) {
			t.Errorf("verify corrupt signing: code=%d stdout=%q stderr=%q", code, out, errOut)
		}

		// PostgreSQL config rejected.
		pgCfg := writeServerConfig(t, "database: postgres://user:pass@127.0.0.1:5432/runherd\n")
		if code, _, errOut := runCLI(t, "backup", "verify", snap, "--config", pgCfg); code == 0 || !strings.Contains(errOut, "PostgreSQL") {
			t.Errorf("verify postgres: code=%d stderr=%q", code, errOut)
		}
	})

	t.Run("rejects_missing_table_and_column", func(t *testing.T) {
		f, _ := makeBackup(t)
		dropTableSnap := filepath.Join(t.TempDir(), "missing-table.db")
		if code, _, errOut := runCLI(t, "backup", dropTableSnap, "--config", f.configPath); code != 0 {
			t.Fatalf("backup setup failed: code=%d stderr=%q", code, errOut)
		}
		db, err := sql.Open("sqlite", dropTableSnap)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), "DROP TABLE cache_blobs"); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if code, _, errOut := runCLI(t, "backup", "verify", dropTableSnap, "--config", f.configPath); code == 0 || !strings.Contains(errOut, "cache_blobs") {
			t.Errorf("verify missing cache_blobs: code=%d stderr=%q", code, errOut)
		}

		dropColSnap := filepath.Join(t.TempDir(), "missing-col.db")
		if code, _, errOut := runCLI(t, "backup", dropColSnap, "--config", f.configPath); code != 0 {
			t.Fatalf("backup setup failed: code=%d stderr=%q", code, errOut)
		}
		db, err = sql.Open("sqlite", dropColSnap)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), "DROP TABLE cache_blobs; CREATE TABLE cache_blobs (digest TEXT NOT NULL, agent_id TEXT NOT NULL, size BIGINT NOT NULL, unused_since BIGINT NOT NULL, PRIMARY KEY (digest, agent_id))"); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if code, _, errOut := runCLI(t, "backup", "verify", dropColSnap, "--config", f.configPath); code == 0 ||
			!strings.Contains(errOut, "cache_blobs") || !strings.Contains(errOut, "tier") {
			t.Errorf("verify missing cache_blobs.tier: code=%d stderr=%q", code, errOut)
		}
	})

	t.Run("rejects_bad_signing_seed_length_without_panic", func(t *testing.T) {
		f := seedBackupFixture(t, true, true)
		box, err := secrets.Open(t.Context(), config.KeySource{File: f.keyPath}, false)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := box.Seal("pki.signing", []byte("too-short"))
		if err != nil {
			t.Fatal(err)
		}
		s, err := store.Open(t.Context(), "", filepath.Join(f.dataDir, store.File))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Set(t.Context(), "pki.signing", sealed); err != nil {
			s.Close()
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		badSnap := filepath.Join(t.TempDir(), "badseed.db")
		if err := store.Copy(t.Context(), f.dataDir, badSnap); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := runCLI(t, "backup", "verify", badSnap, "--config", f.configPath)
		if code == 0 || !strings.Contains(errOut, "pki.signing") || !strings.Contains(errOut, "seed length") {
			t.Errorf("verify bad signing seed: code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		if strings.Contains(out, f.keyText) || strings.Contains(errOut, f.keyText) {
			t.Fatal("master key leaked on bad signing seed")
		}
	})

	t.Run("backup_refuses_conflicting_sidecar", func(t *testing.T) {
		f := seedBackupFixture(t, true, true)
		dstDir := t.TempDir()
		dst := filepath.Join(dstDir, "snap.db")
		if err := os.WriteFile(dst+"-wal", []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, _, errOut := runCLI(t, "backup", dst, "--config", f.configPath)
		if code == 0 || !strings.Contains(errOut, "companion file") {
			t.Errorf("backup with conflicting sidecar: code=%d stderr=%q", code, errOut)
		}
		if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("backup published snapshot beside sidecar: %v", err)
		}
		assertNoBackupStaging(t, dstDir)
	})
}
