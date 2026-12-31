package hyperv

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/disk"
)

func TestImages(t *testing.T) {
	b, _ := testBackend(t)
	src := b.Options.Images.(*files)
	blank(t, filepath.Join(src.dir, "one"), disk.QCOW2, 1<<20)
	blank(t, filepath.Join(src.dir, "two"), disk.QCOW2, 2<<20)
	blank(t, filepath.Join(src.dir, "win"), disk.VHDX, 1<<20)
	windows := api.Platform{OS: api.Windows, Arch: api.X64}
	specs := []api.ImageSpec{{Name: "linux-x64", Platform: linux}, {Name: "windows-x64", Platform: windows}}
	src.set(api.ImageState{Name: "linux-x64", Digest: "one", Phase: "ready"}, api.ImageState{Name: "windows-x64", Phase: "fetching"})

	// Left from a crash, from an image that is gone, and from before a restart.
	for _, name := range []string{"linux-x64@one.vhdx.part", "old@x.vhdx", "windows-x64@before.vhdx"} {
		if err := os.WriteFile(b.path("images", name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	there := func(name string) bool {
		_, err := os.Stat(b.path("images", name))
		return err == nil
	}
	state := func(name string) api.ImageState {
		states := b.Images().States()
		return states[slices.IndexFunc(states, func(s api.ImageState) bool { return s.Name == name })]
	}
	if s := state("linux-x64"); s.Phase != "building" {
		t.Errorf("ready before anything can start from it: %+v", s)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { b.images.run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	want := func() { b.Images().Want(api.AgentSettings{Images: specs}) }
	want()
	waitFor(t, "the Linux image is ready", func() bool { return state("linux-x64").Phase == "ready" && !there("old@x.vhdx") })
	if i, err := disk.Stat(b.path("images", "linux-x64@one.vhdx")); err != nil || i.Format != disk.VHDX || i.Size != 1<<20 {
		t.Errorf("%+v, %v", i, err)
	}
	if there("linux-x64@one.vhdx.part") || !there("windows-x64@before.vhdx") {
		t.Error("deleted the wrong files")
	}

	// A VM keeps what its disk is based on when a new version arrives.
	r, err := b.create("vm-1", "linux-x64")
	if err != nil || r.Base != "linux-x64@one.vhdx" {
		t.Fatalf("%+v, %v", r, err)
	}
	src.set(api.ImageState{Name: "linux-x64", Digest: "two", Phase: "ready"}, api.ImageState{Name: "windows-x64", Digest: "win", Phase: "ready"})
	want()
	waitFor(t, "both images are ready", func() bool {
		return state("linux-x64").Digest == "two" && state("windows-x64").Phase == "ready" && !there("windows-x64@before.vhdx")
	})
	if !there("linux-x64@one.vhdx") {
		t.Error("deleted the base of a VM")
	}
	a, err := os.Stat(filepath.Join(src.dir, "win"))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.Stat(b.path("images", "windows-x64@win.vhdx")); err != nil || !os.SameFile(a, b) {
		t.Errorf("the Windows image takes up space twice: %v", err)
	}
	if r, err = b.create("vm-2", "linux-x64"); err != nil || r.Base != "linux-x64@two.vhdx" {
		t.Errorf("%+v, %v", r, err)
	}
	if err := b.Destroy(t.Context(), "vm-1"); err != nil {
		t.Fatal(err)
	}
	want()
	waitFor(t, "the old base is gone", func() bool { return !there("linux-x64@one.vhdx") })

	// A bad new version costs nothing but its message.
	if err := os.WriteFile(filepath.Join(src.dir, "bad"), []byte("no disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	src.set(api.ImageState{Name: "linux-x64", Digest: "bad", Phase: "ready"}, api.ImageState{Name: "windows-x64", Digest: "one", Phase: "ready"})
	want()
	waitFor(t, "both say what is wrong", func() bool { return state("linux-x64").Message != "" && state("windows-x64").Message != "" })
	if s := state("linux-x64"); s.Phase != "ready" || s.Digest != "two" {
		t.Errorf("%+v", s)
	}
}

func TestImageFails(t *testing.T) {
	b, _ := testBackend(t)
	src := b.Options.Images.(*files)
	blank(t, filepath.Join(src.dir, "base"), disk.QCOW2, 1<<20)
	// Its base could be any file of the machine.
	if err := disk.CreateOverlay(filepath.Join(src.dir, "overlay"), filepath.Join(src.dir, "base"), 1<<20); err != nil {
		t.Fatal(err)
	}
	src.set(api.ImageState{Name: "linux-x64", Digest: "overlay", Phase: "ready"})
	spec := api.ImageSpec{Name: "linux-x64", Platform: linux}
	b.images.prepare(t.Context(), spec, "overlay")
	if s := b.Images().States()[0]; s.Phase != "failed" || s.Message == "" {
		t.Errorf("%+v", s)
	}
	failed := b.images.failures["linux-x64"]
	b.images.prepare(t.Context(), spec, "overlay")
	if b.images.failures["linux-x64"] != failed {
		t.Error("it is tried again without a pause")
	}
	failed.at = failed.at.Add(-time.Hour)
	b.images.failures["linux-x64"] = failed
	if err := os.Rename(filepath.Join(src.dir, "base"), filepath.Join(src.dir, "overlay")); err != nil {
		t.Fatal(err)
	}
	b.images.prepare(t.Context(), spec, "overlay")
	if s := b.Images().States()[0]; s.Phase != "ready" {
		t.Errorf("%+v", s)
	}
}

func TestCopyFile(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := os.WriteFile(src, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	if err := copyFile(ctx, dst, src); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "content" {
		t.Errorf("%q, %v", got, err)
	}
	if err := copyFile(ctx, dst, src); err == nil {
		t.Error("replaced a file")
	}
	cancel()
	if err := copyFile(ctx, dst+"2", src); err == nil {
		t.Error("copied after the end of the context")
	}
}

func TestPruneDefersForUnknownOrCorruptVM(t *testing.T) {
	const (
		oldFile    = "linux-x64@old.vhdx"
		newFile    = "linux-x64@new.vhdx"
		unusedFile = "removed@x.vhdx"
	)
	setup := func(t *testing.T) (*Backend, *machineForTest) {
		t.Helper()
		b, m := testBackend(t)
		for _, f := range []string{oldFile, newFile, unusedFile} {
			if err := os.WriteFile(b.path("images", f), []byte("sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return b, m
	}
	exists := func(b *Backend, name string) bool {
		_, err := os.Stat(b.path("images", name))
		return err == nil
	}

	t.Run("valid record preserves own base and prunes others", func(t *testing.T) {
		b, m := setup(t)
		writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok", Base: oldFile})
		b = openBackend(t, b.Options, m)
		b.images.bases["linux-x64"] = base{file: newFile, digest: "new"}
		b.images.bases["removed"] = base{file: unusedFile, digest: "x"}
		b.images.prune([]api.ImageSpec{{Name: "linux-x64"}})
		if !exists(b, oldFile) || !exists(b, newFile) {
			t.Fatalf("expected old and new bases kept: old=%v new=%v", exists(b, oldFile), exists(b, newFile))
		}
		if exists(b, unusedFile) {
			t.Fatalf("expected unused base pruned when all VM records are valid")
		}
		if _, ok := b.images.bases["removed"]; ok {
			t.Fatalf("expected unwanted image dropped from bases map")
		}
	})

	t.Run("valid record with new base prunes old base", func(t *testing.T) {
		b, m := setup(t)
		writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok", Base: newFile})
		b = openBackend(t, b.Options, m)
		b.images.bases["linux-x64"] = base{file: newFile, digest: "new"}
		b.images.prune([]api.ImageSpec{{Name: "linux-x64"}})
		if exists(b, oldFile) || exists(b, unusedFile) {
			t.Fatalf("expected old and unused bases pruned: old=%v unused=%v", exists(b, oldFile), exists(b, unusedFile))
		}
		if !exists(b, newFile) {
			t.Fatalf("expected active base kept")
		}
	})

	t.Run("build record without base does not block pruning", func(t *testing.T) {
		b, m := setup(t)
		writeRecord(t, b, "build-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok", Build: true})
		b = openBackend(t, b.Options, m)
		b.images.bases["linux-x64"] = base{file: newFile, digest: "new"}
		b.images.prune([]api.ImageSpec{{Name: "linux-x64"}})
		if exists(b, oldFile) || exists(b, unusedFile) || !exists(b, newFile) {
			t.Fatalf("expected build record not to block pruning: old=%v unused=%v new=%v", exists(b, oldFile), exists(b, unusedFile), exists(b, newFile))
		}
	})

	for _, tc := range []struct {
		name    string
		corrupt func(t *testing.T, b *Backend)
	}{
		{
			name: "corrupt json",
			corrupt: func(t *testing.T, b *Backend) {
				writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok", Base: oldFile})
				if err := os.WriteFile(b.path("vms", "vm-1", "disk.vhdx"), []byte("child"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(b.path("vms", "vm-1", "vm.json"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "corrupt invalid guid",
			corrupt: func(t *testing.T, b *Backend) {
				writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: "bad-guid", Owner: "tok", Base: oldFile})
			},
		},
		{
			name: "missing vm.json with disk",
			corrupt: func(t *testing.T, b *Backend) {
				dir := b.path("vms", "vm-1")
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "disk.vhdx"), []byte("child"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "missing vm.json empty dir",
			corrupt: func(t *testing.T, b *Backend) {
				if err := os.Mkdir(b.path("vms", "vm-1"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "non-build record missing base",
			corrupt: func(t *testing.T, b *Backend) {
				writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok"})
			},
		},
		{
			name: "vms directory unreadable",
			corrupt: func(t *testing.T, b *Backend) {
				if err := os.Remove(b.path("vms")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(b.path("vms"), []byte("not a dir"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m := setup(t)
			tc.corrupt(t, b)
			b, err := newBackend(b.Options, m)
			if err == nil {
				t.Cleanup(func() { killIdle(b.shell) })
			}
			if tc.name == "vms directory unreadable" {
				if err == nil {
					t.Fatal("expected newBackend to fail when vms is unreadable")
				}
				// Also verify runtime prune defers when vms becomes unreadable after startup.
				b2, _ := setup(t)
				if err := os.Remove(b2.path("vms")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(b2.path("vms"), []byte("not a dir"), 0o600); err != nil {
					t.Fatal(err)
				}
				b2.images.bases["linux-x64"] = base{file: newFile, digest: "new"}
				b2.images.bases["removed"] = base{file: unusedFile, digest: "x"}
				b2.images.prune([]api.ImageSpec{{Name: "linux-x64"}})
				if !exists(b2, oldFile) || !exists(b2, newFile) || !exists(b2, unusedFile) {
					t.Fatalf("expected all images kept when vms unreadable: old=%v new=%v unused=%v", exists(b2, oldFile), exists(b2, newFile), exists(b2, unusedFile))
				}
				if _, ok := b2.images.bases["removed"]; ok {
					t.Fatalf("expected unwanted image dropped from bases map despite deferred prune")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b.images.bases["linux-x64"] = base{file: newFile, digest: "new"}
			b.images.bases["removed"] = base{file: unusedFile, digest: "x"}
			b.images.prune([]api.ImageSpec{{Name: "linux-x64"}})
			if !exists(b, oldFile) || !exists(b, newFile) || !exists(b, unusedFile) {
				t.Fatalf("expected parent cleanup deferred for %s (broken=%d vms=%d): old=%v new=%v unused=%v",
					tc.name, len(b.broken), len(b.vms), exists(b, oldFile), exists(b, newFile), exists(b, unusedFile))
			}
			if _, ok := b.images.bases["removed"]; ok {
				t.Fatalf("expected unwanted image dropped from bases map despite deferred prune")
			}

			// For missing vm.json, legitimate cleanup resumes after Destroy confirms absence.
			if tc.name == "missing vm.json with disk" || tc.name == "missing vm.json empty dir" {
				m.answer(t, "destroy", `{"status":"absent"}`)
				if err := b.Destroy(t.Context(), "vm-1"); err != nil {
					t.Fatal(err)
				}
				b.images.prune([]api.ImageSpec{{Name: "linux-x64"}})
				if exists(b, oldFile) || exists(b, unusedFile) || !exists(b, newFile) {
					t.Fatalf("expected cleanup to resume after unknown dir removed: old=%v new=%v unused=%v",
						exists(b, oldFile), exists(b, newFile), exists(b, unusedFile))
				}
			}
		})
	}
}
