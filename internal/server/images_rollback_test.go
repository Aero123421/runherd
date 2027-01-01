package server

import (
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestImagesPruneRetiredOrderMatrix(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.Store) {
		ctx := t.Context()
		s := &Server{db: db}
		t1 := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		t3 := t2.Add(time.Minute)

		seed := func(name string, rows []*store.Image) *imagesPart {
			t.Helper()
			for _, r := range rows {
				r.Name = name
				if err := db.PutImage(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			p := &imagesPart{work: map[string]*imagesWork{}}
			if err := p.load(ctx, s); err != nil {
				t.Fatal(err)
			}
			return p
		}
		assertKept := func(t *testing.T, p *imagesPart, name string, wantIDs ...string) {
			t.Helper()
			var got []string
			for _, b := range p.builds(name) {
				got = append(got, b.ID)
			}
			slices.Sort(got)
			want := slices.Clone(wantIDs)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("kept builds for %s = %v, want %v", name, got, want)
			}
		}

		t.Run("backwards_clock_keeps_higher_seq", func(t *testing.T) {
			p := seed("backwards", []*store.Image{
				{ID: "back-a", RetiredAt: t3, RetiredSeq: 1, CreatedAt: t1},
				{ID: "back-b", RetiredAt: t1, RetiredSeq: 2, CreatedAt: t2},
				{ID: "back-c", Active: true, CreatedAt: t3},
			})
			if err := p.prune(ctx, s, "backwards", ""); err != nil {
				t.Fatal(err)
			}
			assertKept(t, p, "backwards", "back-b", "back-c")
		})

		t.Run("equal_clock_rollback_keeps_higher_seq", func(t *testing.T) {
			// B has a newer CreatedAt, so DESC order presents B before A;
			// A must still be kept because its RetiredSeq is higher.
			p := seed("tie", []*store.Image{
				{ID: "tie-b", RetiredAt: t1, RetiredSeq: 2, CreatedAt: t2},
				{ID: "tie-a", RetiredAt: t1, RetiredSeq: 3, CreatedAt: t1},
				{ID: "tie-c", Active: true, CreatedAt: t3},
			})
			if err := p.prune(ctx, s, "tie", ""); err != nil {
				t.Fatal(err)
			}
			assertKept(t, p, "tie", "tie-a", "tie-c")
		})

		t.Run("zero_clock_retired_row_not_treated_as_import", func(t *testing.T) {
			p := seed("zero", []*store.Image{
				{ID: "zero-old", RetiredSeq: 1, Recipe: "", CreatedAt: t1},
				{ID: "zero-prev", RetiredSeq: 2, Recipe: "", CreatedAt: t2},
				{ID: "zero-imp", Recipe: "", CreatedAt: t3},
				{ID: "zero-act", Active: true, CreatedAt: t3},
			})
			if err := p.prune(ctx, s, "zero", "zero-imp"); err != nil {
				t.Fatal(err)
			}
			assertKept(t, p, "zero", "zero-act", "zero-imp", "zero-prev")
		})

		t.Run("legacy_multiple_retired_kept_conservatively", func(t *testing.T) {
			p := seed("legacy", []*store.Image{
				{ID: "leg-a", RetiredAt: t2, CreatedAt: t1},
				{ID: "leg-b", RetiredAt: t1, CreatedAt: t2},
				{ID: "leg-stale-auto", Recipe: "r1", CreatedAt: t1},
				{ID: "leg-imp", Recipe: "", CreatedAt: t3},
				{ID: "leg-act", Active: true, CreatedAt: t3},
			})
			if err := p.prune(ctx, s, "legacy", "leg-imp"); err != nil {
				t.Fatal(err)
			}
			assertKept(t, p, "legacy", "leg-a", "leg-act", "leg-b", "leg-imp")
		})

		t.Run("legacy_single_retired_kept", func(t *testing.T) {
			p := seed("legacy1", []*store.Image{
				{ID: "leg1-a", RetiredAt: t1, CreatedAt: t1},
				{ID: "leg1-act", Active: true, CreatedAt: t2},
			})
			if err := p.prune(ctx, s, "legacy1", ""); err != nil {
				t.Fatal(err)
			}
			assertKept(t, p, "legacy1", "leg1-a", "leg1-act")
		})

		t.Run("sequenced_row_beats_newer_timestamp_legacy_row", func(t *testing.T) {
			p := seed("mixed", []*store.Image{
				{ID: "mix-leg-a", RetiredAt: t3, RetiredSeq: 0, CreatedAt: t1},
				{ID: "mix-leg-b", RetiredAt: t2, RetiredSeq: 0, CreatedAt: t2},
				{ID: "mix-prev", RetiredAt: t1, RetiredSeq: 1, CreatedAt: t2},
				{ID: "mix-act", Active: true, CreatedAt: t3},
			})
			if err := p.prune(ctx, s, "mixed", ""); err != nil {
				t.Fatal(err)
			}
			assertKept(t, p, "mixed", "mix-act", "mix-prev")
		})
	})
}

