package disk

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// These tests compare the package with QEMU. They need its tools.

// qemu runs one of them.
func qemu(t *testing.T, tool string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath(tool); err != nil {
		t.Skip(err)
	}
	out, err := exec.CommandContext(t.Context(), tool, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", tool, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// sameForQEMU has QEMU check an image and compare it with another.
func sameForQEMU(t *testing.T, format Format, path string, wantFormat Format, want string) {
	t.Helper()
	if format != Raw {
		qemu(t, "qemu-img", "check", "-q", "-f", string(format), path) // fails for lost clusters as well
	}
	out := qemu(t, "qemu-img", "compare", "-f", string(wantFormat), "-F", string(format), want, path)
	if out != "Images are identical.\n" { // it adds a warning if only the size differs
		t.Errorf("%s: %s", format, out)
	}
}

func TestQEMUReadsOurs(t *testing.T) {
	t.Parallel()
	for i, size := range []int64{1, 512, 64<<10 - 512, 1<<20 + 1000, 5<<20 + 3*512, 70 << 20} {
		raw, _ := newDisk(t, size, byte(i))
		for _, format := range []Format{QCOW2, VHDX, Raw} {
			sameForQEMU(t, format, convert(t, format, raw), Raw, raw)
		}
	}
	raw, places, data := newLargeDisk(t)
	for _, format := range []Format{QCOW2, Raw} {
		sameForQEMU(t, format, convert(t, format, raw), Raw, raw)
	}
	// Of a VHDX file QEMU would read all the zeros.
	image := convert(t, VHDX, raw)
	for _, at := range places {
		part := func(format Format, path string) string {
			return fmt.Sprintf("driver=raw,offset=%d,size=%d,file.driver=%s,file.file.filename=%s", at, len(data), format, path)
		}
		qemu(t, "qemu-img", "compare", "--image-opts", part(Raw, raw), part(VHDX, image))
	}
}

func TestReadQCOW2(t *testing.T) {
	t.Parallel()
	raw, want := newDisk(t, 5<<20+1000, 1)
	for _, options := range []string{
		"compat=0.10,cluster_size=512", "compat=0.10,cluster_size=64k", "compat=0.10,cluster_size=2M",
		"compat=1.1,cluster_size=512", "compat=1.1,cluster_size=4k", "compat=1.1,cluster_size=2M",
		"preallocation=metadata", "preallocation=full", "refcount_bits=1", "lazy_refcounts=on",
	} {
		for _, flags := range [][]string{{"-S", "4k"}, {"-c"}} {
			if strings.HasPrefix(options, "preallocation") && flags[0] == "-c" {
				continue // QEMU cannot do that
			}
			t.Run(options+flags[0], func(t *testing.T) {
				image := filepath.Join(t.TempDir(), "image")
				args := append([]string{"convert", "-f", "raw", "-O", "qcow2", "-o", options}, flags...)
				qemu(t, "qemu-img", append(args, raw, image)...)
				report := qemu(t, "qemu-img", "check", image)
				if packed := !strings.Contains(report, " 0.00% compressed"); packed != (flags[0] == "-c") {
					t.Fatalf("this is not the image to test with:\n%s", report)
				}
				if !bytes.Equal(content(t, image), want) {
					t.Error("read something else than QEMU wrote")
				}
				if !bytes.Equal(content(t, convert(t, QCOW2, image)), want) {
					t.Error("wrote something else than it read")
				}
			})
		}
	}
}

func TestReadVHDX(t *testing.T) {
	t.Parallel()
	raw, want := newDisk(t, 70<<20, 1)
	for _, options := range []string{
		"subformat=dynamic,block_size=1M", "subformat=dynamic", "subformat=dynamic,block_size=256M",
		"subformat=dynamic,block_state_zero=off", "subformat=fixed,block_size=8M",
	} {
		t.Run(options, func(t *testing.T) {
			image := filepath.Join(t.TempDir(), "image")
			qemu(t, "qemu-img", "convert", "-f", "raw", "-O", "vhdx", "-o", options, raw, image)
			if !bytes.Equal(content(t, convert(t, Raw, image)), want) {
				t.Error("read something else than QEMU wrote")
			}
		})
	}
	raw, _, _ = newLargeDisk(t)
	image := filepath.Join(t.TempDir(), "image")
	qemu(t, "qemu-img", "convert", "-f", "raw", "-O", "vhdx", raw, image)
	sameForQEMU(t, Raw, convert(t, Raw, image), Raw, raw)
}

// change writes random data, zeros and compressed clusters to random places, and
// discards others.
func change(t *testing.T, r *rand.Rand, image string, size, cluster int64) {
	t.Helper()
	var packed, args []string
	for range 40 {
		at := r.Int64N(size/sector) * sector
		n := min(size-at, sector*(1+r.Int64N(1<<r.IntN(9))))
		if r.IntN(6) == 0 && at/cluster*cluster+cluster <= size {
			packed = append(packed, "-c", fmt.Sprintf("write -c -P %d %d %d", 1+r.IntN(255), at/cluster*cluster, cluster))
			continue
		}
		op := []string{"write -z", "write -zu", "discard", "write -P 97", "write -P 98", "write -P 99"}[r.IntN(6)]
		args = append(args, "-c", fmt.Sprintf("%s %d %d", op, at, n))
	}
	// This fails for each cluster that is stored already.
	exec.CommandContext(t.Context(), "qemu-io", append(packed, "-f", "qcow2", image)...).Run()
	qemu(t, "qemu-io", append(args, "-f", "qcow2", image)...)
}

// TestChains reads disks that consist of several files with clusters and sizes
// of all kinds, in which QEMU has written.
func TestChains(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(1, 2))
	for i := range 4 {
		path, _ := newDisk(t, 1+r.Int64N(4<<20), byte(i))
		dir := t.TempDir()
		format, last := Raw, int64(0)
		for depth := range 3 {
			next := filepath.Join(dir, strconv.Itoa(depth))
			size := sector * (1 + r.Int64N(5<<20/sector))
			cluster := int64(512) << r.IntN(13)
			compat := []string{"0.10", "1.1"}[r.IntN(2)]
			qemu(t, "qemu-img", "create", "-q", "-f", "qcow2", "-F", string(format), "-b", path,
				"-o", fmt.Sprintf("compat=%s,cluster_size=%d", compat, cluster), next, strconv.FormatInt(size, 10))
			change(t, r, next, size, cluster)
			path, format, last = next, QCOW2, size
		}
		want := filepath.Join(dir, "want")
		qemu(t, "qemu-img", "convert", "-O", "raw", path, want)
		for _, format := range []Format{QCOW2, VHDX, Raw} {
			sameForQEMU(t, format, convert(t, format, path), Raw, want)
		}
		if b, err := os.ReadFile(want); err != nil || !bytes.Equal(content(t, path), b) || int64(len(b)) != last {
			t.Errorf("read something else than QEMU does: %v", err)
		}
	}
}

func TestOverlayInQEMU(t *testing.T) {
	t.Parallel()
	raw, _ := newDisk(t, 3<<20, 1)
	base := convert(t, QCOW2, raw)
	for _, name := range []string{base, filepath.Base(base)} {
		overlay := filepath.Join(filepath.Dir(base), "overlay")
		if err := CreateOverlay(overlay, name, 5<<20); err != nil {
			t.Fatal(err)
		}
		var info struct {
			Size    int64  `json:"virtual-size"`
			Backing string `json:"backing-filename"`
			Format  Format `json:"backing-filename-format"`
		}
		if err := json.Unmarshal([]byte(qemu(t, "qemu-img", "info", "--output=json", overlay)), &info); err != nil {
			t.Fatal(err)
		}
		if info.Size != 5<<20 || info.Backing != name || info.Format != QCOW2 {
			t.Errorf("QEMU sees %+v", info)
		}
		change(t, rand.New(rand.NewPCG(3, 4)), overlay, 5<<20, 64<<10)
		if err := Grow(overlay, 9<<20); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(t.TempDir(), "want")
		qemu(t, "qemu-img", "convert", "-O", "raw", overlay, want)
		sameForQEMU(t, QCOW2, overlay, Raw, want)
		sameForQEMU(t, QCOW2, convert(t, QCOW2, overlay), Raw, want)
	}
	sameForQEMU(t, QCOW2, base, Raw, raw) // nobody has written to it
}

// TestGrowLikeQEMU grows images with small clusters, whose tables have to move.
func TestGrowLikeQEMU(t *testing.T) {
	t.Parallel()
	raw, want := newDisk(t, 3<<20, 1)
	for _, options := range []string{
		"compat=0.10,cluster_size=512", "compat=1.1,cluster_size=1k", "compat=1.1,cluster_size=4k",
		"compat=1.1", "compat=0.10,cluster_size=2M",
	} {
		t.Run(options, func(t *testing.T) {
			dir := t.TempDir()
			ours, theirs := filepath.Join(dir, "ours"), filepath.Join(dir, "theirs")
			for _, image := range []string{ours, theirs} {
				qemu(t, "qemu-img", "convert", "-f", "raw", "-O", "qcow2", "-o", options, raw, image)
			}
			cluster := clusterSize(t, ours)
			for _, size := range []int64{3<<20 + 512, 5 << 20, 20 << 20, 1 << 30, 64 << 30, 5 << 40} {
				if size/(cluster/8*cluster)*8 > maxL1 {
					if err := Grow(ours, size); err == nil || !strings.Contains(err.Error(), "clusters are too small") {
						t.Errorf("%d bytes are too many for these clusters: %v", size, err)
					}
					break
				}
				if err := Grow(ours, size); err != nil {
					t.Fatal(err)
				}
				if i, err := Stat(ours); err != nil || i.Size != size {
					t.Errorf("%+v, %v", i, err)
				}
				if size <= 1<<20*cluster { // or many small tables keep QEMU busy
					qemu(t, "qemu-img", "resize", "-q", theirs, strconv.FormatInt(size, 10))
					sameForQEMU(t, QCOW2, ours, QCOW2, theirs)
				}
			}
			qemu(t, "qemu-img", "check", "-q", ours)
			change(t, rand.New(rand.NewPCG(5, 6)), ours, 3<<20, cluster) // it can go on using it
			qemu(t, "qemu-img", "check", "-q", ours)
		})
	}

	// Without the last write the file has to be as good as before.
	image := filepath.Join(t.TempDir(), "image")
	qemu(t, "qemu-img", "convert", "-f", "raw", "-O", "qcow2", "-o", "cluster_size=512", raw, image)
	for range 2 {
		f, err := os.OpenFile(image, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		q := header(t, f)
		old := q.qcow2Header
		q.L1Size *= 50
		if _, err := q.moveTables(f, old); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(content(t, image), want) {
			t.Error("the content is gone after an interruption")
		}
		out, err := exec.Command("qemu-img", "check", image).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "leaked clusters were found") || strings.Contains(string(out), "ERROR") {
			t.Errorf("want nothing but lost clusters after an interruption: %v\n%s", err, out)
		}
	}
	if err := Grow(image, 100<<20); err != nil {
		t.Fatal(err)
	}
	if got := content(t, image); !bytes.Equal(got[:len(want)], want) || !isEmpty(got[len(want):]) {
		t.Error("the content is gone after growing")
	}
}

func header(t *testing.T, f *os.File) *qcow2 {
	t.Helper()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	q, err := readQCOW2(io.NewSectionReader(f, 0, st.Size()))
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func clusterSize(t *testing.T, path string) int64 {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return header(t, f).cluster
}

// TestRealImage converts the image that RUNHERD_TEST_IMAGE names.
func TestRealImage(t *testing.T) {
	src := os.Getenv("RUNHERD_TEST_IMAGE")
	if src == "" {
		t.Skip("RUNHERD_TEST_IMAGE is not set")
	}
	from, err := Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []Format{QCOW2, VHDX, Raw} {
		start := time.Now()
		dst := convert(t, format, src)
		t.Logf("%s took %v", format, time.Since(start))
		sameForQEMU(t, format, dst, from.Format, src)
	}
}

func TestGrowQCOW2V2CrashSafety(t *testing.T) {
	t.Parallel()
	raw, want := newDisk(t, 3<<20, 11)

	for _, tc := range []struct {
		name      string
		options   string
		newSize   int64
		wantFirst headerWrite
		wantSteps int
		move      bool
	}{
		{
			name:      "in-place L1 growth",
			options:   "compat=0.10,cluster_size=2M",
			newSize:   1 << 40,
			wantFirst: headerWrite{qcow2OffL1Size, qcow2EndL1Size},
			wantSteps: 2,
			move:      false,
		},
		{
			name:      "table relocation growth",
			options:   "compat=0.10,cluster_size=512",
			newSize:   64 << 20,
			wantFirst: headerWrite{qcow2OffRefTableAt, qcow2EndRefTableAt},
			wantSteps: 4,
			move:      true,
		},
		{
			name:      "refcount table expansion growth",
			options:   "compat=0.10,cluster_size=512",
			newSize:   40 << 30,
			wantFirst: headerWrite{qcow2OffRefTableAt, qcow2EndRefTable},
			wantSteps: 4,
			move:      true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "v2.qcow2")
			qemu(t, "qemu-img", "convert", "-f", "raw", "-O", "qcow2", "-o", tc.options, raw, path)

			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()

			q := header(t, f)
			if q.Version != 2 {
				t.Fatalf("version = %d, want 2", q.Version)
			}
			old := q.qcow2Header
			entries := q.entriesFor(tc.newSize)
			if entries <= int64(old.L1Size) {
				t.Fatalf("test setup error: entries %d <= old L1Size %d", entries, old.L1Size)
			}
			q.Size = uint64(tc.newSize)
			q.L1Size = uint32(entries)

			var free func() error
			headEnd := qcow2EndL1Size
			used, space := int64(old.L1Size)*8, roundUp(int64(old.L1Size)*8, q.cluster)
			if tc.move {
				if entries*8 <= space {
					t.Fatalf("test setup error: expected moveTables (entries*8=%d <= space=%d)", entries*8, space)
				}
				headEnd = qcow2EndRefTable
				free, err = q.moveTables(f, old)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				if entries*8 > space {
					t.Fatalf("test setup error: expected in-place L1 growth (entries*8=%d > space=%d)", entries*8, space)
				}
				if _, err := f.WriteAt(make([]byte, space-used), int64(old.L1At)+used); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
			head, err := binary.Append(nil, binary.BigEndian, q.qcow2Header)
			if err != nil {
				t.Fatal(err)
			}

			steps := v2GrowSteps(old, q.qcow2Header, headEnd)
			if len(steps) != tc.wantSteps || steps[0] != tc.wantFirst {
				t.Fatalf("steps = %+v, want len=%d first=%+v", steps, tc.wantSteps, tc.wantFirst)
			}
			seenSteps := 0
			err = writeQCOW2Header(f, old, q.qcow2Header, head, headEnd, func(step int) error {
				seenSteps++
				if err := Validate(t.Context(), path); err != nil {
					return fmt.Errorf("step %d Validate failed: %w", step, err)
				}
				info, err := Stat(path)
				if err != nil {
					return fmt.Errorf("step %d Stat failed: %w", step, err)
				}
				wantLen := int64(old.Size)
				if step == len(steps)-1 {
					wantLen = tc.newSize
				}
				if info.Size != wantLen {
					return fmt.Errorf("step %d size = %d, want %d", step, info.Size, wantLen)
				}
				img, err := open(path)
				if err != nil {
					return fmt.Errorf("step %d open failed: %w", step, err)
				}
				defer img.close()
				got := make([]byte, len(want))
				if err := img.read(got, 0); err != nil {
					return fmt.Errorf("step %d read failed: %w", step, err)
				}
				if !bytes.Equal(got, want) {
					return fmt.Errorf("step %d content corrupted", step)
				}
				if info.Size > int64(len(want)) {
					if err := checkZero(img, int64(len(want)), info.Size); err != nil {
						return fmt.Errorf("step %d grown tail not zero: %w", step, err)
					}
				}
				out, qErr := exec.Command("qemu-img", "check", path).CombinedOutput()
				if strings.Contains(string(out), "ERROR") {
					return fmt.Errorf("step %d qemu-img check reported ERROR: %v\n%s", step, qErr, out)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if seenSteps != len(steps) {
				t.Fatalf("seenSteps = %d, want %d", seenSteps, len(steps))
			}
			if free != nil {
				if err := free(); err != nil {
					t.Fatal(err)
				}
				if err := f.Sync(); err != nil {
					t.Fatal(err)
				}
			}
			qemu(t, "qemu-img", "check", "-q", path)
		})
	}
}
