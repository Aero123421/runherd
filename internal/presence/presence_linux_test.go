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
		supplies map[string]supply
		want     bool
	}{
		"desktop":         {nil, false},
		"desktop, mouse":  {map[string]supply{"hid": {"type": "Battery", "scope": "Device", "status": "Discharging"}}, false},
		"laptop":          {map[string]supply{"AC": {"type": "Mains", "online": "0"}, "BAT0": laptop}, true},
		"laptop, charger": {map[string]supply{"AC": {"type": "Mains", "online": "1"}, "BAT0": laptop}, false},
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
		if got := onBattery(dir); got != tt.want {
			t.Errorf("%s: %v, want %v", name, got, tt.want)
		}
	}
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
