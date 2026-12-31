package store

import (
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func TestStateTracesIgnoresLeadTokenAndReportsState(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, "", t.TempDir()+"/runherd.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Fresh DB has no traces.
	if traces, err := db.StateTraces(ctx); err != nil || len(traces) != 0 {
		t.Fatalf("StateTraces(fresh) = (%v, %v), want empty", traces, err)
	}

	// lead.token written by PostgreSQL leadership before bootstrap is ignored.
	if _, err := db.db.ExecContext(ctx, db.sql("INSERT INTO kv (id, value) VALUES (?, ?)"), leadTokenKey, []byte("lead-tok")); err != nil {
		t.Fatal(err)
	}
	if traces, err := db.StateTraces(ctx); err != nil || len(traces) != 0 {
		t.Fatalf("StateTraces(lead.token only) = (%v, %v), want empty", traces, err)
	}

	// Other kv keys are reported unless explicitly ignored.
	if err := db.Set(ctx, "audit.mark", []byte("sealed")); err != nil {
		t.Fatal(err)
	}
	traces, err := db.StateTraces(ctx)
	if err != nil || len(traces) != 1 || traces[0] != "kv:audit.mark" {
		t.Fatalf("StateTraces(audit.mark) = (%v, %v), want [kv:audit.mark]", traces, err)
	}
	if traces, err := db.StateTraces(ctx, "audit.mark"); err != nil || len(traces) != 0 {
		t.Fatalf("StateTraces(ignoring audit.mark) = (%v, %v), want empty", traces, err)
	}

	// Non-empty installation tables are reported even when kv keys are ignored.
	if err := db.AppendAudit(ctx, &api.AuditEvent{Actor: "token:admin", Action: "test"}); err != nil {
		t.Fatal(err)
	}
	traces, err = db.StateTraces(ctx, "audit.mark")
	if err != nil || len(traces) != 1 || traces[0] != "audit" {
		t.Fatalf("StateTraces(audit row) = (%v, %v), want [audit]", traces, err)
	}
}

func TestGetValuesOrStateTraces(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, "", t.TempDir()+"/runherd.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Fresh DB: neither requested keys nor traces.
	vals, traces, err := db.GetValuesOrStateTraces(ctx, "pki.ca", "pki.signing", "pki.initialized")
	if err != nil || len(vals) != 0 || len(traces) != 0 {
		t.Fatalf("fresh = (%v, %v, %v), want empty", vals, traces, err)
	}

	// lead.token alone is ignored.
	if _, err := db.db.ExecContext(ctx, db.sql("INSERT INTO kv (id, value) VALUES (?, ?)"), leadTokenKey, []byte("lead-tok")); err != nil {
		t.Fatal(err)
	}
	vals, traces, err = db.GetValuesOrStateTraces(ctx, "pki.ca", "pki.signing", "pki.initialized")
	if err != nil || len(vals) != 0 || len(traces) != 0 {
		t.Fatalf("lead.token only = (%v, %v, %v), want empty", vals, traces, err)
	}

	// audit.mark without requested keys is reported as preexisting state.
	if err := db.Set(ctx, "audit.mark", []byte("sealed")); err != nil {
		t.Fatal(err)
	}
	vals, traces, err = db.GetValuesOrStateTraces(ctx, "pki.ca", "pki.signing", "pki.initialized")
	if err != nil || len(vals) != 0 || len(traces) != 1 || traces[0] != "kv:audit.mark" {
		t.Fatalf("audit.mark only = (%v, %v, %v), want trace kv:audit.mark", vals, traces, err)
	}

	// Once any requested key is present, it is returned without extra trace scanning.
	if err := db.Set(ctx, "pki.ca", []byte("ca")); err != nil {
		t.Fatal(err)
	}
	vals, traces, err = db.GetValuesOrStateTraces(ctx, "pki.ca", "pki.signing", "pki.initialized")
	if err != nil || string(vals["pki.ca"]) != "ca" || len(traces) != 0 {
		t.Fatalf("with pki.ca = (%v, %v, %v), want pki.ca and nil traces", vals, traces, err)
	}
}
