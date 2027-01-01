package server

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

// TestAdminAuditTidyStopsDroppingWhenTampered verifies that tidy preserves the
// audit log and its start mark when all events have expired but the chain is damaged.
func TestAdminAuditTidyStopsDroppingWhenTampered(t *testing.T) {
	data, file := t.TempDir(), filepath.Join(t.TempDir(), "audit.jsonl")
	here := func(c *config.Server) {
		c.DataDir, c.Audit.File, c.Audit.Retention = data, file, config.Duration(time.Hour)
	}
	s := startServer(t, here)
	c := s.person(api.RoleAdmin)
	for range 4 {
		adminCheck(t, adminDo(t, c, "POST", "resume", nil))
	}
	eventually(t, "the mark", func() bool {
		m, _, err := s.admin.audit.mark(t.Context(), s.Server)
		return err == nil && m.Seq == 4
	})

	db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "runherd.db")+"?_pragma=busy_timeout(5000)")
	adminCheck(t, err)
	defer db.Close()
	changed, err := db.ExecContext(t.Context(), "UPDATE audit SET actor = 'nobody' WHERE seq = 2")
	adminCheck(t, err)
	n, err := changed.RowsAffected()
	adminCheck(t, err)
	if n != 1 {
		t.Fatalf("changed %d rows, want one audit event", n)
	}

	// The startup pass can overlap the writes. Advance only the explicit
	// cleanup pass so the background pass cannot expire untampered events.
	now := time.Now().Add(2 * time.Hour)

	for i := range 2 {
		adminCheck(t, s.admin.audit.tidy(t.Context(), s.Server, now))
		var count int
		adminCheck(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM audit").Scan(&count))
		if count != 4 {
			t.Fatalf("after tidy #%d: audit row count = %d, want 4 (tampered log must not be dropped)", i+1, count)
		}
		m, damage, err := s.admin.audit.mark(t.Context(), s.Server)
		adminCheck(t, err)
		if damage != "" {
			t.Fatalf("unexpected mark damage: %q", damage)
		}
		if m.Start != 0 || m.StartHash != "" {
			t.Fatalf("after tidy #%d: mark advanced start to (%d, %q), want (0, \"\")", i+1, m.Start, m.StartHash)
		}
		if !strings.Contains(m.Damage, "the audit log was changed at or before event 2") {
			t.Fatalf("after tidy #%d: mark damage = %q", i+1, m.Damage)
		}
	}

	if got := adminGet[api.AuditVerifyResponse](t, c, "audit/verify"); !strings.Contains(got.Problem, "the audit log was changed at or before event 2") {
		t.Fatalf("verify = %+v", got)
	}
	if !slices.ContainsFunc(adminGet[api.Overview](t, c, "overview").Problems, func(p api.Problem) bool {
		return p.Subject == "audit log" && strings.Contains(p.Message, "the audit log was changed at or before event 2")
	}) {
		t.Fatalf("overview problems did not include tampering report")
	}
}

