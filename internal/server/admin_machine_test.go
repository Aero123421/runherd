package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

func strPtr(s string) *string { return &s }

func TestAdminMachineLabelChanges(t *testing.T) {
	s := startServer(t)
	admin := s.person(api.RoleAdmin)
	op := s.person(api.RoleOperator)
	adminMachine(t, s, "big")
	id := adminGet[api.Machine](t, admin, "machines/big").ID

	doPatch := func(c *httpjson.Client, body any) (api.Machine, error) {
		t.Helper()
		var m api.Machine
		_, err := c.Do(t.Context(), "PATCH", "/api/v1/machines/"+id, body, &m)
		return m, err
	}

	// Start with replacement labels.
	m, err := doPatch(admin, api.UpdateMachineRequest{Labels: map[string]string{"a": "1", "b": "2", "c": "3"}})
	adminCheck(t, err)
	want := map[string]string{"a": "1", "b": "2", "c": "3"}
	if !maps.Equal(m.Labels, want) {
		t.Fatalf("after replace labels = %v, want %v", m.Labels, want)
	}

	// Partial update: add d, update a, set e to empty string, remove b and missing key.
	m, err = doPatch(admin, api.UpdateMachineRequest{
		LabelChanges: map[string]*string{
			"a":       strPtr("10"),
			"b":       nil,
			"d":       strPtr("4"),
			"e":       strPtr(""),
			"missing": nil,
		},
	})
	adminCheck(t, err)
	want = map[string]string{"a": "10", "c": "3", "d": "4", "e": ""}
	if !maps.Equal(m.Labels, want) {
		t.Fatalf("after label_changes = %v, want %v", m.Labels, want)
	}

	// JSON null removes a key while keeping others.
	m, err = doPatch(admin, json.RawMessage(`{"label_changes":{"c":null,"f":"6"}}`))
	adminCheck(t, err)
	want = map[string]string{"a": "10", "d": "4", "e": "", "f": "6"}
	if !maps.Equal(m.Labels, want) {
		t.Fatalf("after json label_changes = %v, want %v", m.Labels, want)
	}

	// Operator cannot use label_changes (add, remove, or empty map).
	for _, body := range []any{
		api.UpdateMachineRequest{LabelChanges: map[string]*string{"k": strPtr("v")}},
		api.UpdateMachineRequest{LabelChanges: map[string]*string{"k": nil}},
		json.RawMessage(`{"label_changes":{}}`),
	} {
		if _, err := doPatch(op, body); !httpjson.IsCode(err, api.CodeForbidden) {
			t.Errorf("operator %v = %v, want forbidden", body, err)
		}
	}

	// Validation errors.
	for _, body := range []any{
		api.UpdateMachineRequest{Labels: map[string]string{"x": "1"}, LabelChanges: map[string]*string{"y": strPtr("2")}},
		json.RawMessage(`{"labels":{},"label_changes":{}}`),
		json.RawMessage(`{"label_changes":{}}`),
		api.UpdateMachineRequest{LabelChanges: map[string]*string{"bad key": strPtr("v")}},
		api.UpdateMachineRequest{LabelChanges: map[string]*string{"bad key": nil}},
		api.UpdateMachineRequest{LabelChanges: map[string]*string{"ok": strPtr("bad\nval")}},
		api.UpdateMachineRequest{LabelChanges: map[string]*string{"ok": strPtr(strings.Repeat("x", 101))}},
	} {
		if _, err := doPatch(admin, body); !httpjson.IsCode(err, api.CodeBadRequest) {
			t.Errorf("bad %v = %v, want bad_request", body, err)
		}
	}

	// Enforce 50-label cap across incremental updates, while allowing replace+delete at cap.
	full := make(map[string]string, 50)
	for i := range 50 {
		full[fmt.Sprintf("k%02d", i)] = "v"
	}
	if _, err := doPatch(admin, api.UpdateMachineRequest{Labels: full}); err != nil {
		t.Fatal(err)
	}
	if _, err := doPatch(admin, api.UpdateMachineRequest{LabelChanges: map[string]*string{"overflow": strPtr("v")}}); !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("overflow label_changes = %v, want bad_request", err)
	}
	m, err = doPatch(admin, api.UpdateMachineRequest{LabelChanges: map[string]*string{"k00": nil, "k50": strPtr("v")}})
	adminCheck(t, err)
	if len(m.Labels) != 50 || m.Labels["k50"] != "v" {
		t.Fatalf("swap at 50 cap got len=%d k50=%q", len(m.Labels), m.Labels["k50"])
	}
	if _, ok := m.Labels["k00"]; ok {
		t.Fatalf("k00 should have been removed")
	}

	// Concurrent partial updates on distinct keys must all survive.
	_, err = doPatch(admin, api.UpdateMachineRequest{Labels: map[string]string{}})
	adminCheck(t, err)
	const n = 20
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("p%02d", i)
			val := fmt.Sprintf("v%02d", i)
			_, errs[i] = admin.Do(t.Context(), "PATCH", "/api/v1/machines/"+id, api.UpdateMachineRequest{
				LabelChanges: map[string]*string{key: &val},
			}, nil)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent patch %d failed: %v", i, err)
		}
	}
	got := adminGet[api.Machine](t, admin, "machines/"+id)
	if len(got.Labels) != n {
		t.Fatalf("after %d concurrent label_changes got %d labels: %v", n, len(got.Labels), got.Labels)
	}
	for i := range n {
		key := fmt.Sprintf("p%02d", i)
		val := fmt.Sprintf("v%02d", i)
		if got.Labels[key] != val {
			t.Fatalf("label %s = %q, want %q", key, got.Labels[key], val)
		}
	}

	// Check audit log recorded label_changes including null removal.
	trail := adminTrail(t, s)
	wantAudit := `token:admin machine.update big {"id":"` + id + `","label_changes":{"c":null,"f":"6"}}`
	if !slices.Contains(trail, wantAudit) {
		t.Fatalf("audit trail missing %q; got %q", wantAudit, trail)
	}
}

