package disk

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newDisk makes a sparse raw file with data in some places and at the end. It
// returns the path and what a VM would see.
func newDisk(t *testing.T, size int64, seed byte) (path string, content []byte) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "disk.raw")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	source := rand.NewChaCha8([32]byte{seed})
	r := rand.New(source)
	content = make([]byte, roundUp(size, sector))
	for i := range 12 {
		at := r.Int64N(size)
		if i == 1 {
			at = size - 1
		}
		p := content[at:min(size, at+1+r.Int64N(1<<r.IntN(22)))]
		source.Read(p)
		if i%2 == 0 { // something to compress
			for j := range p {
				p[j] &= 3
			}
		}
		if _, err := f.WriteAt(p, at); err != nil {
			t.Fatal(err)
		}
	}
	return path, content
}

// convert makes a new image and returns its path.
func convert(t *testing.T, format Format, src string) string {
	t.Helper()
	for range 2 { // what was in a buffer must not matter
		chunks.Put((*[chunkSize]byte)(used(chunkSize)))
	}
	dst := filepath.Join(t.TempDir(), "disk."+string(format))
	if err := Convert(t.Context(), dst, format, src); err != nil {
		t.Fatal(err)
	}
	return dst
}

// used returns a buffer that is not empty.
func used(n int) []byte { return bytes.Repeat([]byte{0xee}, n) }

// content reads a whole disk.
func content(t *testing.T, path string) []byte {
	t.Helper()
	img, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer img.close()
	b := used(int(img.info().Size))
	if err := img.read(b, 0); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRoundTrip(t *testing.T) {
	for i, size := range []int64{1, 512, 64 << 10, 1<<20 + 1000, 5<<20 + 3*512, 70 << 20} {
		src, want := newDisk(t, size, byte(i))
		for _, format := range []Format{QCOW2, VHDX, VHDX, QCOW2, QCOW2, Raw, Raw} {
			src = convert(t, format, src)
			if got, err := Stat(src); err != nil || got != (Info{Format: format, Size: int64(len(want))}) {
				t.Errorf("%s with %d bytes: %+v, %v", format, size, got, err)
			}
			if !bytes.Equal(content(t, src), want) {
				t.Fatalf("%s with %d bytes: the content changed", format, size)
			}
		}
	}
}

// newLargeDisk makes a disk of 64 GiB that has the same data in a few places.
func newLargeDisk(t *testing.T) (path string, places []int64, data []byte) {
	t.Helper()
	const size = 64 << 30
	path = filepath.Join(t.TempDir(), "large.raw")
	data = make([]byte, 1<<20)
	rand.NewChaCha8([32]byte{}).Read(data)
	places = []int64{0, size / 4, size / 3 &^ 4095, size - int64(len(data))}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	makeSparse(f)
	for _, at := range places {
		if _, err := f.WriteAt(data, at); err != nil {
			t.Fatal(err)
		}
	}
	return path, places, data
}

// TestLargeDisk must not take longer than the few data on the disk need.
func TestLargeDisk(t *testing.T) {
	src, places, want := newLargeDisk(t)
	start := time.Now()
	for _, format := range []Format{QCOW2, VHDX, Raw} {
		src = convert(t, format, src)
		img, err := open(src)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(want))
		for _, at := range places {
			if err := img.read(got, at); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s: wrong content at %d: %v", format, at, err)
			}
		}
		filled, most := int64(0), int64(len(places)*len(want))+2<<20
		if format == VHDX { // on Windows its blocks have no holes
			most += int64(len(places)) * vhdxBlock
		}
		st, _ := img.files[0].Stat()
		for off := int64(0); off < st.Size(); {
			from, to := allocated(img.files[0], off, st.Size())
			filled, off = filled+to-from, to
		}
		if filled > most {
			t.Errorf("%s: the file takes up %d bytes", format, filled)
		}
		img.close()
	}
	t.Logf("three conversions took %v", time.Since(start))
	if err := Grow(src, 128<<30); err != nil { // so that no data is at the end
		t.Fatal(err)
	}
	convert(t, QCOW2, src)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("four conversions took %v; are they reading the empty parts?", d)
	}
}