func TestImagesRollbackOrderAcrossImportSnapshotAndRestart(t *testing.T) {
	t1 := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)

	for _, tc := range []struct {
		name     string
		rollback bool // A -> B -> A -> C instead of A -> B -> C
		retireAt [3]time.Time
	}{
		{name: "forward", rollback: false, retireAt: [3]time.Time{t1, t2}},
		{name: "tie", rollback: false, retireAt: [3]time.Time{t1, t1}},
		{name: "backwards", rollback: false, retireAt: [3]time.Time{t3, t1}},
		{name: "rollback_forward", rollback: true, retireAt: [3]time.Time{t1, t2, t3}},
		{name: "rollback_tie", rollback: true, retireAt: [3]time.Time{t1, t1, t1}},
		{name: "rollback_backwards", rollback: true, retireAt: [3]time.Time{t3, t2, t1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			s1, stop1 := startStopServer(t, dataDir)
			lin := s1.imagesAgent("lin", "qemu", imagesLinux)
			win := s1.imagesAgent("win", "hyperv", imagesWindows)
			admin := s1.person(api.RoleAdmin)

			// Set up an unrelated active Windows image that must remain untouched.
			winMan := imagesManifest("windows-x64", imagesWindows, "f")
			winImp, err := win.report(api.ImageBuiltRequest{Manifest: winMan})
			if err != nil {
				t.Fatal(err)
			}
			win.has("windows-x64", winMan.Digest)
			if _, err := admin.Do(t.Context(), http.MethodPost, "/api/v1/images/"+winImp.ID+"/activate", nil, nil); err != nil {
				t.Fatal(err)
			}

			// Import A and activate it, then B, then C (keeping all digests
			// reported in agent inventory).
			importLin := func(c string, created time.Time) (api.Image, *api.ImageManifest) {
				t.Helper()
				man := imagesManifest("linux-x64", imagesLinux, c)
				img, err := lin.report(api.ImageBuiltRequest{Manifest: man})
				if err != nil {
					t.Fatal(err)
				}
				rows, err := s1.db.Images(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range rows {
					if r.ID == img.ID {
						r.CreatedAt = created
						if err := s1.db.PutImage(t.Context(), r); err != nil {
							t.Fatal(err)
						}
					}
				}
				return img, man
			}
			// Rewrite RetiredAt on a specific retired row while preserving the
			// RetiredSeq recorded by store.ActivateImage, simulating NTP skew or ties.
			setRetiredAt := func(id string, at time.Time) {
				t.Helper()
				rows, err := s1.db.Images(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range rows {
					if r.ID == id {
						if r.RetiredSeq == 0 {
							t.Fatalf("expected %s to have RetiredSeq > 0", id)
						}
						r.RetiredAt = at
						if err := s1.db.PutImage(t.Context(), r); err != nil {
							t.Fatal(err)
						}
						return
					}
				}
				t.Fatalf("image %s missing", id)
			}
			activateOnly := func(id string) {
				t.Helper()
				if _, err := s1.db.ActivateImage(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			}
			// Execute activation sequence directly via Store to inject RetiredAt
			// before prune runs, matching real NTP jumps between switches.
			imgA, manA := importLin("a", t1)
			activateOnly(imgA.ID)
			imgB, manB := importLin("b", t2)
			activateOnly(imgB.ID)
			setRetiredAt(imgA.ID, tc.retireAt[0])
			var imgC api.Image
			var manC *api.ImageManifest
			wantPrev, wantDropped := imgB, imgA
			if tc.rollback {
				activateOnly(imgA.ID)
				setRetiredAt(imgB.ID, tc.retireAt[1])
				imgC, manC = importLin("c", t3)
				activateOnly(imgC.ID)
				setRetiredAt(imgA.ID, tc.retireAt[2])
				wantPrev, wantDropped = imgA, imgB
			} else {
				imgC, manC = importLin("c", t3)
				activateOnly(imgC.ID)
				setRetiredAt(imgB.ID, tc.retireAt[1])
			}
			if err := s1.db.PutInventory(t.Context(), lin.id(), api.InventoryRequest{
				Full: true,
				Blobs: []api.BlobState{
					{Digest: manA.Digest, Size: 100, Tier: "ssd"},
					{Digest: manB.Digest, Size: 100, Tier: "ssd"},
					{Digest: manC.Digest, Size: 100, Tier: "ssd"},
				},
			}); err != nil {
				t.Fatal(err)
			}

			// Verify Store.Copy snapshot preserves RetiredSeq before prune.
			snapPath := filepath.Join(t.TempDir(), "snap.db")
			if err := store.Copy(t.Context(), dataDir, snapPath); err != nil {
				t.Fatal(err)
			}
			snapDB, err := store.Open(t.Context(), "", snapPath)
			if err != nil {
				t.Fatal(err)
			}
			snapPart := &imagesPart{work: map[string]*imagesWork{}}
			if err := snapPart.load(t.Context(), &Server{db: snapDB}); err != nil {
				snapDB.Close()
				t.Fatal(err)
			}
			if err := snapPart.prune(t.Context(), &Server{db: snapDB}, "linux-x64", ""); err != nil {
				snapDB.Close()
				t.Fatal(err)
			}
			if snapPart.build(wantPrev.ID) == nil || snapPart.build(wantDropped.ID) != nil || snapPart.build(imgC.ID) == nil {
				snapDB.Close()
				t.Fatalf("snapshot prune kept wrong builds: prev=%v dropped=%v active=%v",
					snapPart.build(wantPrev.ID) != nil, snapPart.build(wantDropped.ID) != nil, snapPart.build(imgC.ID) != nil)
			}
			if err := snapDB.Close(); err != nil {
				t.Fatal(err)
			}

			// Prune via real server step + import another unactivated build D.
			s1.images.mu.Lock()
			if err := s1.images.load(t.Context(), s1.Server); err != nil {
				s1.images.mu.Unlock()
				t.Fatal(err)
			}
			if err := s1.images.prune(t.Context(), s1.Server, "linux-x64", ""); err != nil {
				s1.images.mu.Unlock()
				t.Fatal(err)
			}
			s1.images.mu.Unlock()
			s1.step()

			imgD, manD := importLin("d", t3.Add(time.Minute))
			if err := s1.db.PutInventory(t.Context(), lin.id(), api.InventoryRequest{
				Full: true,
				Blobs: []api.BlobState{
					{Digest: manA.Digest, Size: 100, Tier: "ssd"},
					{Digest: manB.Digest, Size: 100, Tier: "ssd"},
					{Digest: manC.Digest, Size: 100, Tier: "ssd"},
					{Digest: manD.Digest, Size: 100, Tier: "ssd"},
				},
			}); err != nil {
				t.Fatal(err)
			}
			stop1()

			// Restart full server and confirm previous build is still retained,
			// protected in digests(), usable in API list, and activatable.
			s2, stop2 := startStopServer(t, dataDir)
			defer stop2()
			lin2 := s2.imagesAgent("lin-restarted", "qemu", imagesLinux)
			if err := s2.db.PutInventory(t.Context(), lin2.id(), api.InventoryRequest{
				Full: true,
				Blobs: []api.BlobState{
					{Digest: manA.Digest, Size: 100, Tier: "ssd"},
					{Digest: manB.Digest, Size: 100, Tier: "ssd"},
					{Digest: manC.Digest, Size: 100, Tier: "ssd"},
					{Digest: manD.Digest, Size: 100, Tier: "ssd"},
				},
			}); err != nil {
				t.Fatal(err)
			}

			digests := s2.images.digests()
			if !slices.Contains(digests, wantPrev.Manifest.Digest) || !slices.Contains(digests, imgC.Manifest.Digest) || !slices.Contains(digests, winMan.Digest) {
				t.Fatalf("cache protection digests = %v, missing active/previous/unrelated", digests)
			}

			list := s2.imagesList()
			foundPrev, foundDropped, foundWin := false, false, false
			for _, item := range list {
				switch item.ID {
				case wantPrev.ID:
					foundPrev = true
					if !item.Usable || len(item.Machines) != 1 || item.Machines[0].Phase != "ready" {
						t.Fatalf("previous build %s not usable: %+v", wantPrev.ID, item)
					}
				case wantDropped.ID:
					foundDropped = true
				case winImp.ID:
					foundWin = true
					if !item.Active {
						t.Fatalf("unrelated windows image not active: %+v", item)
					}
				}
			}
			if !foundPrev || foundDropped || !foundWin {
				t.Fatalf("list mismatch: foundPrev=%v foundDropped=%v foundWin=%v", foundPrev, foundDropped, foundWin)
			}

			// Re-activating the already-active build C is a no-op.
			admin2 := s2.person(api.RoleAdmin)
			if _, err := admin2.Do(t.Context(), http.MethodPost, "/api/v1/images/"+imgC.ID+"/activate", nil, nil); err != nil {
				t.Fatal(err)
			}

			// Roll back to the actual previous build via HTTP API.
			var activated api.Image
			if _, err := admin2.Do(t.Context(), http.MethodPost, "/api/v1/images/"+wantPrev.ID+"/activate", nil, &activated); err != nil {
				t.Fatalf("rollback activate %s failed: %v", wantPrev.ID, err)
			}
			if !activated.Active || activated.ID != wantPrev.ID {
				t.Fatalf("activated = %+v, want %s active", activated, wantPrev.ID)
			}
			s2.images.mu.Lock()
			if s2.images.build(imgC.ID) == nil || s2.images.build(imgD.ID) == nil || s2.images.build(wantPrev.ID) == nil {
				s2.images.mu.Unlock()
				t.Fatalf("after rollback expected prev=%s, old-active=%s, import=%s kept", wantPrev.ID, imgC.ID, imgD.ID)
			}
			s2.images.mu.Unlock()
		})
	}
}

func TestImagesLegacyDBRetainsAmbiguousRetiredBuildsUntilNextActivation(t *testing.T) {
	dataDir := t.TempDir()
	s1, stop1 := startStopServer(t, dataDir)
	lin := s1.imagesAgent("lin", "qemu", imagesLinux)
	admin := s1.person(api.RoleAdmin)

	t1 := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	manA := imagesManifest("linux-x64", imagesLinux, "a")
	manB := imagesManifest("linux-x64", imagesLinux, "b")
	manC := imagesManifest("linux-x64", imagesLinux, "c")

	// Seed a legacy state directly: A and B retired without RetiredSeq, C active.
	for _, img := range []*store.Image{
		{ID: "leg-a", Name: "linux-x64", Platform: imagesLinux, Digest: manA.Digest, Size: 100, Recipe: "r1", RetiredAt: t2, CreatedAt: t1},
		{ID: "leg-b", Name: "linux-x64", Platform: imagesLinux, Digest: manB.Digest, Size: 100, Recipe: "r2", RetiredAt: t1, CreatedAt: t2},
		{ID: "leg-c", Name: "linux-x64", Platform: imagesLinux, Digest: manC.Digest, Size: 100, Recipe: "r3", Active: true, CreatedAt: t2.Add(time.Minute)},
	} {
		if err := s1.db.PutImage(t.Context(), img); err != nil {
			t.Fatal(err)
		}
	}
	if err := s1.db.PutInventory(t.Context(), lin.id(), api.InventoryRequest{
		Full: true,
		Blobs: []api.BlobState{
			{Digest: manA.Digest, Size: 100, Tier: "ssd"},
			{Digest: manB.Digest, Size: 100, Tier: "ssd"},
			{Digest: manC.Digest, Size: 100, Tier: "ssd"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	s1.step()

	// Importing a new build runs prune; both legacy retired builds must stay.
	manD := imagesManifest("linux-x64", imagesLinux, "d")
	impD, err := lin.report(api.ImageBuiltRequest{Manifest: manD})
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.db.PutInventory(t.Context(), lin.id(), api.InventoryRequest{
		Full: true,
		Blobs: []api.BlobState{
			{Digest: manA.Digest, Size: 100, Tier: "ssd"},
			{Digest: manB.Digest, Size: 100, Tier: "ssd"},
			{Digest: manC.Digest, Size: 100, Tier: "ssd"},
			{Digest: manD.Digest, Size: 100, Tier: "ssd"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// No-op re-activation of active C must not prune or assign RetiredSeq.
	if _, err := admin.Do(t.Context(), http.MethodPost, "/api/v1/images/leg-c/activate", nil, nil); err != nil {
		t.Fatal(err)
	}
	stop1()

	s2, stop2 := startStopServer(t, dataDir)
	defer stop2()
	lin2 := s2.imagesAgent("lin-restarted", "qemu", imagesLinux)
	if err := s2.db.PutInventory(t.Context(), lin2.id(), api.InventoryRequest{
		Full: true,
		Blobs: []api.BlobState{
			{Digest: manA.Digest, Size: 100, Tier: "ssd"},
			{Digest: manB.Digest, Size: 100, Tier: "ssd"},
			{Digest: manC.Digest, Size: 100, Tier: "ssd"},
			{Digest: manD.Digest, Size: 100, Tier: "ssd"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	digests := s2.images.digests()
	for _, d := range []string{manA.Digest, manB.Digest, manC.Digest, manD.Digest} {
		if !slices.Contains(digests, d) {
			t.Fatalf("expected digest %s protected on legacy DB, got %v", d, digests)
		}
	}
	for _, item := range s2.imagesList() {
		if (item.ID == "leg-a" || item.ID == "leg-b") && !item.Usable {
			t.Fatalf("legacy retired build %s should stay usable: %+v", item.ID, item)
		}
	}

	// Once a real activation happens (C -> D), C gets RetiredSeq=1 and prune
	// drops the older unsequenced retired rows leg-a and leg-b.
	if _, err := s2.person(api.RoleAdmin).Do(t.Context(), http.MethodPost, "/api/v1/images/"+impD.ID+"/activate", nil, nil); err != nil {
		t.Fatal(err)
	}
	s2.images.mu.Lock()
	active := s2.images.build(impD.ID)
	prev := s2.images.build("leg-c")
	goneA := s2.images.build("leg-a")
	goneB := s2.images.build("leg-b")
	s2.images.mu.Unlock()
	if active == nil || !active.Active || prev == nil || prev.RetiredSeq != 1 || goneA != nil || goneB != nil {
		t.Fatalf("post-activation state unexpected: active=%+v prev=%+v goneA=%+v goneB=%+v", active, prev, goneA, goneB)
	}
}