func TestAdminLabelsNormalizeAndRejectControls(t *testing.T) {
	s := startServer(t)
	admin := s.person(api.RoleAdmin)
	adminMachine(t, s, "norm")
	id := adminGet[api.Machine](t, admin, "machines/norm").ID

	// Surrounding spaces are trimmed in both stored labels and audit trail,
	// including values padded past 100 chars with spaces.
	padded := "  prod" + strings.Repeat(" ", 120)
	var m api.Machine
	_, err := admin.Do(t.Context(), "PATCH", "/api/v1/machines/"+id, api.UpdateMachineRequest{
		Labels: map[string]string{"env": "  stage  ", "pad": padded},
	}, &m)
	adminCheck(t, err)
	if m.Labels["env"] != "stage" || m.Labels["pad"] != "prod" {
		t.Fatalf("normalized labels = %v, want env=stage pad=prod", m.Labels)
	}
	_, err = admin.Do(t.Context(), "PATCH", "/api/v1/machines/"+id, api.UpdateMachineRequest{
		LabelChanges: map[string]*string{"env": strPtr("  prod  "), "pad": strPtr(padded)},
	}, &m)
	adminCheck(t, err)
	if m.Labels["env"] != "prod" || m.Labels["pad"] != "prod" {
		t.Fatalf("normalized label_changes = %v, want env=prod pad=prod", m.Labels)
	}
	trail := adminTrail(t, s)
	wantReplace := `token:admin machine.update norm {"id":"` + id + `","labels":{"env":"stage","pad":"prod"}}`
	wantChange := `token:admin machine.update norm {"id":"` + id + `","label_changes":{"env":"prod","pad":"prod"}}`
	if !slices.Contains(trail, wantReplace) || !slices.Contains(trail, wantChange) {
		t.Fatalf("audit trail missing normalized label entries; got %q", trail)
	}

	// Leading/trailing control characters and bidi controls are rejected before TrimSpace.
	for _, bad := range []string{"\nprod", "prod\n", "\rprod", "\tprod", "\u202eprod", "prod\u202e"} {
		if _, err := admin.Do(t.Context(), "PATCH", "/api/v1/machines/"+id, api.UpdateMachineRequest{Labels: map[string]string{"env": bad}}, &m); !httpjson.IsCode(err, api.CodeBadRequest) {
			t.Errorf("labels %q = %v, want bad_request", bad, err)
		}
		if _, err := admin.Do(t.Context(), "PATCH", "/api/v1/machines/"+id, api.UpdateMachineRequest{LabelChanges: map[string]*string{"env": strPtr(bad)}}, &m); !httpjson.IsCode(err, api.CodeBadRequest) {
			t.Errorf("label_changes %q = %v, want bad_request", bad, err)
		}
		var j api.CreateJoinResponse
		if _, err := admin.Do(t.Context(), "POST", "/api/v1/join", api.CreateJoinRequest{Labels: map[string]string{"env": bad}}, &j); !httpjson.IsCode(err, api.CodeBadRequest) {
			t.Errorf("join labels %q = %v, want bad_request", bad, err)
		}
	}

	// Join token normalizes surrounding spaces in labels.
	var j api.CreateJoinResponse
	_, err = admin.Do(t.Context(), "POST", "/api/v1/join", api.CreateJoinRequest{Labels: map[string]string{"env": "  ci  "}}, &j)
	adminCheck(t, err)
}
