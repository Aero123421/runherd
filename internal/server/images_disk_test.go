package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
)

func TestServerImageDiskFloorUsesVirtualSizeNotCompressedBytes(t *testing.T) {
	// Config with 10 GiB disk still loads cleanly.
	s := startServer(t, func(c *config.Server) {
		c.Sizes = map[string]config.Size{
			"tiny": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux-x64"},
		}
		c.Warm = map[string]config.Warm{
			"tiny": {Count: 1},
		}
	})
	m := s.imagesAgent("m1", "qemu", imagesLinux)
	m.state.Room = api.Resources{CPU: 8, MemoryMiB: 32 << 10, DiskGiB: 50}
	m.state.Images = []api.ImageState{{Name: "linux-x64", Phase: "ready"}}
	m.sync()

	// Record an active image whose compressed file size is 2 GiB but virtual disk is 64 GiB.
	manDoc, err := json.Marshal(api.ImageManifest{
		Name: "linux-x64", Platform: imagesLinux, Digest: "sha256:" + strings.Repeat("a", 64),
		Size: 2 << 30, DiskGiB: 64, RunnerVersion: "2.330.0", BuiltAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	img := &store.Image{
		ID: "img_1", Name: "linux-x64", Platform: imagesLinux, Digest: "sha256:" + strings.Repeat("a", 64),
		Size: 2 << 30, Manifest: string(manDoc), Active: true, CreatedAt: time.Now().UTC(),
	}
	if err := s.db.PutImage(t.Context(), img); err != nil {
		t.Fatal(err)
	}
	if err := s.images.step(t.Context(), s.Server); err != nil {
		t.Fatal(err)
	}
	if got := s.images.diskGiB("linux-x64"); got != 64 {
		t.Fatalf("diskGiB(linux-x64) = %d, want 64", got)
	}

	// API size view and Blocked verdict reflect the 64 GiB virtual disk floor.
	sizes := adminGet[[]api.Size](t, s.person(api.RoleViewer), "sizes")
	if len(sizes) != 1 || sizes[0].Resources.DiskGiB != 64 || !strings.Contains(sizes[0].Problem, "64 needed") {
		t.Fatalf("sizes = %+v, want DiskGiB=64 and 64 needed verdict", sizes)
	}

	// Compressed/raw file Size larger than DiskGiB must never override virtual DiskGiB.
	largeFileDoc, err := json.Marshal(api.ImageManifest{
		Name: "custom", Platform: imagesLinux, Digest: "sha256:" + strings.Repeat("b", 64),
		Size: 80 << 30, DiskGiB: 16, BuiltAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := imageManifestDiskGiB(&store.Image{Manifest: string(largeFileDoc), Size: 80 << 30}); got != 16 {
		t.Fatalf("imageManifestDiskGiB(80 GiB file, 16 GiB virtual) = %d, want 16", got)
	}
	if got := imageManifestDiskGiB(&store.Image{Manifest: "{bad"}); got != 0 {
		t.Fatalf("imageManifestDiskGiB(invalid) = %d, want 0", got)
	}

	// seedDiskGiB populates view before fleet.Open runs.
	s.images.view.Store(nil)
	if err := s.images.seedDiskGiB(t.Context(), s.Server); err != nil {
		t.Fatal(err)
	}
	if got := s.images.diskGiB("linux-x64"); got != 64 {
		t.Fatalf("after seedDiskGiB, diskGiB(linux-x64) = %d, want 64", got)
	}
}

func TestServerImageRecordBoundsDiskGiB(t *testing.T) {
	s := startServer(t)
	m := s.imagesAgent("m1", "qemu", imagesLinux)
	order := m.spec("linux-x64").Build
	if order == nil {
		t.Fatal("expected build order")
	}

	// Oversized DiskGiB (> 64 TiB format limit) is rejected.
	bad := imagesManifest("linux-x64", imagesLinux, "f")
	bad.DiskGiB = maxImageDiskGiB + 1
	if _, err := m.report(api.ImageBuiltRequest{Build: order.ID, Manifest: bad}); err == nil {
		t.Fatal("expected oversized DiskGiB to be rejected")
	}

	// Valid boundary (64 TiB format limit) is accepted.
	okMan := imagesManifest("linux-x64", imagesLinux, "e")
	okMan.DiskGiB = maxImageDiskGiB
	if _, err := m.report(api.ImageBuiltRequest{Build: order.ID, Manifest: okMan}); err != nil {
		t.Fatalf("expected maxImageDiskGiB=%d to be accepted, got %v", maxImageDiskGiB, err)
	}
}
