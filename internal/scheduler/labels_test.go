package scheduler

import "testing"

func TestBlankLabelRequiresKeyPresence(t *testing.T) {
	r := vm(1, 1)
	r.Labels = map[string]string{"gpu": ""}
	unset := machine("unset", 8, 64)
	empty := machine("empty", 8, 64, func(m *Machine) { m.Labels = map[string]string{"gpu": ""} })
	valued := machine("valued", 8, 64, func(m *Machine) { m.Labels = map[string]string{"gpu": "a100"} })

	if m, _ := Pick(now, []*Machine{unset, valued}, r); m != nil {
		t.Fatalf("Pick matched machine without explicit empty label: %+v", m)
	}
	if m, _ := Pick(now, []*Machine{unset, empty, valued}, r); m != empty {
		t.Fatalf("Pick = %v, want %v", m, empty)
	}
	if unset.Could(now, r) {
		t.Fatal("Could matched machine without gpu key")
	}
	if !empty.Could(now, r) {
		t.Fatal("Could rejected machine with explicit empty gpu label")
	}
	if bad, _ := Impossible(now, []*Machine{unset, valued}, r); !bad {
		t.Fatal("expected Impossible for machines missing explicit empty label")
	}
}