// TestAdminAuditVerifyReportsMarkDamageAndChainTamper verifies that when both
// the audit mark is damaged/removed and the chain is tampered, audit/verify
// reports both details instead of hiding ErrTampered.
func TestAdminAuditVerifyReportsMarkDamageAndChainTamper(t *testing.T) {
	for name, markSQL := range map[string]struct {
		stmt string
		want string
	}{
		"removed_and_tampered":  {"DELETE FROM kv WHERE id = 'audit.mark'", "mark at the end of the audit log was removed"},
		"replaced_and_tampered": {"UPDATE kv SET value = 'x' WHERE id = 'audit.mark'", "mark at the end of the audit log was replaced"},
	} {
		t.Run(name, func(t *testing.T) {
			data, file := t.TempDir(), filepath.Join(t.TempDir(), "audit.jsonl")
			here := func(c *config.Server) { c.DataDir, c.Audit.File = data, file }
			s := startServer(t, here)
			c := s.person(api.RoleAdmin)
			for range 4 {
				adminCheck(t, adminDo(t, c, "POST", "resume", nil))
			}
			eventually(t, "the mark", func() bool {
				m, _, err := s.admin.audit.mark(t.Context(), s.Server)
				return err == nil && m.Seq == 4
			})
			db, err := sql.Open("sqlite", "file:"+filepath.Join(data, "runherd.db")+"?_pragma=busy_timeout(5000)")
			adminCheck(t, err)
			defer db.Close()
			_, err = db.ExecContext(t.Context(), "UPDATE audit SET actor = 'nobody' WHERE seq = 2; "+markSQL.stmt)
			adminCheck(t, err)

			got := adminGet[api.AuditVerifyResponse](t, c, "audit/verify")
			if !strings.Contains(got.Problem, markSQL.want) {
				t.Fatalf("verify missing mark damage %q: %+v", markSQL.want, got)
			}
			if !strings.Contains(got.Problem, "the audit log was changed at or before event 2") {
				t.Fatalf("verify hid chain tamper detail: %+v", got)
			}
		})
	}
}

// TestAdminAuditAndPKIRefuseDeleteAllThreePKIKeys verifies that deleting
// pki.ca, pki.signing, and pki.initialized on an existing database must not
// reset audit.mark or regenerate a fresh CA.
func TestAdminAuditAndPKIRefuseDeleteAllThreePKIKeys(t *testing.T) {
	cases := []struct {
		name      string
		extraSQL  string
		wantTrace string
	}{
		{name: "keep_audit_and_mark", extraSQL: "", wantTrace: "audit"},
		{name: "delete_audit_keep_mark", extraSQL: "DELETE FROM audit", wantTrace: "kv:audit.mark"},
		{name: "delete_mark_keep_audit", extraSQL: "DELETE FROM kv WHERE id = 'audit.mark'", wantTrace: "audit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, file := t.TempDir(), filepath.Join(t.TempDir(), "audit.jsonl")
			var cfg config.Server
			var origMark []byte
			t.Run("setup", func(t *testing.T) {
				s := startServer(t, func(c *config.Server) { c.DataDir, c.Audit.File = data, file })
				cfg = s.cfg
				c := s.person(api.RoleAdmin)
				for range 3 {
					adminCheck(t, adminDo(t, c, "POST", "resume", nil))
				}
				eventually(t, "the mark", func() bool {
					m, _, err := s.admin.audit.mark(t.Context(), s.Server)
					return err == nil && m.Seq == 3
				})
				var err error
				origMark, err = s.db.Get(t.Context(), adminMarkKey)
				adminCheck(t, err)
			})

			dbPath := filepath.Join(data, store.File)
			db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
			adminCheck(t, err)
			_, err = db.ExecContext(t.Context(), "DELETE FROM kv WHERE id IN ('pki.ca', 'pki.signing', 'pki.initialized')")
			adminCheck(t, err)
			if tc.extraSQL != "" {
				_, err = db.ExecContext(t.Context(), tc.extraSQL)
				adminCheck(t, err)
			}
			adminCheck(t, db.Close())

			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			if srv, err := New(t.Context(), cfg, log); err == nil {
				srv.db.Close()
				t.Fatalf("New succeeded after deleting all PKI keys (%s)", tc.name)
			} else if !strings.Contains(err.Error(), tc.wantTrace) {
				t.Fatalf("New error = %v, want mention of %q", err, tc.wantTrace)
			}

			// Directly verify prepare()+pki.OpenWith() and pki.Open() refuse without overwriting audit.mark.
			st, err := store.Open(t.Context(), "", dbPath)
			adminCheck(t, err)
			defer st.Close()
			box, err := secrets.Open(t.Context(), cfg.MasterKey, false)
			adminCheck(t, err)
			fake := &Server{cfg: cfg, log: log, db: st, box: box}
			initial, err := fake.admin.audit.prepare(fake)
			adminCheck(t, err)
			if _, err := pki.OpenWith(t.Context(), st, box, initial); err == nil {
				t.Fatalf("pki.OpenWith succeeded after deleting all PKI keys (%s)", tc.name)
			}
			if _, err := pki.Open(t.Context(), st, box); err == nil {
				t.Fatalf("pki.Open succeeded after deleting all PKI keys (%s)", tc.name)
			}
			if tc.name != "delete_mark_keep_audit" {
				afterMark, err := st.Get(t.Context(), adminMarkKey)
				adminCheck(t, err)
				if string(afterMark) != string(origMark) {
					t.Fatalf("audit.mark was mutated after refused restart")
				}
			}
		})
	}
}

