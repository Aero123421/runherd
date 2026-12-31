package iso

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWrite reads images back with tools that others wrote.
func TestWrite(t *testing.T) {
	for _, tool := range []string{"isoinfo", "xorriso"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	dir := t.TempDir()
	program := bytes.Repeat([]byte("0123456789abcdef"), 5000)
	if err := os.WriteFile(filepath.Join(dir, "program"), program, 0o755); err != nil {
		t.Fatal(err)
	}
	guest, err := Copy("runherd-guest.exe", filepath.Join(dir, "program"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{"runherd-guest.exe": program, "bootstrap.json": []byte(`{"a":1}`), "empty": {}, "user-data": bytes.Repeat([]byte("x"), sector)}
	files := []File{guest, Bytes("user-data", want["user-data"]), Bytes("bootstrap.json", want["bootstrap.json"]), Bytes("empty", nil)}
	for i := range 60 { // enough for a directory of several sectors
		name := fmt.Sprintf("a-rather-long-name-with-Capitals-%02d.txt", i)
		want[name] = []byte(name)
		files = append(files, Bytes(name, want[name]))
	}
	image := filepath.Join(dir, "a.iso")
	if err := Write(image, "RUNHERD", files...); err != nil {
		t.Fatal(err)
	}
	for _, tree := range [][]string{{"-J"}, nil} {
		out, err := exec.Command("isoinfo", append(tree, "-f", "-i", image)...).CombinedOutput()
		if err != nil || len(strings.Fields(string(out))) != len(want) {
			t.Errorf("isoinfo %s: %v, %s", tree, err, out)
		}
	}
	if out, _ := exec.Command("isoinfo", "-d", "-i", image).CombinedOutput(); !strings.Contains(string(out), "Volume id: RUNHERD") {
		t.Errorf("no label: %s", out)
	}
	to := filepath.Join(dir, "out")
	if out, err := exec.Command("xorriso", "-read_fs", "norock", "-osirrox", "on", "-indev", "stdio:"+image, "-extract", "/", to).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := os.Chmod(to, 0o700); err != nil { // or only root could delete what is in it
		t.Fatal(err)
	}
	for name, data := range want {
		if got, err := os.ReadFile(filepath.Join(to, name)); err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s has the wrong content: %d bytes instead of %d, %v", name, len(got), len(data), err)
		}
	}
}

func TestWriteErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.iso")
	for _, files := range [][]File{
		{Bytes("a/b", nil)},
		{Bytes(`a\b`, nil)},
		{Bytes("", nil)},
		{Bytes(".", nil)},
		{Bytes("..", nil)},
		{Bytes("a\nb", nil)},
		{Bytes("a\x00b", nil)},
		{Bytes("a\x7fb", nil)},
		{Bytes(string([]byte{0xff, 'a'}), nil)},
		{Bytes("😀.txt", nil)},
		{Bytes("a", nil), Bytes("a", nil)},
		{Bytes("README.md", nil), Bytes("readme.md", nil)},
		{Bytes("Café.txt", nil), Bytes("café.txt", nil)},
		{Bytes(strings.Repeat("a", 61), nil)},
		{Bytes(strings.Repeat("é", 61), nil)},
		{{Name: "neg", Size: -1, Open: Bytes("", nil).Open}},
		{{Name: "huge", Size: math.MaxUint32 + 1, Open: Bytes("", nil).Open}},
		{{Name: "noreader", Size: 0, Open: nil}},
		{{Name: "short", Size: 5, Open: Bytes("", []byte("abc")).Open}},
	} {
		if err := Write(path, "X", files...); err == nil {
			t.Errorf("%q: want an error", files[0].Name)
		}
		if _, err := os.Stat(path); err == nil {
			t.Error("a broken image was left behind")
		}
	}
	for _, label := range []string{"", strings.Repeat("A", 17), strings.Repeat("é", 17), "bad\nlabel", "bad\x00", "😀", string([]byte{0xff})} {
		if err := Write(path, label, Bytes("a", nil)); err == nil {
			t.Errorf("label %q: want an error", label)
		}
	}
}

func TestWriteUnicodeAndLabels(t *testing.T) {
	dir := t.TempDir()
	// 60 two-byte BMP runes (120 UTF-8 bytes) must be accepted.
	longBMP := strings.Repeat("é", 60)
	// Lowercase "cidata" must survive verbatim in the PVD for LABEL=cidata.
	cidataISO := filepath.Join(dir, "cidata.iso")
	if err := Write(cidataISO, "cidata", Bytes(longBMP, []byte("ok"))); err != nil {
		t.Fatalf("valid BMP name and cidata label rejected: %v", err)
	}
	data, err := os.ReadFile(cidataISO)
	if err != nil {
		t.Fatal(err)
	}
	pvd := data[primaryAt*sector : (primaryAt+1)*sector]
	svd := data[jolietAt*sector : (jolietAt+1)*sector]
	if got := strings.TrimRight(string(pvd[40:72]), " "); got != "cidata" {
		t.Errorf("PVD label = %q, want %q", got, "cidata")
	}
	if !bytes.HasPrefix(svd[40:72], ucs2("cidata")) {
		t.Errorf("Joliet label missing UCS-2 cidata")
	}

	// 16-rune non-ASCII label (32 UTF-8 bytes) must be accepted; PVD replaces
	// non-ASCII with '_' while Joliet retains the UCS-2 text.
	nonASCII := strings.Repeat("é", 16)
	isoPath := filepath.Join(dir, "label.iso")
	if err := Write(isoPath, nonASCII, Bytes("a", nil)); err != nil {
		t.Fatalf("valid 16-rune BMP label rejected: %v", err)
	}
	data, err = os.ReadFile(isoPath)
	if err != nil {
		t.Fatal(err)
	}
	pvd = data[primaryAt*sector : (primaryAt+1)*sector]
	svd = data[jolietAt*sector : (jolietAt+1)*sector]
	if got := strings.TrimRight(string(pvd[40:72]), " "); got != strings.Repeat("_", 16) {
		t.Errorf("PVD non-ASCII label = %q, want underscores", got)
	}
	if !bytes.Equal(svd[40:72], ucs2(nonASCII)) {
		t.Errorf("Joliet non-ASCII label mismatch")
	}
}

func TestLayoutSectorOverflow(t *testing.T) {
	// Each max-sized file takes (2^32 - 1 + 2047) / 2048 = 2,097,152 sectors.
	// 2048 such files require 2^32 sectors, exceeding the ISO 9660 uint32 field.
	files := make([]File, 2048)
	for i := range files {
		files[i] = File{Name: fmt.Sprintf("f%04d", i), Size: math.MaxUint32}
	}
	if _, _, _, err := layout(files, time.Unix(0, 0).UTC()); err == nil {
		t.Fatal("expected sector count overflow error")
	}
	// One fewer file still fits in uint32? Wait: directory sectors + 2047 * 2^21 < 2^32.
	if _, _, total, err := layout(files[:2047], time.Unix(0, 0).UTC()); err != nil {
		t.Fatalf("expected 2047 files to fit, got %v", err)
	} else if total == 0 {
		t.Fatal("total sectors wrapped to 0")
	}
}
