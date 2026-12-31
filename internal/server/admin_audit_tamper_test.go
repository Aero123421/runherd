package server

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

// TestAdminAuditTidyStopsDroppingWhenTampered verifies that tidy preserves the
// audit log and its start mark when VerifyAudit reports ErrTampered, even with
// a very short retention period.
func TestAdminAuditTidyStopsDroppingWhenTampered(t *testing.T) {
	data, file := t.TempDir(), filepath.Join(t.TempDir(), "audit.jsonl")
	here := func(c *config.Server) {
		c.DataDir, c.Audit.File, c.Audit.Retention = data, file, config.Duration(time.Millisecond)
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
	_, err = db.ExecContext(t.Context(), "UPDATE audit SET actor = 'nobody' WHERE seq = 2")
	adminCheck(t, err)

	time.Sleep(5 * time.Millisecond)

	for i := range 2 {
		adminCheck(t, s.admin.audit.tidy(t.Context(), s.Server))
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
