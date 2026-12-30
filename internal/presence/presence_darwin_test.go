package presence

import (
	"testing"
	"time"
)

func TestParseIdle(t *testing.T) {
	out := "+-o IOHIDSystem  <class IOHIDSystem, id 0x10000048e, registered, matched, active>\n    {\n      \"HIDIdleTime\" = 15263417458\n      \"HIDParameters\" = {}\n    }\n"
	if got, err := parseIdle(out); err != nil || got.Truncate(time.Second) != 15*time.Second {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := parseIdle(""); err == nil {
		t.Error("want an error")
	}
}
