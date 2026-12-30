package host

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"runherd/internal/api"
	"runherd/internal/config"
	"runherd/internal/hostinfo"
	"runherd/internal/presence"
	"runherd/internal/vm"
)

func TestTiers(t *testing.T) {
	dir := t.TempDir()
	own, elsewhere := filepath.Join(dir, "data", "cache"), filepath.Join(dir, "disk", "runherd")
	cfg := config.Agent{DataDir: filepath.Join(dir, "data"), Mode: "shared"}
	cfg.Cache.Tiers = []config.Tier{{Path: own}, {Path: elsewhere}, {Path: own, Max: 3 * config.GiB}}
	got, err := tiers(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(own); err != nil {
		t.Error("the directory in data_dir should be there:", err)
	}
	if _, err := os.Stat(elsewhere); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a disk that is not mounted would go unnoticed: %v", err)
	}
	if got[0].Max <= 0 || got[0].Max > 50*config.GiB || got[2].Max != 3*config.GiB {
		t.Errorf("limits on somebody's own computer: %v and %v", got[0].Max, got[2].Max)
	}
	if cfg.Cache.Tiers[0].Max != 0 {
		t.Error("the settings themselves were changed")
	}
	cfg.Mode = "dedicated"
	if got, err := tiers(cfg); err != nil || got[0].Max != 0 {
		t.Errorf("a machine that is only there for jobs has the limit %v, %v", got, err)
	}
}

// hypervisor is there or not.
type hypervisor struct {
	vm.Backend
	missing error
}

func (h *hypervisor) Probe(context.Context) (api.BackendFacts, error) {
	return api.BackendFacts{Name: "test"}, h.missing
}

func TestRepairedHypervisor(t *testing.T) {
	h := &hypervisor{missing: errors.New("KVM is off")}
	m := &machine{
		cfg: config.Agent{VMDir: t.TempDir(), Mode: "dedicated"}, info: hostinfo.Info{Hostname: "one", CPUs: 8, MemoryMiB: 32 << 10},
		backend: h, owner: &presence.Watcher{}, log: slog.New(slog.DiscardHandler), wake: make(chan struct{}, 1),
	}
	news := func() bool {
		select {
		case <-m.wake:
			return true
		default:
			return false
		}
	}
	m.probe(t.Context())
	m.look()
	if s := m.currentState(); s.Accepting || !strings.Contains(s.Reason, "KVM is off") || len(m.facts.Backends) > 0 || !news() {
		t.Errorf("without a hypervisor the server hears %+v, %+v", m.facts, s)
	}
	m.probe(t.Context())
	if news() {
		t.Error("nothing has changed, but the server hears of it")
	}
	h.missing = nil
	m.probe(t.Context())
	m.look()
	// Accepting depends on how full this disk is.
	if s := m.currentState(); strings.Contains(s.Reason, "KVM") || len(m.facts.Backends) != 1 || !news() {
		t.Errorf("once it is repaired the server hears %+v, %+v", m.facts, s)
	}
}
