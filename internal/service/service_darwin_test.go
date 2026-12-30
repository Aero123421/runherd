package service

import (
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestPlist(t *testing.T) {
	p := Plist(Definition{Role: Agent, Program: "/Users/a & b/runherd", Args: []string{"--config", "<x>"}}, "/logs")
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

func TestParsePrint(t *testing.T) {
	if s := parsePrint("gui/501/dev.runherd.agent = {\n\tactive count = 1\n\tstate = running\n\tprogram = /x\n}\n"); !s.Running || !s.Installed {
		t.Errorf("got %+v", s)
	}
	if s := parsePrint("\tstate = not running\n"); s.Running {
		t.Errorf("got %+v", s)
	}
}
