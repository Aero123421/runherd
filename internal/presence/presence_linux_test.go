package presence

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestListen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, in := io.Pipe()
		w := &Watcher{}
		go w.listen(t.Context(), r)
		time.Sleep(time.Hour)
		if w.Idle() < 1000*time.Hour {
			t.Error("somebody was seen before any input")
		}
		if _, err := in.Write([]byte("event")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if got := w.Idle(); got != time.Minute {
			t.Errorf("idle for %v, want a minute", got)
		}
		in.Close()
	})
}

func TestOnBattery(t *testing.T) {
	type supply map[string]string
	laptop := supply{"type": "Battery", "status": "Discharging"}
	for name, tt := range map[string]struct {
		supplies  map[string]supply
		want      bool
		wantState powerState
	}{
		"desktop":                 {nil, false, powerAC},
		"desktop, mouse":          {map[string]supply{"hid": {"type": "Battery", "scope": "Device", "status": "Discharging"}}, false, powerAC},
		"laptop":                  {map[string]supply{"AC": {"type": "Mains", "online": "0"}, "BAT0": laptop}, true, powerBattery},
		"laptop, charger":         {map[string]supply{"AC": {"type": "Mains", "online": "1"}, "BAT0": laptop}, false, powerAC},
		"usb charger":             {map[string]supply{"USB0": {"type": "USB", "online": "1"}, "BAT0": laptop}, false, powerAC},
		"battery charging no ac":  {map[string]supply{"BAT0": {"type": "Battery", "status": "Charging"}}, false, powerAC},
		"battery full no ac":      {map[string]supply{"BAT0": {"type": "Battery", "status": "Full"}}, false, powerAC},
		"battery not charging":    {map[string]supply{"BAT0": {"type": "Battery", "status": "Not charging"}}, false, powerAC},
		"battery unknown status":  {map[string]supply{"AC": {"type": "Mains", "online": "0"}, "BAT0": {"type": "Battery", "status": "Unknown"}}, true, powerUnknown},
		"battery missing status":  {map[string]supply{"BAT0": {"type": "Battery"}}, true, powerUnknown},
		"battery unknown with ac": {map[string]supply{"AC": {"type": "Mains", "online": "1"}, "BAT0": {"type": "Battery", "status": "Unknown"}}, false, powerAC},
		"ac invalid online":       {map[string]supply{"AC": {"type": "Mains", "online": "maybe"}}, true, powerUnknown},
		"supply missing type":     {map[string]supply{"WEIRD": {"online": "1"}}, true, powerUnknown},
		"device battery unknown":  {map[string]supply{"hid": {"type": "Battery", "scope": "Device", "status": "Unknown"}}, false, powerAC},
		"ups discharging":         {map[string]supply{"ups0": {"type": "UPS", "status": "Discharging"}}, true, powerBattery},
		"ups charging":            {map[string]supply{"ups0": {"type": "UPS", "status": "Charging"}}, false, powerAC},
		"ups missing status":      {map[string]supply{"ups0": {"type": "UPS"}}, true, powerUnknown},
		"ups unknown status":      {map[string]supply{"ups0": {"type": "UPS", "status": "Unknown"}}, true, powerUnknown},
		"ups discharging with ac": {map[string]supply{"AC": {"type": "Mains", "online": "1"}, "ups0": {"type": "UPS", "status": "Discharging"}}, false, powerAC},
	} {
		dir := t.TempDir()
		for s, files := range tt.supplies {
			if err := os.Mkdir(filepath.Join(dir, s), 0o755); err != nil {
				t.Fatal(err)
			}
			for f, v := range files {
				if err := os.WriteFile(filepath.Join(dir, s, f), []byte(v+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		if got := powerStatus(dir); got != tt.wantState {
			t.Errorf("%s: state %v, want %v", name, got, tt.wantState)
		}
		if got := onBattery(dir); got != tt.want {
			t.Errorf("%s: %v, want %v", name, got, tt.want)
		}
	}

	// Missing directory (e.g. masked sysfs in container) fails closed to unknown.
	missingDir := filepath.Join(t.TempDir(), "missing")
	if got := powerStatus(missingDir); got != powerUnknown {
		t.Errorf("missing dir: got %v, want powerUnknown", got)
	}
	if got := onBattery(missingDir); !got {
		t.Errorf("missing dir onBattery: got %v, want true", got)
	}
	// Non-directory / unreadable power_supply fails closed to unknown.
	notDir := filepath.Join(t.TempDir(), "power_supply")
	if err := os.WriteFile(notDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := onBattery(notDir); !got {
		t.Errorf("unreadable power_supply: got %v, want true", got)
	}
}

func TestScanBlindAndRecovery(t *testing.T) {
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("headless without input dir stays healthy", func(t *testing.T) {
		base := t.TempDir()
		p := linuxPaths{
			inputDir:    filepath.Join(base, "no-input"),
			sysInputDir: filepath.Join(base, "no-sys"),
			ptsDir:      filepath.Join(base, "no-pts"),
			asoundDir:   filepath.Join(base, "no-asound"),
		}
		w := newWatched(nil)
		if w.Idle() != 0 {
			t.Fatalf("watched headless before first scan: idle = %v, want 0", w.Idle())
		}
		w.scan(t.Context(), p, map[string]bool{}, make(chan string))
		if w.Idle() < 1000*time.Hour {
			t.Errorf("headless idle = %v, want very large", w.Idle())
		}
	})

	t.Run("unreadable input dir blinds and recovers", func(t *testing.T) {
		base := t.TempDir()
		inputDir := filepath.Join(base, "input")
		write(inputDir, "") // file instead of directory triggers ENOTDIR even as root
		p := linuxPaths{
			inputDir:    inputDir,
			sysInputDir: filepath.Join(base, "sys"),
			ptsDir:      filepath.Join(base, "pts"),
			asoundDir:   filepath.Join(base, "asound"),
		}
		w := &Watcher{}
		w.scan(t.Context(), p, map[string]bool{}, make(chan string))
		if w.Idle() != 0 {
			t.Errorf("unreadable input dir idle = %v, want 0", w.Idle())
		}

		// Recovery clears blind (idle starts counting from when blind was set).
		if err := os.Remove(inputDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(inputDir, 0o755); err != nil {
			t.Fatal(err)
		}
		w.scan(t.Context(), p, map[string]bool{}, make(chan string))
		w.mu.Lock()
		blind := w.blind
		w.mu.Unlock()
		if blind {
			t.Error("watcher remained blind after recovery")
		}
	})

	t.Run("missing capability file for existing device blinds", func(t *testing.T) {
		base := t.TempDir()
		p := linuxPaths{
			inputDir:    filepath.Join(base, "input"),
			sysInputDir: filepath.Join(base, "sys"),
			ptsDir:      filepath.Join(base, "pts"),
			asoundDir:   filepath.Join(base, "asound"),
		}
		write(filepath.Join(p.inputDir, "event0"), "")
		w := &Watcher{}
		w.scan(t.Context(), p, map[string]bool{}, make(chan string))
		if w.Idle() != 0 {
			t.Errorf("missing ev caps for existing device idle = %v, want 0", w.Idle())
		}
	})

	t.Run("missing capability file for vanished device stays healthy", func(t *testing.T) {
		base := t.TempDir()
		keys, err := hasKeysAt(filepath.Join(base, "sys"), filepath.Join(base, "input", "event0"))
		if err != nil || keys {
			t.Errorf("vanished device hasKeysAt = (%v, %v), want (false, nil)", keys, err)
		}
	})

	t.Run("invalid capability file blinds", func(t *testing.T) {
		base := t.TempDir()
		p := linuxPaths{
			inputDir:    filepath.Join(base, "input"),
			sysInputDir: filepath.Join(base, "sys"),
			ptsDir:      filepath.Join(base, "pts"),
			asoundDir:   filepath.Join(base, "asound"),
		}
		write(filepath.Join(p.inputDir, "event0"), "")
		write(filepath.Join(p.sysInputDir, "event0/device/capabilities/ev"), "not-hex\n")
		w := &Watcher{}
		w.scan(t.Context(), p, map[string]bool{}, make(chan string))
		if w.Idle() != 0 {
			t.Errorf("invalid ev caps idle = %v, want 0", w.Idle())
		}
	})

	t.Run("unreadable key device blinds", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read chmod 000 files")
		}
		base := t.TempDir()
		p := linuxPaths{
			inputDir:    filepath.Join(base, "input"),
			sysInputDir: filepath.Join(base, "sys"),
			ptsDir:      filepath.Join(base, "pts"),
			asoundDir:   filepath.Join(base, "asound"),
		}
		dev := filepath.Join(p.inputDir, "event0")
		write(dev, "")
		if err := os.Chmod(dev, 0); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(p.sysInputDir, "event0/device/capabilities/ev"), "120013\n")
		w := &Watcher{}
		w.scan(t.Context(), p, map[string]bool{}, make(chan string))
		if w.Idle() != 0 {
			t.Errorf("unreadable key device idle = %v, want 0", w.Idle())
		}
	})

	t.Run("unreadable pts dir blinds", func(t *testing.T) {
		base := t.TempDir()
		ptsDir := filepath.Join(base, "pts")
		write(ptsDir, "")
		p := linuxPaths{
			inputDir:    filepath.Join(base, "no-input"),
			sysInputDir: filepath.Join(base, "no-sys"),
			ptsDir:      ptsDir,
			asoundDir:   filepath.Join(base, "no-asound"),
		}
		w := &Watcher{}
		w.scan(t.Context(), p, map[string]bool{}, make(chan string))
		if w.Idle() != 0 {
			t.Errorf("unreadable pts dir idle = %v, want 0", w.Idle())
		}
	})
}

func TestPlaying(t *testing.T) {
	dir := t.TempDir()
	status := func(stream, text string) {
		t.Helper()
		d := filepath.Join(dir, "card0", stream, "sub0")
		if err := errors.Join(os.MkdirAll(d, 0o755), os.WriteFile(filepath.Join(d, "status"), []byte(text), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	status("pcm0p", "closed\n")
	status("pcm0c", "state: RUNNING\nowner_pid   : 1234\n") // a microphone
	if playing(dir) {
		t.Error("it plays something although only a microphone is on")
	}
	status("pcm3p", "state: RUNNING\nowner_pid   : 1234\n")
	if !playing(dir) {
		t.Error("a film goes unnoticed")
	}
}
