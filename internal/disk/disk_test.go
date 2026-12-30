package disk

import (
	"bytes"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestRoundTrip moves a disk through all formats and compares the content.
func TestRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	raw := make([]byte, 8<<20)
	r := rand.New(rand.NewPCG(1, 2))
	for _, at := range []int{0, 3 << 20, 5<<20 + 512} {
		for i := range 100_000 {
			raw[at+i] = byte(r.Uint32())
		}
	}
	src := filepath.Join(dir, "a.raw")
	if err := os.WriteFile(src, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []Format{QCOW2, VHDX, QCOW2, Raw} {
		dst := src + "." + string(f)
		if err := Convert(t.Context(), dst, f, src); err != nil {
			t.Fatal(err)
		}
		i, err := Stat(dst)
		if err != nil || i.Format != f || i.Size != int64(len(raw)) {
			t.Errorf("%s: %+v, %v", f, i, err)
		}
		src = dst
	}
	if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, raw) {
		t.Errorf("the content changed on the way: %v", err)
	}
}
