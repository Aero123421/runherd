package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

func TestClaimInstanceAtomicAndRollback(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, "", t.TempDir()+"/runherd.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	now := time.Now().UTC().Truncate(time.Millisecond)
	warm := &Instance{
		ID: "ins_warm", Purpose: api.PurposeWarm, Size: "small",
		AgentID: "agt_1", State: api.InstanceReady, CreatedAt: now, PlacedAt: now, ReadyAt: now,
	}
	pending := &Instance{
		ID: "ins_pend", Purpose: api.PurposeGitLab, Size: "small", Group: "g1",
		SSHKey: "ssh-ed25519 AAA", State: api.InstancePending, CreatedAt: now,
	}
	if err := s.PutInstance(ctx, warm); err != nil {
		t.Fatal(err)
	}
	if err := s.PutInstance(ctx, pending); err != nil {
		t.Fatal(err)
	}
	// Seed cache uploads for both pending and an unrelated VM to verify scoping.
	if _, err := s.db.ExecContext(ctx, s.sql("INSERT INTO cache_uploads (id, agent_id, instance_id, kind, repo_id, scope, key, version, repo, shared, meta, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"),
		"upl_pend", "agt_1", pending.ID, "cache", "r", "s", "k1", "v1", "o/r", 0, "{}", ms(now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, s.sql("INSERT INTO cache_uploads (id, agent_id, instance_id, kind, repo_id, scope, key, version, repo, shared, meta, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"),
		"upl_other", "agt_1", "ins_other", "cache", "r", "s", "k2", "v1", "o/r", 0, "{}", ms(now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}

	countUploads := func(id string) int {
		t.Helper()
		var n int
		if err := s.db.QueryRowContext(ctx, s.sql("SELECT COUNT(*) FROM cache_uploads WHERE instance_id = ?"), id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 1. Failing to persist pending (invalid RFC 3339 year) must roll back warm and uploads.
	badWarm := *warm
	badWarm.Purpose, badWarm.Group, badWarm.SSHKey = pending.Purpose, pending.Group, pending.SSHKey
	badPending := *pending
	badPending.State = api.InstanceGone
	badPending.GoneAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	var marshalErr *json.MarshalerError
	if err := s.ClaimInstance(ctx, &badWarm, &badPending); !errors.As(err, &marshalErr) {
		t.Fatalf("expected JSON marshal error on pending, got %v", err)
	}
	gotWarm, err := s.Instance(ctx, warm.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotWarm.Purpose != api.PurposeWarm || gotWarm.Group != "" || gotWarm.SSHKey != "" {
		t.Fatalf("warm changed after rolled-back ClaimInstance: %+v", gotWarm)
	}
	gotPend, err := s.Instance(ctx, pending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotPend.State != api.InstancePending {
		t.Fatalf("pending changed after rolled-back ClaimInstance: %+v", gotPend)
	}
	if n := countUploads(pending.ID); n != 1 {
		t.Fatalf("pending uploads deleted on rollback: got %d, want 1", n)
	}

	// 2. Canceled context must leave everything unchanged.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	goodWarm := *warm
	goodWarm.Purpose, goodWarm.Group, goodWarm.SSHKey = pending.Purpose, pending.Group, pending.SSHKey
	goodPending := *pending
	goodPending.State, goodPending.GoneAt, goodPending.FinishedAt, goodPending.Reason = api.InstanceGone, now, now, "warm"
	if err := s.ClaimInstance(canceled, &goodWarm, &goodPending); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if gotWarm, _ = s.Instance(ctx, warm.ID); gotWarm.Purpose != api.PurposeWarm {
		t.Fatalf("warm changed after canceled ClaimInstance: %+v", gotWarm)
	}

	// 3. Lost leadership must be rejected by s.tx fencing before writing.
	s.lead.Store(lostLeadState)
	if err := s.ClaimInstance(ctx, &goodWarm, &goodPending); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("expected ErrNotLeader, got %v", err)
	}
	s.lead.Store(nil)
	if gotWarm, _ = s.Instance(ctx, warm.ID); gotWarm.Purpose != api.PurposeWarm {
		t.Fatalf("warm changed after ErrNotLeader: %+v", gotWarm)
	}

	// 4. Success commits warm update, pending closure, and pending upload abort together.
	if err := s.ClaimInstance(ctx, &goodWarm, &goodPending); err != nil {
		t.Fatalf("ClaimInstance failed: %v", err)
	}
	gotWarm, err = s.Instance(ctx, warm.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotWarm.Purpose != api.PurposeGitLab || gotWarm.Group != "g1" || gotWarm.SSHKey != "ssh-ed25519 AAA" {
		t.Fatalf("warm after ClaimInstance = %+v", gotWarm)
	}
	gotPend, err = s.Instance(ctx, pending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotPend.State != api.InstanceGone || gotPend.Reason != "warm" {
		t.Fatalf("pending after ClaimInstance = %+v", gotPend)
	}
	if n := countUploads(pending.ID); n != 0 {
		t.Fatalf("pending uploads = %d, want 0", n)
	}
	if n := countUploads("ins_other"); n != 1 {
		t.Fatalf("unrelated uploads = %d, want 1", n)
	}
}