// TestServerBootAtomicallyWritesAuditMarkAndPKI verifies that fresh boot writes
// audit.mark and all PKI keys together, refuses an orphan empty audit.mark, and
// preserves missing-mark detection on older pre-marker databases.
func TestServerBootAtomicallyWritesAuditMarkAndPKI(t *testing.T) {
	t.Run("fresh_boot_commits_all_four_keys", func(t *testing.T) {
		data := t.TempDir()
		s := startServer(t, func(c *config.Server) { c.DataDir = data })
		vals, err := s.db.GetValues(t.Context(), "pki.ca", "pki.signing", "pki.initialized", adminMarkKey)
		adminCheck(t, err)
		if len(vals) != 4 {
			t.Fatalf("expected 4 bootstrap keys after fresh start, got %d (%v)", len(vals), vals)
		}
		m, damage, err := s.admin.audit.mark(t.Context(), s.Server)
		adminCheck(t, err)
		if damage != "" || m.Seq != 0 || m.Hash != "" || m.Damage != "" {
			t.Fatalf("unexpected initial mark: (%+v, %q)", m, damage)
		}
	})

	t.Run("orphan_empty_audit_mark_refused", func(t *testing.T) {
		dir := t.TempDir()
		keyPath := filepath.Join(dir, "key")
		dbPath := filepath.Join(dir, store.File)
		box, err := secrets.Open(t.Context(), config.KeySource{File: keyPath}, true)
		adminCheck(t, err)
		st, err := store.Open(t.Context(), "", dbPath)
		adminCheck(t, err)
		sealed, err := box.Seal(adminMarkKey, []byte(`{"seq":0,"hash":""}`))
		adminCheck(t, err)
		adminCheck(t, st.Set(t.Context(), adminMarkKey, sealed))
		adminCheck(t, st.Close())

		cfg := config.Server{DataDir: dir, MasterKey: config.KeySource{File: keyPath}}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		if srv, err := New(t.Context(), cfg, log); err == nil {
			srv.db.Close()
			t.Fatal("New accepted orphan empty audit.mark without PKI keys")
		} else if !strings.Contains(err.Error(), adminMarkKey) {
			t.Fatalf("New error = %v, want mention of %q", err, adminMarkKey)
		}

		st, err = store.Open(t.Context(), "", dbPath)
		adminCheck(t, err)
		defer st.Close()
		fake := &Server{cfg: cfg, log: log, db: st, box: box}
		initial, err := fake.admin.audit.prepare(fake)
		adminCheck(t, err)
		if _, err := pki.OpenWith(t.Context(), st, box, initial); err == nil || !strings.Contains(err.Error(), adminMarkKey) {
			t.Fatalf("OpenWith = %v, want error mentioning %q", err, adminMarkKey)
		}
		vals, err := st.GetValues(t.Context(), "pki.ca", "pki.signing", "pki.initialized", adminMarkKey)
		adminCheck(t, err)
		if len(vals) != 1 || string(vals[adminMarkKey]) != string(sealed) {
			t.Fatalf("refused boot mutated DB keys: %v", vals)
		}
	})

	t.Run("pre_upgrade_missing_mark_not_recreated", func(t *testing.T) {
		data := t.TempDir()
		var cfg config.Server
		var origFP string
		t.Run("setup", func(t *testing.T) {
			s := startServer(t, func(c *config.Server) { c.DataDir = data })
			cfg = s.cfg
			origFP = s.ca.Fingerprint()
		})
		dbPath := filepath.Join(data, store.File)
		raw, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
		adminCheck(t, err)
		_, err = raw.ExecContext(t.Context(), "DELETE FROM kv WHERE id IN ('pki.initialized', 'audit.mark')")
		adminCheck(t, err)
		adminCheck(t, raw.Close())

		s := startServer(t, func(c *config.Server) { *c = cfg })
		if s.ca.Fingerprint() != origFP {
			t.Fatalf("CA fingerprint changed on pre-upgrade restart")
		}
		vals, err := s.db.GetValues(t.Context(), "pki.initialized", adminMarkKey)
		adminCheck(t, err)
		if _, ok := vals["pki.initialized"]; !ok {
			t.Fatal("pre-upgrade restart did not backfill pki.initialized")
		}
		if _, damage, err := s.admin.audit.mark(t.Context(), s.Server); err != nil {
			t.Fatal(err)
		} else if damage != "" {
			// audit.run may already have recorded the missing-mark damage; either
			// way verify the server reported it.
			if !strings.Contains(damage, "removed") {
				t.Fatalf("unexpected mark damage: %q", damage)
			}
		} else {
			got := adminGet[api.AuditVerifyResponse](t, s.person(api.RoleAdmin), "audit/verify")
			if !strings.Contains(got.Problem, "removed") {
				t.Fatalf("expected missing-mark damage to be preserved after pre-upgrade restart, got %+v", got)
			}
		}
	})
}

