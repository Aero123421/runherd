package image

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/disk"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

func TestSameFormatImportValidatesStructure(t *testing.T) {
	t.Parallel()
	x := newMachine(t)
	x.cloud("")
	x.start(nil)
	linux := api.ImageSpec{Name: "linux", Platform: linuxX64}
	windows := api.ImageSpec{Name: "windows", Platform: windowsX64}
	x.want(linux, windows)

	dir := t.TempDir()
	raw := filepath.Join(dir, "disk.raw")
	if err := os.WriteFile(raw, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(raw, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("data"), 0); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0x55, 0xaa}, 510); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Same-format corrupt QCOW2: L2 entry points past EOF while Stat still passes.
	qcow := filepath.Join(dir, "good.qcow2")
	if err := disk.Convert(t.Context(), qcow, disk.QCOW2, raw); err != nil {
		t.Fatal(err)
	}
	qb, err := os.ReadFile(qcow)
	if err != nil {
		t.Fatal(err)
	}
	const pieceSize = 64 << 10
	l2At := int(binary.BigEndian.Uint64(qb[pieceSize:]) & 0x00fffffffffffe00)
	badQCOW := filepath.Join(dir, "bad.qcow2")
	binary.BigEndian.PutUint64(qb[l2At:], uint64(len(qb)))
	if err := os.WriteFile(badQCOW, qb[:l2At+pieceSize], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Import(t.Context(), x.dir, "linux", badQCOW); err == nil || !strings.Contains(err.Error(), "ends too early") {
		t.Fatalf("Import bad QCOW2: got %v", err)
	}
	if _, _, err := x.convert(t.Context(), linux, badQCOW); err == nil || !strings.Contains(err.Error(), "ends too early") {
		t.Fatalf("convert same-format bad QCOW2: got %v", err)
	}

	// Same-format corrupt VHDX: present block extends past EOF while Stat still passes.
	vhdx := filepath.Join(dir, "good.vhdx")
	if err := disk.Convert(t.Context(), vhdx, disk.VHDX, raw); err != nil {
		t.Fatal(err)
	}
	vb, err := os.ReadFile(vhdx)
	if err != nil {
		t.Fatal(err)
	}
	badVHDX := filepath.Join(dir, "bad.vhdx")
	if err := os.WriteFile(badVHDX, vb[:len(vb)-1], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Import(t.Context(), x.dir, "windows", badVHDX); err == nil || !strings.Contains(err.Error(), "ends too early") {
		t.Fatalf("Import bad VHDX: got %v", err)
	}
	if _, _, err := x.convert(t.Context(), windows, badVHDX); err == nil || !strings.Contains(err.Error(), "ends too early") {
		t.Fatalf("convert same-format bad VHDX: got %v", err)
	}
}

func TestEnoughForWriteBoundsTotalCapacity(t *testing.T) {
	space := func(string) (hostinfo.Disk, error) {
		return hostinfo.Disk{Total: 10 << 20, Free: 10 << 20}, nil
	}
	// Reserve is 5% (512 KiB), usable is 9.5 MiB.
	if err := enoughForWrite(space, "/tmp", 1<<20, 1<<20); err != nil {
		t.Fatalf("expected fit: %v", err)
	}
	if err := enoughForWrite(space, "/tmp", 9<<20, 1<<20); err == nil || !strings.Contains(err.Error(), "usable capacity") {
		t.Fatalf("expected usable capacity error, got %v", err)
	}
}
