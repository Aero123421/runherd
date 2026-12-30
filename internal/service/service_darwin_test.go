package service

import (
	"encoding/xml"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

func TestPlist(t *testing.T) {
	p := plist("/Users/a & b/runherd", Definition{Role: Agent, Args: []string{"--config", "<x>"}}, "/logs")
	for d := xml.NewDecoder(strings.NewReader(p)); ; {
		if _, err := d.Token(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(p, "<string>/Users/a &amp; b/runherd</string>") || !strings.Contains(p, "<string>&lt;x&gt;</string>") {
		t.Errorf("arguments are missing:\n%s", p)
	}
}

// TestLoad has a stand-in for launchctl that refuses what launchd refuses.
func TestLoad(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
cd '` + dir + `' || exit
case $1 in
enable) rm -f disabled ;;
print) [ -e loaded ] ;;
bootout) mv loaded busy ;;
bootstrap)
	if [ -e disabled ] || [ -e loaded ] || rm busy 2>/dev/null; then
		echo "Bootstrap failed: 5: Input/output error" >&2
		exit 5
	fi
	touch loaded ;;
esac
`
	if err := errors.Join(os.WriteFile(dir+"/launchctl", []byte(script), 0o700), os.WriteFile(dir+"/disabled", nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	p := location{domain: "gui/501", plist: "/agent.plist"}
	for _, before := range []string{"switched off", "loaded"} {
		if err := load(t.Context(), p, Agent); err != nil {
			t.Errorf("start what is %s: %v", before, err)
		}
	}
	if err := errors.Join(bootout(t.Context(), p, Agent), load(t.Context(), p, Agent)); err != nil {
		t.Errorf("start again: %v", err)
	}
}

func TestParsePrint(t *testing.T) {
	if s := parsePrint("gui/501/dev.runherd.agent = {\n\tactive count = 1\n\tstate = running\n\tprogram = /x\n}\n"); !s.Running || !s.Installed {
		t.Errorf("got %+v", s)
	}
	if s := parsePrint("\tstate = not running\n"); s.Running {
		t.Errorf("got %+v", s)
	}
}