// TestAdminTargetsExcludesRunnerDone verifies that GET /api/v1/targets and
// PATCH /api/v1/targets/... exclude RunnerDone VMs just like GET /overview.
func TestAdminTargetsExcludesRunnerDone(t *testing.T) {
	s := adminWorld(t)
	ctx := t.Context()
	var runVMID string
	for _, i := range s.fleet.Instances(nil) {
		if i.JobID == "job_run" {
			runVMID = i.ID
			break
		}
	}
	if runVMID == "" {
		t.Fatal("job_run VM not found")
	}
	adminCheck(t, s.fleet.Finished(ctx, runVMID))

	op := s.person(api.RoleOperator)
	targets := adminGet[[]api.Target](t, op, "targets")
	overview := adminGet[api.Overview](t, op, "overview")
	byName := map[string]int{}
	for _, tgt := range overview.Targets {
		byName[tgt.Name] = tgt.Running
	}
	for _, tgt := range targets {
		if tgt.Running != byName[tgt.Name] {
			t.Errorf("target %s: GET /targets running=%d, GET /overview running=%d", tgt.Name, tgt.Running, byName[tgt.Name])
		}
		if tgt.Name == "acme" && tgt.Running != 0 {
			t.Errorf("acme target running = %d, want 0 after RunnerDone", tgt.Running)
		}
		if tgt.Name == "me/site" && tgt.Running != 1 {
			t.Errorf("me/site target running = %d, want 1", tgt.Running)
		}
	}
	var updated api.Target
	_, err := op.Do(ctx, "PATCH", "/api/v1/targets/acme", api.UpdateTargetRequest{Paused: new(true)}, &updated)
	adminCheck(t, err)
	if updated.Running != 0 {
		t.Errorf("PATCH targets/acme running = %d, want 0 after RunnerDone", updated.Running)
	}
}

