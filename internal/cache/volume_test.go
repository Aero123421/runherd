package cache

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

func restoredLines(lines []string) (out []string) {
	for _, l := range lines {
		if strings.Contains(l, "restored ") {
			out = append(out, l)
		}
	}
	return out
}

func TestVolumeLimitMatchesQEMUHotplugPorts(t *testing.T) {
	if maxVolumes != 12 {
		t.Fatalf("maxVolumes = %d, want 12 to match QEMU's hotplug ports", maxVolumes)
	}
}

func TestPrepareVolumePinLifecycleAndLogs(t *testing.T) {
	t.Parallel()
	m := newMachine(t, newServer(), nil)
	content := randomBytes(2 << 20)
	m.save("vol-fail", content)
	m.server.set(func() { m.server.entries[0].Kind = api.CacheVolume })
	req := api.AttachRequest{Key: "vol-fail", Version: "v"}

	// Failed attach releases the pin immediately and emits no restored line.
	resp, path, finish, err := m.PrepareVolume(t.Context(), guestVM, req)
	if err != nil || !resp.Hit || path == "" || finish == nil {
		t.Fatalf("PrepareVolume = (%+v, %q, %v, %v)", resp, path, finish != nil, err)
	}
	if len(m.vm(guestVM).pins) != 1 || len(restoredLines(m.Lines(guestVM))) != 0 {
		t.Fatalf("before finish: pins=%d lines=%q", len(m.vm(guestVM).pins), m.Lines(guestVM))
	}
	finish(false)
	if len(m.vm(guestVM).pins) != 0 || len(restoredLines(m.Lines(guestVM))) != 0 {
		t.Fatalf("after finish(false): pins=%d lines=%q", len(m.vm(guestVM).pins), m.Lines(guestVM))
	}

	// Failed attaches must not consume maxVolumes slots.
	for i := range maxVolumes {
		m.save(fmt.Sprintf("v-%d", i), content[i+1:])
	}
	m.server.set(func() {
		for _, e := range m.server.entries {
			e.Kind = api.CacheVolume
		}
	})
	for i := range maxVolumes {
		r, _, fin, err := m.PrepareVolume(t.Context(), guestVM, api.AttachRequest{Key: fmt.Sprintf("v-%d", i), Version: "v"})
		if err != nil || !r.Hit {
			t.Fatalf("v-%d: %+v, %v", i, r, err)
		}
		fin(false)
	}
	if len(m.vm(guestVM).pins) != 0 || len(restoredLines(m.Lines(guestVM))) != 0 {
		t.Fatalf("after failed attaches: pins=%d lines=%q", len(m.vm(guestVM).pins), m.Lines(guestVM))
	}

	// Fill all maxVolumes slots with successful attaches; the next distinct volume fails.
	for i := range maxVolumes {
		r, _, fin, err := m.PrepareVolume(t.Context(), guestVM, api.AttachRequest{Key: fmt.Sprintf("v-%d", i), Version: "v"})
		if err != nil || !r.Hit {
			t.Fatalf("attach v-%d: %+v, %v", i, r, err)
		}
		fin(true)
		fin(true) // idempotent
	}
	if len(m.vm(guestVM).pins) != maxVolumes {
		t.Fatalf("pins = %d, want %d", len(m.vm(guestVM).pins), maxVolumes)
	}
	if _, _, _, err := m.PrepareVolume(t.Context(), guestVM, req); !httpjson.IsCode(err, api.CodeUnsupported) {
		t.Fatalf("volume beyond maxVolumes got %v, want unsupported", err)
	}
}

func TestPrepareVolumeConcurrentRefcountAndEndedRace(t *testing.T) {
	t.Parallel()
	t.Run("one fails while sibling still holds pin", func(t *testing.T) {
		m := newMachine(t, newServer(), nil)
		m.save("shared", randomBytes(1<<20))
		m.server.set(func() { m.server.entries[0].Kind = api.CacheVolume })
		req := api.AttachRequest{Key: "shared", Version: "v"}

		_, _, fin1, err := m.PrepareVolume(t.Context(), guestVM, req)
		if err != nil {
			t.Fatal(err)
		}
		_, _, fin2, err := m.PrepareVolume(t.Context(), guestVM, req)
		if err != nil {
			t.Fatal(err)
		}
		fin1(false)
		if len(m.vm(guestVM).pins) != 1 || len(restoredLines(m.Lines(guestVM))) != 0 {
			t.Fatalf("after fin1(false): pins=%d lines=%q", len(m.vm(guestVM).pins), m.Lines(guestVM))
		}
		fin2(true)
		if len(m.vm(guestVM).pins) != 1 || len(restoredLines(m.Lines(guestVM))) != 1 {
			t.Fatalf("after fin2(true): pins=%d lines=%q", len(m.vm(guestVM).pins), m.Lines(guestVM))
		}
		// Subsequent re-attach sees existing pin and logs no duplicate line.
		_, _, fin3, err := m.PrepareVolume(t.Context(), guestVM, req)
		if err != nil {
			t.Fatal(err)
		}
		fin3(true)
		if len(restoredLines(m.Lines(guestVM))) != 1 {
			t.Fatalf("duplicate restored log: %q", m.Lines(guestVM))
		}
	})

	t.Run("both fail releases pin with zero logs", func(t *testing.T) {
		m := newMachine(t, newServer(), nil)
		m.save("shared", randomBytes(1<<20))
		m.server.set(func() { m.server.entries[0].Kind = api.CacheVolume })
		req := api.AttachRequest{Key: "shared", Version: "v"}

		_, _, fin1, err := m.PrepareVolume(t.Context(), guestVM, req)
		if err != nil {
			t.Fatal(err)
		}
		_, _, fin2, err := m.PrepareVolume(t.Context(), guestVM, req)
		if err != nil {
			t.Fatal(err)
		}
		fin1(false)
		fin2(false)
		if len(m.vm(guestVM).pins) != 0 || len(restoredLines(m.Lines(guestVM))) != 0 {
			t.Fatalf("after both fail: pins=%d lines=%q", len(m.vm(guestVM).pins), m.Lines(guestVM))
		}
	})

	t.Run("finish racing with Ended does not double release or log", func(t *testing.T) {
		m := newMachine(t, newServer(), nil)
		m.save("race", randomBytes(1<<20))
		m.server.set(func() { m.server.entries[0].Kind = api.CacheVolume })
		req := api.AttachRequest{Key: "race", Version: "v"}

		var finishes []func(bool)
		for range 8 {
			_, _, fin, err := m.PrepareVolume(t.Context(), guestVM, req)
			if err != nil {
				t.Fatal(err)
			}
			finishes = append(finishes, fin)
		}
		var wg sync.WaitGroup
		wg.Go(func() { m.Ended(guestVM) })
		for idx, fin := range finishes {
			wg.Go(func() { fin(idx%2 == 0) })
		}
		wg.Wait()
	})
}
