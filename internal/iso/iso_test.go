package iso

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
		{Bytes("a/b", nil)}, {Bytes("", nil)}, {Bytes("a", nil), Bytes("a", nil)}, {Bytes(strings.Repeat("a", 61), nil)},
		{{Name: "short", Size: 5, Open: Bytes("", []byte("abc")).Open}},
	} {
		if err := Write(path, "X", files...); err == nil {
			t.Errorf("%q: want an error", files[0].Name)
		}
		if _, err := os.Stat(path); err == nil {
			t.Error("a broken image was left behind")
		}
	}
}