func TestAuditMarkRejectsStaleWrite(t *testing.T) {
	s, _ := openCleanupTestServer(t)
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	adminCheck(t, err)
	s.box = box
	log := &s.admin.audit
	initial, err := log.prepare(s)
	adminCheck(t, err)
	for _, replacement := range [][]byte{nil, {}, []byte("changed")} {
		adminCheck(t, s.db.Set(t.Context(), adminMarkKey, initial[adminMarkKey]))
		old, damage, err := log.mark(t.Context(), s)
		adminCheck(t, err)
		if damage != "" {
			t.Fatal(damage)
		}
		// The stored mark changes between the retention check and saving it.
		adminCheck(t, s.db.Set(t.Context(), adminMarkKey, replacement))
		if err := log.set(t.Context(), s, &old); err == nil {
			t.Error("an outdated writer replaced the current audit mark")
		}
		adminCheck(t, log.pass(t.Context(), s))
		saved, _, err := log.mark(t.Context(), s)
		adminCheck(t, err)
		if saved.Damage == "" {
			t.Error("the next audit pass lost the change")
		}
	}
}

type auditHookHandler struct {
	onDamage func()
	onBehind func()
}

func (h *auditHookHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *auditHookHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *auditHookHandler) WithGroup(string) slog.Handler            { return h }
func (h *auditHookHandler) Handle(_ context.Context, r slog.Record) error {
	switch {
	case strings.Contains(r.Message, "mark at the end of the audit log was replaced") && h.onDamage != nil:
		h.onDamage()
	case strings.Contains(r.Message, "the audit log is behind, trying again") && h.onBehind != nil:
		h.onBehind()
	}
	return nil
}

// TestAdminAuditMarkConflictBacksOff verifies that CAS conflicts on audit.mark
// do not hot-loop via self-poke or external poke and do not repeatedly append
// the full audit history to audit.file during the retry backoff.
func TestAdminAuditMarkConflictBacksOff(t *testing.T) {
	s, _ := openCleanupTestServer(t)
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	adminCheck(t, err)
	s.box = box
	s.cfg.Audit.File = filepath.Join(t.TempDir(), "audit.jsonl")
	l := &s.admin.audit
	initial, err := l.prepare(s)
	adminCheck(t, err)
	adminCheck(t, s.db.Set(t.Context(), adminMarkKey, initial[adminMarkKey]))
	for range 3 {
		adminCheck(t, s.db.AppendAudit(t.Context(), &api.AuditEvent{Actor: "token:admin", Action: "pause"}))
	}
	adminCheck(t, l.pass(t.Context(), s))
	adminCheck(t, os.WriteFile(s.cfg.Audit.File, nil, 0o600))
	// Start with a replaced mark so pass() sees damage and tries to rewrite it.
	adminCheck(t, s.db.Set(t.Context(), adminMarkKey, []byte("bad-0")))

	var attempts, behind atomic.Int32
	s.log = slog.New(&auditHookHandler{
		onDamage: func() {
			n := attempts.Add(1)
			if n <= 5 {
				_ = s.db.Set(context.Background(), adminMarkKey, []byte("bad-"+string(rune('0'+n))))
				// Simulate concurrent admin activity poking the audit loop.
				l.poke()
			}
		},
		onBehind: func() {
			behind.Add(1)
		},
	})

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	l.run(ctx, s)

	raw, err := os.ReadFile(s.cfg.Audit.File)
	adminCheck(t, err)
	lines := strings.Count(string(raw), "\n")
	if got := attempts.Load(); got != 1 {
		t.Fatalf("audit pass attempts during 300ms CAS conflict = %d, want 1 (behind=%d, lines=%d)", got, behind.Load(), lines)
	}
	if lines != 3 {
		t.Fatalf("audit.file lines = %d, want 3 (no duplicate full-history replay during backoff)", lines)
	}

	// Positive control: once audit.mark stops changing, the next pass succeeds and records Damage.
	s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	adminCheck(t, l.pass(t.Context(), s))
	saved, damage, err := l.mark(t.Context(), s)
	adminCheck(t, err)
	if damage != "" || saved.Seq != 3 || saved.Damage == "" {
		t.Fatalf("post-conflict pass mark = (%+v, %q), want Seq=3 and recorded Damage", saved, damage)
	}
}