func TestConvertFails(t *testing.T) {
	dir := t.TempDir()
	good, _ := newDisk(t, 1<<20, 1)
	cut := convert(t, QCOW2, good)
	if err := os.Truncate(cut, 200<<10); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst")
	for _, c := range []struct {
		src    string
		format Format
		want   string
	}{
		{filepath.Join(dir, "missing"), Raw, "missing"},
		{dir, Raw, "not a regular file"},
		{good, "vmdk", `no disk format "vmdk"`},
		{cut, Raw, "ends too early"},
	} {
		if err := Convert(t.Context(), dst, c.format, c.src); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("want an error with %q, got %v", c.want, err)
		}
		if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: a file was left behind", c.want)
		}
	}

	if err := os.WriteFile(dst, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Convert(t.Context(), dst, Raw, good); err == nil || !strings.Contains(err.Error(), "exists already") {
		t.Errorf("overwrote a file: %v", err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "mine" {
		t.Error("an existing file was changed")
	}
}

// TestCancel stops the conversion of an image that would fill any disk: each
// entry of each table refers to the same cluster.
func TestCancel(t *testing.T) {
	const entries = 128
	b := make([]byte, 4*pieceSize)
	head, err := binary.Append(nil, binary.BigEndian, qcow2Header{
		Magic: [4]byte{'Q', 'F', 'I', 0xfb}, Version: 3, Length: qcow2Length, ClusterBits: 16,
		Size: entries * l2Span, L1Size: entries, L1At: pieceSize,
	})
	if err != nil {
		t.Fatal(err)
	}
	copy(b, head)
	for i := range entries {
		binary.BigEndian.PutUint64(b[pieceSize+i*8:], 2*pieceSize)
	}
	for i := range pieceSize / 8 {
		binary.BigEndian.PutUint64(b[2*pieceSize+i*8:], 3*pieceSize)
	}
	b[3*pieceSize] = 1
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.WriteFile(src, b, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan time.Time, 1)
	time.AfterFunc(100*time.Millisecond, func() {
		stopped <- time.Now()
		cancel()
	})
	if err := Convert(ctx, dst, Raw, src); !errors.Is(err, context.Canceled) {
		t.Errorf("want a cancelled conversion, got %v", err)
	}
	d := time.Since(<-stopped)
	t.Logf("it took %v to stop", d)
	if d > 5*time.Second { // well below a second, unless the disk is slow or busy
		t.Error("that is too long")
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Error("a file was left behind")
	}
}

func TestOverlay(t *testing.T) {
	raw, want := newDisk(t, 3<<20, 1)
	base := convert(t, QCOW2, raw)
	dir := filepath.Dir(base)
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	if err := CreateOverlay(first, base, 3<<20); err != nil {
		t.Fatal(err)
	}
	if err := CreateOverlay(second, "first", 5<<20); err != nil { // next to it
		t.Fatal(err)
	}
	if got, err := Stat(second); err != nil || got != (Info{QCOW2, 5 << 20, "first"}) {
		t.Errorf("%+v, %v", got, err)
	}
	want = append(want, make([]byte, 2<<20)...)
	flat := convert(t, QCOW2, second)
	if !bytes.Equal(content(t, second), want) || !bytes.Equal(content(t, flat), want) {
		t.Error("the overlay has something else than the disk below it")
	}
	if i, err := Stat(flat); err != nil || i.Backing != "" {
		t.Errorf("a converted disk depends on another: %+v, %v", i, err)
	}

	// The overlay says which format the file below has. That is not guessed, and
	// a raw disk stays one if its guest makes it look like an image.
	b, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	third := filepath.Join(dir, "third")
	for _, format := range []string{"vhdx", "", "raw"} {
		binary.BigEndian.PutUint32(b[qcow2Length+4:], uint32(len(format)))
		copy(b[qcow2Length+8:], format+"\x00\x00\x00\x00\x00")
		if err := os.WriteFile(third, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if format != "raw" {
			if _, err := open(third); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("says %q", format)) {
				t.Errorf("opened a file based on one of the format %q: %v", format, err)
			}
			continue
		}
		file, err := os.ReadFile(base)
		if err != nil {
			t.Fatal(err)
		}
		if n := min(len(file), 3<<20); !bytes.Equal(content(t, third)[:n], file[:n]) {
			t.Error("a raw disk was taken for an image")
		}
	}

	link := filepath.Join(dir, "link")
	if err := os.Link(base, link); err != nil {
		t.Fatal(err)
	}
	for want, create := range map[string]func() error{
		"cannot hold":        func() error { return CreateOverlay(filepath.Join(dir, "x"), base, 1<<20) },
		"is not a QCOW2":     func() error { return CreateOverlay(filepath.Join(dir, "x"), raw, 3<<20) },
		"missing":            func() error { return CreateOverlay(filepath.Join(dir, "x"), "missing", 3<<20) },
		"based on itself":    func() error { return CreateOverlay(base, filepath.Base(base), 3<<20) },
		"link would be":      func() error { return CreateOverlay(link, base, 3<<20) },
		"the limit is 64 Ti": func() error { return CreateOverlay(filepath.Join(dir, "x"), base, -1) },
	} {
		if err := create(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error with %q, got %v", want, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "x")); err == nil {
		t.Error("a file was left behind")
	}
	if !bytes.Equal(content(t, second), want) {
		t.Error("a mistake changed the disks")
	}
	if err := os.Truncate(base, 0); err != nil {
		t.Fatal(err)
	}
	if err := Convert(t.Context(), filepath.Join(dir, "x"), Raw, second); err == nil || !strings.Contains(err.Error(), "not a QCOW2 file") {
		t.Errorf("read a file of another format: %v", err)
	}
	if err := os.Remove(base); err != nil {
		t.Fatal(err)
	}
	if _, err := Stat(second); err != nil {
		t.Errorf("Stat needs the files below: %v", err)
	}
	if err := Convert(t.Context(), filepath.Join(dir, "x"), Raw, second); err == nil || !strings.Contains(err.Error(), "based on") {
		t.Errorf("converted a disk without what it is based on: %v", err)
	}
	if err := CreateOverlay(first, "second", 5<<20); err != nil {
		t.Fatal(err)
	}
	if err := Convert(t.Context(), filepath.Join(dir, "x"), Raw, second); err == nil || !strings.Contains(err.Error(), "itself") {
		t.Errorf("followed a circle: %v", err)
	}
}

func TestGrow(t *testing.T) {
	raw, want := newDisk(t, 1<<20+1000, 1)
	overlay := filepath.Join(t.TempDir(), "overlay")
	base := convert(t, QCOW2, raw)
	if err := CreateOverlay(overlay, base, 1<<20+1024); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{raw, convert(t, QCOW2, raw), overlay} {
		for _, size := range []int64{1<<20 + 1000, 1<<20 + 2000, 40 << 20} {
			if err := Grow(path, size); err != nil {
				t.Fatal(err)
			}
			got := content(t, path)
			if int64(len(got)) != roundUp(size, sector) || !bytes.Equal(got[:len(want)], want) || !isEmpty(got[len(want):]) {
				t.Errorf("%s: growing to %d bytes changed the content", path, size)
			}
		}
		if err := Grow(path, 1<<20); err == nil || !strings.Contains(err.Error(), "cannot shrink") {
			t.Errorf("%s: %v", path, err)
		}
	}
	if err := Grow(convert(t, VHDX, raw), 80<<20); err == nil || !strings.Contains(err.Error(), "Resize-VHD") {
		t.Errorf("VHDX: %v", err)
	}
	// Growing must not bring to light what a smaller overlay hides.
	if err := Grow(base, 80<<20); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(raw, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("hidden"), 39<<20); err != nil {
		t.Fatal(err)
	}
	if err := CreateOverlay(overlay, convert(t, QCOW2, raw), 40<<20); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(overlay)
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint64(b[24:], 1<<20)
	if err := os.WriteFile(overlay, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Grow(overlay, 50<<20); err == nil || !strings.Contains(err.Error(), "behind its end") {
		t.Errorf("an overlay that is smaller than its backing file: %v", err)
	}
}

// TestGrowUnusual is about files that are not as this package writes them.
func TestGrowUnusual(t *testing.T) {
	raw, want := newDisk(t, 1<<20, 1)
	path := convert(t, QCOW2, raw)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	counts := int(binary.BigEndian.Uint64(good[48:])) - pieceSize
	for _, c := range []struct {
		at    int
		bytes string
		want  string
	}{
		{63, "\x01", "snapshots or bitmaps"},
		{95, "\x01", "snapshots or bitmaps"},
		{99, "\x03", "do not have 16 bits"},
		{48, "\x00\x00\x00\x00\x00\x00\x02\x00", "the reference counts has no valid place"},
		{56, "\x00\x00\x01\x00", "the reference counts has no valid place"},
		{counts + 3, "\x02", "count of cluster 1 is wrong"},
	} {
		b := bytes.Clone(good)
		copy(b[c.at:], c.bytes)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Grow(path, 5<<40); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("want an error with %q, got %v", c.want, err)
		}
		if !bytes.Equal(content(t, path), want) {
			t.Errorf("%s: the content changed", c.want)
		}
	}

	grown := func(b []byte, size int64) *source {
		t.Helper()
		if err := errors.Join(os.WriteFile(path, b, 0o600), Grow(path, size)); err != nil {
			t.Fatal(err)
		}
		img, err := open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(img.close)
		return img
	}
	// The table of the reference counts can be larger than it has to be.
	b := append(bytes.Clone(good), make([]byte, pieceSize)...)
	b[59] = 2
	b[counts+2*len(good)/pieceSize+1] = 1
	got := used(len(want))
	if err := grown(b, 5<<40).read(got, 0); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the content changed: %v", err)
	}
	// The rest of the cluster with the L1 table can have anything in it.
	copy(good[pieceSize+8:], used(pieceSize-8))
	if from, to, err := grown(good, 1<<40).data(1<<20, 1<<40); err != nil || from != to {
		t.Errorf("the new part has data from %d to %d: %v", from, to, err)
	}
}

func isEmpty(p []byte) bool { return len(bytes.TrimLeft(p, "\x00")) == 0 }

// smallQCOW2 returns an image with clusters of 512 bytes and one of each kind.
func smallQCOW2(t testing.TB) (file, disk []byte) {
	const cluster = 512
	random := make([]byte, 3*cluster)
	rand.NewChaCha8([32]byte{}).Read(random)
	text := bytes.Repeat([]byte("0123456789abcdef"), 2*cluster/16)
	var packed bytes.Buffer
	var ends []int
	for i := range 2 {
		w, err := flate.NewWriter(&packed, flate.BestCompression)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(text[i*cluster:][:cluster])
		w.Close()
		ends = append(ends, packed.Len())
	}

	const l1, l2, data = 1 * cluster, 2 * cluster, 3 * cluster
	compressed := data + len(random)
	last := compressed + cluster // the file ends in it
	file, err := binary.Append(nil, binary.BigEndian, qcow2Header{
		Magic: [4]byte{'Q', 'F', 'I', 0xfb}, Version: 3, Length: qcow2Length, ClusterBits: 9,
		Size: 100*cluster - 5, L1Size: 2, L1At: l1, RefcountOrder: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	file = binary.BigEndian.AppendUint32(file, extFeature)
	file = binary.BigEndian.AppendUint32(file, 48)
	file = append(file, 0, 40)
	file = append(file, "time travel"...)
	file = append(file, make([]byte, l1-len(file))...)
	file = binary.BigEndian.AppendUint64(file, l2|entryCopied)
	file = append(file, make([]byte, l2-len(file))...)
	for _, e := range []uint64{
		data | entryCopied, data + cluster | entryCopied, // next to each other
		0, entryZero, data + 2*cluster | entryZero,
		data + 2*cluster | entryCopied,
		entryCompressed | uint64(compressed), entryCompressed | uint64(compressed+ends[0]),
		uint64(last) | entryCopied,
	} {
		file = binary.BigEndian.AppendUint64(file, e)
	}
	file = append(file, make([]byte, data-len(file))...)
	file = append(append(file, random...), packed.Bytes()...)
	file = append(append(file, make([]byte, last-len(file))...), random[:100]...)

	disk = make([]byte, 100*cluster)
	copy(disk, random[:2*cluster])
	copy(disk[5*cluster:], random[2*cluster:])
	copy(disk[6*cluster:], text)
	copy(disk[8*cluster:], random[:100])
	return file, disk
}

func inMemory(b []byte) *io.SectionReader {
	return io.NewSectionReader(bytes.NewReader(b), 0, int64(len(b)))
}

func TestQCOW2Clusters(t *testing.T) {
	file, disk := smallQCOW2(t)
	img, err := openQCOW2(inMemory(file))
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 1000 {
		from := r.IntN(len(disk))
		got := used(1 + r.IntN(len(disk)-from))
		if err := img.read(got, int64(from)); err != nil || !bytes.Equal(got, disk[from:][:len(got)]) {
			t.Fatalf("%d bytes at %d: wrong content, %v", len(got), from, err)
		}
	}
	for off, want := range map[int64]int64{0: 0, 1023: 1023, 1024: 5 * 512, 8 * 512: 8 * 512, 9 * 512: 100 * 512} {
		if from, _, err := img.data(off, 100*512); err != nil || from != want {
			t.Errorf("the first data from %d on is at %d instead of %d: %v", off, from, want, err)
		}
	}
}

// TestQCOW2Refused changes one thing at a time in a good image.
func TestQCOW2Refused(t *testing.T) {
	for _, c := range []struct {
		at    int
		bytes string
		want  string
	}{
		{4, "\x00\x00\x00\x01", "version 1 of QCOW"},
		{4, "\x00\x00\x00\x04", "version 4 of QCOW"},
		{32, "\x00\x00\x00\x02", "encrypted"},
		{79, "\x01", "not closed properly"},
		{79, "\x02", "marked as corrupt"},
		{79, "\x04", "external data file"},
		{79, "\x08", "zstd"},
		{79, "\x10", "subclusters"},
		{79, "\x20", `"bit 5"`},
		{74, "\x01", `"time travel"`},
		{20, "\x00\x00\x00\x08", "clusters of 2^8 bytes"},
		{20, "\x00\x00\x00\x16", "clusters of 2^22 bytes"},
		{20, "\xff\xff\xff\xff", "clusters of 2^4294967295 bytes"},
		{24, "\x00\x00\x40\x00\x00\x00\x00\x01", "the limit is 64 TiB"},
		{24, "\xff\xff\xff\xff\xff\xff\xff\xff", "the limit is 64 TiB"},
		{36, "\x00\x00\x00\x01", "L1 table is too short"},
		{36, "\xff\xff\xff\xff", "an L1 table of"},
		{40, "\x00\x00\x00\x00\x00\x00\x01\x00", "beginning of a cluster"},
		{40, "\xff\xff\xff\xff\xff\xff\xfe\x00", "ends too early"},
		{100, "\x00\x00\x00\x67", "a header of 103 bytes"},
		{100, "\xff\xff\xff\xf8", "a header of"},
		{104, "\x01", "compression of type 1"},
		{8, "\x00\x00\x00\x00\x00\x00\x02\x01", "name of the backing file"},
		{8, "\x00\x00\x00\x00\x00\x00\x01\x00\xff\xff\xff\xff", "name of the backing file"},
		{116, "\xff\xff\xff\xff", "extension is too long"},
	} {
		file, _ := smallQCOW2(t)
		copy(file[c.at:], c.bytes)
		if _, err := openQCOW2(inMemory(file)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("want an error with %q, got %v", c.want, err)
		}
	}
	for _, c := range []struct {
		at    int
		bytes string
		want  string
	}{
		{512, "\x00\x00\x00\x00\x00\x00\x04\x02", ""},                     // a reserved bit does no harm
		{100, "\x00\x00\x00\x68\x01\x00\x00\x00\x00\x00\x00\x00\x00", ""}, // a header of 104 bytes and an extension
		{7, "\x02", "came with version 3"},
		{512, "\x80\x00\x00\x00\x00\x01\x00\x00", "ends too early"},
		{1024, "\x80\x00\x00\x00\x00\x01\x00\x00", "ends too early"},
		{1024 + 6*8, "\x40\x00\x00\x00\x00\x00\x06\x07", "cannot unpack"},
		{1024 + 6*8, "\x7f\xff\xff\xff\xff\xff\xff\xff", "cannot unpack"},
	} {
		file, _ := smallQCOW2(t)
		copy(file[c.at:], c.bytes)
		img, err := openQCOW2(inMemory(file))
		if err != nil {
			t.Fatal(err)
		}
		err = img.read(make([]byte, 100*512), 0)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%x at %d: want an error with %q, got %v", c.bytes, c.at, c.want, err)
		}
	}

	// Larger clusters have positions that cannot be right.
	raw, _ := newDisk(t, 64<<10, 1)
	good, err := os.ReadFile(convert(t, QCOW2, raw))
	if err != nil {
		t.Fatal(err)
	}
	table := binary.BigEndian.Uint64(good[pieceSize:]) &^ entryCopied
	for at, want := range map[uint64]string{pieceSize: "the L2 table at byte", table: "the data at byte"} {
		b := bytes.Clone(good)
		b[at+6] ^= 2
		img, err := openQCOW2(inMemory(b))
		if err != nil {
			t.Fatal(err)
		}
		if err := img.read(make([]byte, 64<<10), 0); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error with %q, got %v", want, err)
		}
	}
}

// sparse is a file with some parts that are not zero.
type sparse struct {
	size  int64
	parts map[int64][]byte
}

func (s sparse) ReadAt(p []byte, off int64) (int, error) {
	n := int(max(0, min(int64(len(p)), s.size-off)))
	clear(p[:n])
	for at, b := range s.parts {
		if at < off+int64(n) && off < at+int64(len(b)) {
			copy(p[max(0, at-off):n], b[max(0, off-at):])
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// vhdxParts are what matters in a VHDX file.
type vhdxParts struct{ header, regions, items, values, bat []byte }

const (
	vhdxDisk = 3*vhdxBlock + 1<<20
	inBlock  = vhdxBlock / 4 // position of the data in the second block
)

// smallVHDX returns the parts of a disk with four blocks. The second one is
// stored.
func smallVHDX(t testing.TB) vhdxParts {
	f, err := os.Create(filepath.Join(t.TempDir(), "a"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v := newVHDX(f, vhdxDisk)
	if _, err := v.place(vhdxBlock + inBlock); err != nil {
		t.Fatal(err)
	}
	if _, err := v.finish(); err != nil {
		t.Fatal(err)
	}
	part := func(at int64, n int) []byte {
		b := make([]byte, n)
		if _, err := f.ReadAt(b, at); err != nil {
			t.Fatal(err)
		}
		return b
	}
	return vhdxParts{
		header: part(vhdxHeaderAt, 80), regions: part(vhdxRegionsAt, 16+2*32),
		items: part(vhdxMetadataAt, 32+5*32), values: part(vhdxMetadataAt+vhdxTableSize, 40),
		bat: part(vhdxBATAt, 4*8),
	}
}

// file puts the parts together, with one copy of those that have two.
func (v vhdxParts) file() *io.SectionReader {
	sealed := func(b []byte, size int) []byte {
		b = append(bytes.Clone(b), make([]byte, size)...)[:size]
		clear(b[4:8])
		binary.LittleEndian.PutUint32(b[4:], crc32.Checksum(b, castagnoli))
		return b
	}
	const first = vhdxBATAt + 1<<20 // position of the first stored block
	s := sparse{first + vhdxBlock, map[int64][]byte{
		0:                              []byte("vhdxfile"),
		vhdxHeaderAt:                   sealed(v.header, vhdxHeaderSize),
		vhdxRegionsAt:                  sealed(v.regions, vhdxTableSize),
		vhdxMetadataAt:                 v.items,
		vhdxMetadataAt + vhdxTableSize: v.values,
		vhdxBATAt:                      v.bat,
		first + inBlock:                []byte("hello"),
	}}
	return io.NewSectionReader(s, 0, s.size)
}

func TestVHDXRefused(t *testing.T) {
	set := func(b *[]byte, at int, v string) { copy((*b)[at:], v) }
	for _, c := range []struct {
		want   string
		change func(*vhdxParts)
	}{
		{"both headers are wrong", func(v *vhdxParts) { set(&v.header, 0, "lead") }},
		{"version 2 of VHDX", func(v *vhdxParts) { set(&v.header, 66, "\x02") }},
		{"not closed properly", func(v *vhdxParts) { set(&v.header, 48, "\x01") }},
		{"both region tables", func(v *vhdxParts) { set(&v.regions, 0, "RegI") }},
		{"both region tables", func(v *vhdxParts) { set(&v.regions, 8, "\xff\xff\xff\xff") }},
		{"needs the region 2DC27767-F623-4200-9D64-115E9BFD4A08", func(v *vhdxParts) { set(&v.regions, 16, "\x67") }},
		{"no valid place", func(v *vhdxParts) { set(&v.regions, 8, "\x01") }},
		{"no valid place", func(v *vhdxParts) { set(&v.regions, 32, "\x01") }},
		{"no valid place", func(v *vhdxParts) { set(&v.regions, 32, "\x00\x00\x00\x00") }},
		{"ends too early", func(v *vhdxParts) { set(&v.regions, 32, "\x00\x00\x00\x00\x00\x00\x00\xff") }},
		{"ends too early", func(v *vhdxParts) { set(&v.regions, 40, "\x00\x00\x00\xf0") }},
		{"metadata table is wrong", func(v *vhdxParts) { set(&v.items, 0, "x") }},
		{"metadata table is wrong", func(v *vhdxParts) { set(&v.items, 10, "\xff\xff") }},
		{"needs the metadata CAA16738-FA36-4D43-B3B6-33F0AA44E76B", func(v *vhdxParts) { set(&v.items, 32, "\x38") }},
		{"has no valid place", func(v *vhdxParts) { set(&v.items, 48, "\xff\xff\xff\xff") }},
		{"differencing disk", func(v *vhdxParts) { set(&v.values, 4, "\x02") }},
		{"differencing disk", func(v *vhdxParts) { // has the item for its parent
			set(&v.items, 32+3*32, "\x2d\x5f\xd3\xa8\x0b\xb3\x4d\x45\xab\xf7\xd3\xd8\x48\x34\xab\x0c")
		}},
		{"sectors of 4096 bytes", func(v *vhdxParts) { set(&v.values, 16, "\x00\x10") }},
		{"blocks of 0 bytes", func(v *vhdxParts) { set(&v.values, 0, "\x00\x00\x00\x00") }},
		{"blocks of 536870912 bytes", func(v *vhdxParts) { set(&v.values, 0, "\x00\x00\x00\x20") }},
		{"blocks of 3145728 bytes", func(v *vhdxParts) { set(&v.values, 0, "\x00\x00\x30\x00") }},
		{"the limit is 64 TiB", func(v *vhdxParts) { set(&v.values, 8, "\xff\xff\xff\xff\xff\xff\xff\xff") }},
		{"BAT is too short", func(v *vhdxParts) { set(&v.values, 8, "\x00\x00\x00\x00\x00\x40") }},
	} {
		v := smallVHDX(t)
		c.change(&v)
		if _, err := openVHDX(v.file()); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("want an error with %q, got %v", c.want, err)
		}
	}
	for _, c := range []struct{ entry, want string }{
		{"\x06\x00\x40\x00", ""},
		{"\x03\x00\x40\x00", ""},
		{"\x07\x00\x40\x00", "the state 7"},
		{"\x04\x00\x40\x00", "the state 4"},
		{"\x06\x00\x00\x00", "where the headers are"},
		{"\x06\x00\x50\x00", "ends too early"}, // ends behind the file
		{"\x06\x00\x00\x00\x00\x00\x00\x80", "ends too early"},
	} {
		v := smallVHDX(t)
		copy(v.bat[8:], c.entry)
		img, err := openVHDX(v.file())
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, vhdxDisk)
		err = img.read(b, 0)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%x: want an error with %q, got %v", c.entry, c.want, err)
		}
		if got := string(b[vhdxBlock+inBlock:][:5]); c.want == "" && got != "hello" && c.entry[0] == vhdxPresent {
			t.Errorf("read %q", got)
		}
	}
}

// TestVHDXCopies damages one copy of what a VHDX file has twice.
func TestVHDXCopies(t *testing.T) {
	src, want := newDisk(t, 1<<20, 1)
	good, err := os.ReadFile(convert(t, VHDX, src))
	if err != nil {
		t.Fatal(err)
	}
	const next = 64 << 10
	for places, ok := range map[[2]int]bool{
		{vhdxHeaderAt, vhdxRegionsAt}: true, {vhdxHeaderAt + next, vhdxRegionsAt + next}: true,
		{vhdxHeaderAt, vhdxHeaderAt + next}: false, {vhdxRegionsAt, vhdxRegionsAt + next}: false,
	} {
		b := bytes.Clone(good)
		b[places[0]+20] ^= 1
		b[places[1]+20] ^= 1
		img, err := openVHDX(inMemory(b))
		if ok != (err == nil) {
			t.Errorf("%v: %v", places, err)
		}
		if err != nil {
			continue
		}
		got := make([]byte, len(want))
		if err := img.read(got, 0); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%v: wrong content, %v", places, err)
		}
	}

	// The second header is the newer one.
	for i, ok := range []bool{true, false} {
		b := bytes.Clone(good)
		h := b[vhdxHeaderAt+i*next:][:vhdxHeaderSize]
		h[48] = 1 // there is something in the log
		clear(h[4:8])
		binary.LittleEndian.PutUint32(h[4:], crc32.Checksum(h, castagnoli))
		if _, err := openVHDX(inMemory(b)); ok != (err == nil) {
			t.Errorf("header %d: %v", i+1, err)
		}
	}
}

func TestConvertWithOptions(t *testing.T) {
	src, want := newDisk(t, 1<<20, 7)
	dir := t.TempDir()

	// MaxLogicalSize rejects oversized virtual disks before writing dst.
	dst := filepath.Join(dir, "too-big.raw")
	if err := ConvertWithOptions(t.Context(), dst, Raw, src, ConvertOptions{MaxLogicalSize: 512 << 10}); err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("MaxLogicalSize: got %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("MaxLogicalSize left dst behind: %v", err)
	}

	// MaxWritten stops conversion and removes dst.
	dst = filepath.Join(dir, "limit.raw")
	if err := ConvertWithOptions(t.Context(), dst, Raw, src, ConvertOptions{MaxWritten: 64 << 10}); !errors.Is(err, ErrWriteLimit) {
		t.Fatalf("MaxWritten: want ErrWriteLimit, got %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("MaxWritten left dst behind: %v", err)
	}

	// CheckSpace callback can stop conversion cleanly.
	dst = filepath.Join(dir, "space.raw")
	sentinel := errors.New("disk full sentinel")
	called := 0
	if err := ConvertWithOptions(t.Context(), dst, Raw, src, ConvertOptions{
		CheckSpace: func(written, needed int64) error {
			called++
			if needed <= 0 {
				t.Errorf("CheckSpace called with needed=%d", needed)
			}
			return sentinel
		},
	}); !errors.Is(err, sentinel) {
		t.Fatalf("CheckSpace: want sentinel, got %v", err)
	}
	if called != 1 {
		t.Fatalf("CheckSpace called %d times, want 1", called)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("CheckSpace left dst behind: %v", err)
	}

	// RejectBacking refuses an overlay without opening its missing backing file.
	base := convert(t, QCOW2, src)
	overlay := filepath.Join(dir, "overlay.qcow2")
	if err := CreateOverlay(overlay, base, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(base); err != nil {
		t.Fatal(err)
	}
	dst = filepath.Join(dir, "flat.raw")
	if err := ConvertWithOptions(t.Context(), dst, Raw, overlay, ConvertOptions{RejectBacking: true}); err == nil || !strings.Contains(err.Error(), "complete") {
		t.Fatalf("RejectBacking: got %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("RejectBacking left dst behind: %v", err)
	}

	// VHDX conversion pre-checks BAT size against MaxWritten.
	dst = filepath.Join(dir, "small-limit.vhdx")
	if err := ConvertWithOptions(t.Context(), dst, VHDX, src, ConvertOptions{MaxWritten: 512 << 10}); !errors.Is(err, ErrWriteLimit) {
		t.Fatalf("VHDX BAT MaxWritten: want ErrWriteLimit, got %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("VHDX BAT MaxWritten left dst behind: %v", err)
	}

	// Cancelled context returns context.Canceled without creating dst.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dst = filepath.Join(dir, "canceled.raw")
	if err := ConvertWithOptions(ctx, dst, Raw, src, ConvertOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx: got %v", err)
	}

	// Valid bounded conversion succeeds and preserves content.
	dst = filepath.Join(dir, "ok.qcow2")
	if err := ConvertWithOptions(t.Context(), dst, QCOW2, src, ConvertOptions{
		MaxLogicalSize: 2 << 20,
		MaxWritten:     2 << 20,
		RejectBacking:  true,
		CheckSpace:     func(written, needed int64) error { return nil },
	}); err != nil {
		t.Fatalf("bounded conversion failed: %v", err)
	}
	if !bytes.Equal(content(t, dst), want) {
		t.Fatal("bounded conversion changed content")
	}
}

func TestVHDXStreamingBAT(t *testing.T) {
	// Virtual size slightly over 128 GiB forces a 2 MiB BAT (two 1 MiB chunks)
	// while keeping the writer buffer capped at vhdxBATChunk (1 MiB).
	const (
		diskBytes = (128 << 30) + (2 << 20)
		off1      = int64(512 << 10)
		off2      = int64(128<<30) + vhdxBlock
	)
	path := filepath.Join(t.TempDir(), "multi-chunk.vhdx")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v := newVHDX(f, diskBytes)
	if v.batLen != 2*mib {
		t.Fatalf("batLen = %d, want %d", v.batLen, 2*mib)
	}
	if len(v.chunk) != vhdxBATChunk {
		t.Fatalf("chunk buffer = %d, want %d", len(v.chunk), vhdxBATChunk)
	}
	pos1, err := v.place(off1)
	if err != nil {
		t.Fatal(err)
	}
	pos2, err := v.place(off2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("first"), pos1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("second"), pos2); err != nil {
		t.Fatal(err)
	}
	head, err := v.finish()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(head, 0); err != nil {
		t.Fatal(err)
	}
	if err := Validate(t.Context(), path); err != nil {
		t.Fatalf("Validate multi-chunk VHDX: %v", err)
	}
	img, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer img.close()
	got1, got2 := make([]byte, 5), make([]byte, 6)
	if err := img.read(got1, off1); err != nil || string(got1) != "first" {
		t.Fatalf("off1: got %q, err=%v", got1, err)
	}
	if err := img.read(got2, off2); err != nil || string(got2) != "second" {
		t.Fatalf("off2: got %q, err=%v", got2, err)
	}
	// Verify a bitmap entry slot remained zero rather than vhdxZero.
	ratio := vhdxRatio(vhdxBlock)
	var bm [8]byte
	if err := readFull(f, bm[:], vhdxBATAt+ratio*8); err != nil {
		t.Fatal(err)
	}
	if binary.LittleEndian.Uint64(bm[:]) != 0 {
		t.Fatalf("bitmap entry = %#x, want 0", binary.LittleEndian.Uint64(bm[:]))
	}
}

func TestValidate(t *testing.T) {
	dir := t.TempDir()
	raw, _ := newDisk(t, 1<<20, 3)
	qcow := convert(t, QCOW2, raw)
	vhdxPath := convert(t, VHDX, raw)

	for _, p := range []string{raw, qcow, vhdxPath} {
		if err := Validate(t.Context(), p); err != nil {
			t.Errorf("Validate(%s): %v", p, err)
		}
	}

	// Sparse QCOW2 with a large virtual size validates quickly without
	// materializing sparse contents.
	sparseRaw := filepath.Join(dir, "sparse.raw")
	if err := os.WriteFile(sparseRaw, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(sparseRaw, 1<<30); err != nil {
		t.Fatal(err)
	}
	sparseQCOW := convert(t, QCOW2, sparseRaw)
	if err := Validate(t.Context(), sparseQCOW); err != nil {
		t.Fatalf("Validate sparse QCOW2: %v", err)
	}

	// Duplicate L1 entries pointing to the same valid L2 table validate cleanly.
	dupQCOW := filepath.Join(dir, "dup.qcow2")
	b := make([]byte, 4*pieceSize)
	head, err := binary.Append(nil, binary.BigEndian, qcow2Header{
		Magic: [4]byte{'Q', 'F', 'I', 0xfb}, Version: 3, Length: qcow2Length, ClusterBits: 16,
		Size: 4 * l2Span, L1Size: 4, L1At: pieceSize,
	})
	if err != nil {
		t.Fatal(err)
	}
	copy(b, head)
	for i := range 4 {
		binary.BigEndian.PutUint64(b[pieceSize+i*8:], 2*pieceSize)
	}
	binary.BigEndian.PutUint64(b[2*pieceSize:], 3*pieceSize)
	if err := os.WriteFile(dupQCOW, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(t.Context(), dupQCOW); err != nil {
		t.Fatalf("Validate dup L1 QCOW2: %v", err)
	}

	// Truncated QCOW2 data cluster reference fails Validate even though Stat succeeds.
	cutQCOW := filepath.Join(dir, "cut.qcow2")
	qb, err := os.ReadFile(qcow)
	if err != nil {
		t.Fatal(err)
	}
	l2At := int(binary.BigEndian.Uint64(qb[pieceSize:]) & entryAt)
	if err := os.WriteFile(cutQCOW, qb[:l2At+pieceSize], 0o600); err != nil {
		t.Fatal(err)
	}
	// Point L2 entry 0 beyond the truncated EOF.
	binary.BigEndian.PutUint64(qb[l2At:], uint64(len(qb)))
	if err := os.WriteFile(cutQCOW, qb[:l2At+pieceSize], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Stat(cutQCOW); err != nil {
		t.Fatalf("Stat unexpectedly failed: %v", err)
	}
	if err := Validate(t.Context(), cutQCOW); err == nil || !strings.Contains(err.Error(), "ends too early") {
		t.Fatalf("Validate truncated QCOW2: got %v", err)
	}

	// Compressed QCOW2 cluster pointing at offset 0 fails Validate.
	badComp := filepath.Join(dir, "badcomp.qcow2")
	cb := bytes.Clone(qb)
	binary.BigEndian.PutUint64(cb[l2At:], entryCompressed)
	if err := os.WriteFile(badComp, cb, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(t.Context(), badComp); err == nil || !strings.Contains(err.Error(), "ends too early") {
		t.Fatalf("Validate bad compressed QCOW2: got %v", err)
	}

	// Truncated VHDX (present block extends past EOF) fails Validate even though Stat succeeds.
	vb, err := os.ReadFile(vhdxPath)
	if err != nil {
		t.Fatal(err)
	}
	cutVHDX := filepath.Join(dir, "cut.vhdx")
	if err := os.WriteFile(cutVHDX, vb[:len(vb)-1], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Stat(cutVHDX); err != nil {
		t.Fatalf("Stat unexpectedly failed on cut VHDX: %v", err)
	}
	if err := Validate(t.Context(), cutVHDX); err == nil || !strings.Contains(err.Error(), "ends too early") {
		t.Fatalf("Validate truncated VHDX: got %v", err)
	}

	// Cancelled context returns context.Canceled.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Validate(ctx, qcow); !errors.Is(err, context.Canceled) {
		t.Fatalf("Validate canceled: got %v", err)
	}
}

func TestVHDXMetadataAndHeaders(t *testing.T) {
	// Equal sequence numbers with conflicting headers are rejected; identical
	// headers with the same sequence number are accepted.
	src, _ := newDisk(t, 1<<20, 1)
	good, err := os.ReadFile(convert(t, VHDX, src))
	if err != nil {
		t.Fatal(err)
	}
	const next = 64 << 10
	same := bytes.Clone(good)
	copy(same[vhdxHeaderAt+next:vhdxHeaderAt+next+vhdxHeaderSize], same[vhdxHeaderAt:vhdxHeaderAt+vhdxHeaderSize])
	if _, err := openVHDX(inMemory(same)); err != nil {
		t.Fatalf("identical equal-sequence headers rejected: %v", err)
	}
	conflict := bytes.Clone(same)
	conflict[vhdxHeaderAt+next+20] ^= 1
	clear(conflict[vhdxHeaderAt+next+4 : vhdxHeaderAt+next+8])
	binary.LittleEndian.PutUint32(conflict[vhdxHeaderAt+next+4:], crc32.Checksum(conflict[vhdxHeaderAt+next:vhdxHeaderAt+next+vhdxHeaderSize], castagnoli))
	if _, err := openVHDX(inMemory(conflict)); err == nil || !strings.Contains(err.Error(), "same sequence number") {
		t.Fatalf("conflicting equal-sequence headers: got %v", err)
	}

	for _, c := range []struct {
		name   string
		want   string
		change func(*vhdxParts)
	}{
		{
			name: "duplicate BAT region",
			want: "more than one BAT",
			change: func(v *vhdxParts) {
				copy(v.regions[16+32:], v.regions[16:16+32])
			},
		},
		{
			name: "overlapping BAT and metadata",
			want: "overlap",
			change: func(v *vhdxParts) {
				// Point metadata region to BAT offset.
				copy(v.regions[16+32+16:], v.regions[16+16:16+24])
			},
		},
		{
			name: "missing virtual size metadata",
			want: "required metadata",
			change: func(v *vhdxParts) {
				// Drop itemSize (index 1) from metadata table.
				binary.LittleEndian.PutUint16(v.items[10:], 4)
				copy(v.items[32+32:], v.items[32+2*32:])
				v.items = v.items[:32+4*32]
			},
		},
		{
			name: "duplicate metadata item",
			want: "appears more than once",
			change: func(v *vhdxParts) {
				copy(v.items[32+4*32:], v.items[32:32+32])
			},
		},
		{
			name: "wrong metadata length",
			want: "has length 4 instead of 8",
			change: func(v *vhdxParts) {
				binary.LittleEndian.PutUint32(v.items[32+20:], 4)
			},
		},
		{
			name: "zero virtual size",
			want: "virtual disk size of 0",
			change: func(v *vhdxParts) {
				clear(v.values[8:16])
			},
		},
		{
			name: "unaligned virtual size",
			want: "virtual disk size of",
			change: func(v *vhdxParts) {
				v.values[8] = 1
			},
		},
		{
			name: "invalid physical sector size",
			want: "physical sectors of 2048",
			change: func(v *vhdxParts) {
				binary.LittleEndian.PutUint32(v.values[20:], 2048)
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := smallVHDX(t)
			c.change(&v)
			if _, err := openVHDX(v.file()); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want error with %q, got %v", c.want, err)
			}
		})
	}
}

func TestGrowQCOW2DirtyAndRefTable(t *testing.T) {
	raw, want := newDisk(t, 1<<20, 5)
	qcow := convert(t, QCOW2, raw)
	if err := Grow(qcow, 10<<20); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(qcow)
	if err != nil {
		t.Fatal(err)
	}
	if incompat := binary.BigEndian.Uint64(b[72:]); incompat != 0 {
		t.Fatalf("incompatible flags = %#x after Grow, want 0", incompat)
	}
	if err := Validate(t.Context(), qcow); err != nil {
		t.Fatalf("Validate after Grow: %v", err)
	}
	got := content(t, qcow)
	if int64(len(got)) != 10<<20 || !bytes.Equal(got[:len(want)], want) || !isEmpty(got[len(want):]) {
		t.Fatal("Grow changed content")
	}

	// RefTableAt == 0 is rejected.
	clear(b[48:56])
	if err := os.WriteFile(qcow, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Grow(qcow, 5<<40); err == nil || !strings.Contains(err.Error(), "the reference counts has no valid place") {
		t.Fatalf("RefTableAt=0: got %v", err)
	}
}

type countingReaderAt struct {
	r     io.ReaderAt
	reads []int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.reads = append(c.reads, off)
	return c.r.ReadAt(p, off)
}

func TestQCOW2MetadataBudget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Zero-data image still writes QCOW2 metadata (L1, refcount block, refcount
	// table, header). CheckSpace must be called and MaxWritten must bound it.
	zeroRaw := filepath.Join(dir, "zero.raw")
	if err := os.WriteFile(zeroRaw, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(zeroRaw, 1<<20); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("no space for metadata")
	var zeroCalls [][2]int64
	dst := filepath.Join(dir, "zero-space.qcow2")
	if err := ConvertWithOptions(t.Context(), dst, QCOW2, zeroRaw, ConvertOptions{
		CheckSpace: func(written, needed int64) error {
			zeroCalls = append(zeroCalls, [2]int64{written, needed})
			return sentinel
		},
	}); !errors.Is(err, sentinel) {
		t.Fatalf("zero QCOW2 CheckSpace: want sentinel, got %v", err)
	}
	if len(zeroCalls) != 1 || zeroCalls[0][0] != 0 || zeroCalls[0][1] != 3*pieceSize+qcow2Length {
		t.Fatalf("zero QCOW2 CheckSpace calls = %v, want [[0 %d]]", zeroCalls, 3*pieceSize+qcow2Length)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("zero QCOW2 CheckSpace left dst behind: %v", err)
	}

	dst = filepath.Join(dir, "zero-limit.qcow2")
	if err := ConvertWithOptions(t.Context(), dst, QCOW2, zeroRaw, ConvertOptions{
		MaxWritten: 3*pieceSize + qcow2Length - 1,
	}); !errors.Is(err, ErrWriteLimit) {
		t.Fatalf("zero QCOW2 MaxWritten: want ErrWriteLimit, got %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("zero QCOW2 MaxWritten left dst behind: %v", err)
	}

	dst = filepath.Join(dir, "zero-ok.qcow2")
	if err := ConvertWithOptions(t.Context(), dst, QCOW2, zeroRaw, ConvertOptions{
		MaxWritten: 3*pieceSize + qcow2Length,
		CheckSpace: func(written, needed int64) error { return nil },
	}); err != nil {
		t.Fatalf("zero QCOW2 exact budget failed: %v", err)
	}
	if err := Validate(t.Context(), dst); err != nil {
		t.Fatalf("Validate zero QCOW2: %v", err)
	}

	// Dense 1 MiB image: MaxWritten equal to data alone (1 MiB) must fail
	// because L2, L1, refcount block, refcount table, and header are counted.
	fullRaw := filepath.Join(dir, "full.raw")
	full := bytes.Repeat([]byte{0xab}, 1<<20)
	if err := os.WriteFile(fullRaw, full, 0o600); err != nil {
		t.Fatal(err)
	}
	dst = filepath.Join(dir, "data-only-limit.qcow2")
	if err := ConvertWithOptions(t.Context(), dst, QCOW2, fullRaw, ConvertOptions{
		MaxWritten: 1 << 20,
	}); !errors.Is(err, ErrWriteLimit) {
		t.Fatalf("dense QCOW2 data-only MaxWritten: want ErrWriteLimit, got %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("dense QCOW2 left dst behind: %v", err)
	}

	// Exact budget = 1 MiB data + 1 L2 + 1 L1 + 1 refblock + 1 reftable + header.
	exact := int64(1<<20) + 4*pieceSize + qcow2Length
	dst = filepath.Join(dir, "dense-exact-minus1.qcow2")
	if err := ConvertWithOptions(t.Context(), dst, QCOW2, fullRaw, ConvertOptions{
		MaxWritten: exact - 1,
	}); !errors.Is(err, ErrWriteLimit) {
		t.Fatalf("dense QCOW2 exact-1 MaxWritten: want ErrWriteLimit, got %v", err)
	}
	dst = filepath.Join(dir, "dense-exact.qcow2")
	var denseCalls [][2]int64
	if err := ConvertWithOptions(t.Context(), dst, QCOW2, fullRaw, ConvertOptions{
		MaxWritten: exact,
		CheckSpace: func(written, needed int64) error {
			denseCalls = append(denseCalls, [2]int64{written, needed})
			return nil
		},
	}); err != nil {
		t.Fatalf("dense QCOW2 exact budget (%d) failed: %v", exact, err)
	}
	if len(denseCalls) < 2 {
		t.Fatalf("dense QCOW2 CheckSpace calls = %v, want at least 2 (data + finish)", denseCalls)
	}
	if !bytes.Equal(content(t, dst), full) {
		t.Fatal("dense QCOW2 exact budget changed content")
	}
}

func TestVHDXCheckSpaceBeforeFirstDataWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	raw, want := newDisk(t, 1<<20, 9)

	var calls [][2]int64
	dst := filepath.Join(dir, "ok.vhdx")
	if err := ConvertWithOptions(t.Context(), dst, VHDX, raw, ConvertOptions{
		CheckSpace: func(written, needed int64) error {
			calls = append(calls, [2]int64{written, needed})
			return nil
		},
	}); err != nil {
		t.Fatalf("VHDX conversion failed: %v", err)
	}
	if len(calls) < 2 {
		t.Fatalf("VHDX CheckSpace called %d times, want >= 2: %v", len(calls), calls)
	}
	if calls[0] != [2]int64{0, mib} {
		t.Fatalf("call 0 = %v, want [0 %d] (BAT reservation)", calls[0], mib)
	}
	if calls[1][0] != mib || calls[1][1] <= 0 {
		t.Fatalf("call 1 = %v, want written=%d needed>0 (first data write)", calls[1], mib)
	}
	if !bytes.Equal(content(t, dst), want) {
		t.Fatal("VHDX conversion changed content")
	}

	// Failing CheckSpace on the first data write (after BAT reservation) must
	// stop conversion and remove dst.
	sentinel := errors.New("no space for first data write")
	dst = filepath.Join(dir, "fail-data.vhdx")
	n := 0
	if err := ConvertWithOptions(t.Context(), dst, VHDX, raw, ConvertOptions{
		CheckSpace: func(written, needed int64) error {
			n++
			if n == 2 {
				return sentinel
			}
			return nil
		},
	}); !errors.Is(err, sentinel) {
		t.Fatalf("VHDX CheckSpace on first data write: want sentinel, got %v", err)
	}
	if n != 2 {
		t.Fatalf("CheckSpace called %d times, want 2", n)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("VHDX left dst behind: %v", err)
	}
}

func TestQCOW2ValidateSeenL2Limit(t *testing.T) {
	t.Parallel()
	makeQCOW2 := func(l1Entries []uint64) []byte {
		b := make([]byte, 5*pieceSize)
		head, err := binary.Append(nil, binary.BigEndian, qcow2Header{
			Magic: [4]byte{'Q', 'F', 'I', 0xfb}, Version: 3, Length: qcow2Length, ClusterBits: 16,
			Size: uint64(len(l1Entries)) * l2Span, L1Size: uint32(len(l1Entries)), L1At: pieceSize,
		})
		if err != nil {
			t.Fatal(err)
		}
		copy(b, head)
		for i, e := range l1Entries {
			binary.BigEndian.PutUint64(b[pieceSize+i*8:], e)
		}
		return b
	}
	const (
		t1 = 2 * pieceSize
		t2 = 3 * pieceSize
		t3 = 4 * pieceSize
	)

	// 3 distinct L2 tables: allowed at limit 3, rejected at limit 2 without reading t3.
	raw3 := makeQCOW2([]uint64{t1, t2, t3})
	cr := &countingReaderAt{r: bytes.NewReader(raw3)}
	q, err := readQCOW2(io.NewSectionReader(cr, 0, int64(len(raw3))))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.validateWithLimit(t.Context(), 3); err != nil {
		t.Fatalf("validateWithLimit(3) on 3 distinct L2 tables: %v", err)
	}
	cr.reads = nil
	if err := q.validateWithLimit(t.Context(), 2); err == nil || !strings.Contains(err.Error(), "validation limit") {
		t.Fatalf("validateWithLimit(2) on 3 distinct L2 tables: got %v", err)
	}
	for _, off := range cr.reads {
		if off == t3 {
			t.Fatalf("validateWithLimit(2) read third L2 table at %d after hitting limit", t3)
		}
	}

	// Repeated references to already-seen L2 tables after hitting limit pass
	// without re-reading any L2 table.
	rawDup := makeQCOW2([]uint64{t1, t2, t1, t2, t1, t2, t1})
	crDup := &countingReaderAt{r: bytes.NewReader(rawDup)}
	qDup, err := readQCOW2(io.NewSectionReader(crDup, 0, int64(len(rawDup))))
	if err != nil {
		t.Fatal(err)
	}
	crDup.reads = nil
	if err := qDup.validateWithLimit(t.Context(), 2); err != nil {
		t.Fatalf("validateWithLimit(2) with duplicates after limit: %v", err)
	}
	var l2Reads int
	for _, off := range crDup.reads {
		if off == t1 || off == t2 {
			l2Reads++
		}
	}
	if l2Reads != 2 {
		t.Fatalf("L2 reads = %d, want 2 (one per distinct table)", l2Reads)
	}
}

func TestVHDXMetadataBudget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const metaOverhead = vhdxTableSize + 40 + 2*vhdxHeaderSize + 2*vhdxTableSize + 22 // 204,862 bytes

	// Zero-data VHDX still writes BAT (1 MiB) + metadata/headers/regions/head.
	zeroRaw := filepath.Join(dir, "zero.raw")
	if err := os.WriteFile(zeroRaw, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(zeroRaw, mib); err != nil {
		t.Fatal(err)
	}
	exactZero := int64(mib) + metaOverhead
	dst := filepath.Join(dir, "zero-minus1.vhdx")
	if err := ConvertWithOptions(t.Context(), dst, VHDX, zeroRaw, ConvertOptions{
		MaxWritten: exactZero - 1,
	}); !errors.Is(err, ErrWriteLimit) {
		t.Fatalf("zero VHDX exact-1: want ErrWriteLimit, got %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("zero VHDX exact-1 left dst behind: %v", err)
	}

	var zeroCalls [][2]int64
	dst = filepath.Join(dir, "zero-exact.vhdx")
	if err := ConvertWithOptions(t.Context(), dst, VHDX, zeroRaw, ConvertOptions{
		MaxWritten: exactZero,
		CheckSpace: func(written, needed int64) error {
			zeroCalls = append(zeroCalls, [2]int64{written, needed})
			return nil
		},
	}); err != nil {
		t.Fatalf("zero VHDX exact budget (%d) failed: %v", exactZero, err)
	}
	if len(zeroCalls) != 2 || zeroCalls[0] != [2]int64{0, mib} || zeroCalls[1] != [2]int64{mib, metaOverhead} {
		t.Fatalf("zero VHDX CheckSpace calls = %v, want [[0 %d] [%d %d]]", zeroCalls, mib, mib, metaOverhead)
	}
	if err := Validate(t.Context(), dst); err != nil {
		t.Fatalf("Validate zero VHDX: %v", err)
	}

	// Failing CheckSpace on finish metadata removes dst.
	sentinel := errors.New("no space for vhdx metadata")
	dst = filepath.Join(dir, "zero-fail-finish.vhdx")
	if err := ConvertWithOptions(t.Context(), dst, VHDX, zeroRaw, ConvertOptions{
		CheckSpace: func(written, needed int64) error {
			if written == mib {
				return sentinel
			}
			return nil
		},
	}); !errors.Is(err, sentinel) {
		t.Fatalf("zero VHDX finish CheckSpace: want sentinel, got %v", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("zero VHDX finish failure left dst behind: %v", err)
	}

	// Dense 1 MiB VHDX: BAT (1 MiB) + 1 MiB data + metaOverhead.
	fullRaw := filepath.Join(dir, "full.raw")
	full := bytes.Repeat([]byte{0xcd}, mib)
	if err := os.WriteFile(fullRaw, full, 0o600); err != nil {
		t.Fatal(err)
	}
	exactDense := int64(2*mib) + metaOverhead
	dst = filepath.Join(dir, "dense-minus1.vhdx")
	if err := ConvertWithOptions(t.Context(), dst, VHDX, fullRaw, ConvertOptions{
		MaxWritten: exactDense - 1,
	}); !errors.Is(err, ErrWriteLimit) {
		t.Fatalf("dense VHDX exact-1: want ErrWriteLimit, got %v", err)
	}
	dst = filepath.Join(dir, "dense-exact.vhdx")
	if err := ConvertWithOptions(t.Context(), dst, VHDX, fullRaw, ConvertOptions{
		MaxWritten: exactDense,
	}); err != nil {
		t.Fatalf("dense VHDX exact budget (%d) failed: %v", exactDense, err)
	}
	if !bytes.Equal(content(t, dst), full) {
		t.Fatal("dense VHDX exact budget changed content")
	}
}

func TestValidateRefTableAndCompressedRange(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	raw, _ := newDisk(t, 1<<20, 11)
	qcow := convert(t, QCOW2, raw)
	good, err := os.ReadFile(qcow)
	if err != nil {
		t.Fatal(err)
	}

	writeAndValidate := func(name string, b []byte) error {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return Validate(t.Context(), p)
	}

	// Valid control.
	if err := writeAndValidate("good.qcow2", good); err != nil {
		t.Fatalf("valid QCOW2 failed Validate: %v", err)
	}

	// Misaligned RefTableAt.
	b := bytes.Clone(good)
	binary.BigEndian.PutUint64(b[48:], pieceSize+512)
	if err := writeAndValidate("misaligned-reftable.qcow2", b); err == nil || !strings.Contains(err.Error(), "reference counts") {
		t.Fatalf("misaligned RefTableAt: got %v", err)
	}

	// RefTableClusters set with RefTableAt == 0.
	b = bytes.Clone(good)
	clear(b[48:56])
	if err := writeAndValidate("zero-reftable-at.qcow2", b); err == nil || !strings.Contains(err.Error(), "reference counts") {
		t.Fatalf("RefTableAt=0: got %v", err)
	}

	// RefTableAt set past EOF.
	b = bytes.Clone(good)
	binary.BigEndian.PutUint64(b[48:], uint64(len(b)))
	if err := writeAndValidate("eof-reftable.qcow2", b); err == nil || !strings.Contains(err.Error(), "ends too early") {
		t.Fatalf("RefTableAt past EOF: got %v", err)
	}

	// Invalid refcount order (> 6).
	b = bytes.Clone(good)
	binary.BigEndian.PutUint32(b[96:], 7)
	if err := writeAndValidate("bad-reforder.qcow2", b); err == nil || !strings.Contains(err.Error(), "refcount order") {
		t.Fatalf("RefcountOrder=7: got %v", err)
	}

	// Refcount table entry pointing past EOF.
	b = bytes.Clone(good)
	refAt := int(binary.BigEndian.Uint64(b[48:]))
	binary.BigEndian.PutUint64(b[refAt:], uint64(len(b)))
	if err := writeAndValidate("eof-refblock.qcow2", b); err == nil || !strings.Contains(err.Error(), "ends too early") {
		t.Fatalf("refblock past EOF: got %v", err)
	}

	// Compressed cluster claiming 4 sectors near EOF (last sector starts past EOF).
	b = bytes.Clone(good)
	l2At := int(binary.BigEndian.Uint64(b[pieceSize:]) & entryAt)
	sizeBits := 16 - 8
	atBits := 62 - sizeBits
	at := uint64(len(b) - 10)
	extraSectors := uint64(3) // 4 sectors total
	binary.BigEndian.PutUint64(b[l2At:], entryCompressed|(extraSectors<<atBits)|at)
	if err := writeAndValidate("cut-compressed.qcow2", b); err == nil || !strings.Contains(err.Error(), "ends too early") {
		t.Fatalf("truncated multi-sector compressed cluster: got %v", err)
	}

	// Legitimate 1-sector compressed cluster ending inside final sector passes.
	b = bytes.Clone(good)
	at = uint64(len(b) - 10)
	binary.BigEndian.PutUint64(b[l2At:], entryCompressed|at)
	if err := writeAndValidate("partial-last-sector-compressed.qcow2", b); err != nil {
		t.Fatalf("valid 1-sector compressed cluster at EOF rejected: %v", err)
	}
}

func TestCreateOverlayPreservesExisting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	raw, want := newDisk(t, 1<<20, 13)
	base := convert(t, QCOW2, raw)

	// Existing file at dst is untouched when CreateOverlay fails.
	dst := filepath.Join(dir, "existing.qcow2")
	if err := os.WriteFile(dst, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CreateOverlay(dst, base, 512<<10); err == nil {
		t.Fatal("expected error for size smaller than base")
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "keep-me" {
		t.Fatalf("existing file altered on failed CreateOverlay: err=%v got=%q", err, got)
	}

	// Existing directory at dst is untouched when Rename fails, and no temp file leaks.
	dirDst := filepath.Join(dir, "dir-dst")
	if err := os.Mkdir(dirDst, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CreateOverlay(dirDst, base, 1<<20); err == nil {
		t.Fatal("expected error when dst is a directory")
	}
	if entries, err := os.ReadDir(dir); err != nil {
		t.Fatal(err)
	} else {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".overlay-") {
				t.Fatalf("temp overlay file leaked: %s", e.Name())
			}
		}
	}

	// Valid overlay still works and preserves base contents.
	okDst := filepath.Join(dir, "ok.qcow2")
	if err := CreateOverlay(okDst, base, 2<<20); err != nil {
		t.Fatalf("CreateOverlay valid failed: %v", err)
	}
	if got := content(t, okDst); len(got) != 2<<20 || !bytes.Equal(got[:len(want)], want) || !isEmpty(got[len(want):]) {
		t.Fatal("valid overlay content mismatch")
	}
}
