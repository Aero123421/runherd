package blob

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/iotest"
)

func pseudoBytes(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0xdeadbeef))
	b := make([]byte, n)
	for i := 0; i < len(b); i += 8 {
		var tmp [8]byte
		binary.LittleEndian.PutUint64(tmp[:], r.Uint64())
		copy(b[i:], tmp[:])
	}
	return b
}

func TestSplitCDCDeterminismAndBounds(t *testing.T) {
	t.Parallel()
	data := pseudoBytes(42, 16<<20)
	total1, c1, err := IndexCDC(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if total1 != int64(len(data)) {
		t.Fatalf("total = %d, want %d", total1, len(data))
	}
	// Verify every non-final chunk obeys [MinChunkSize, MaxChunkSize] and
	// hashes match raw bytes.
	var off int64
	for i, c := range c1 {
		if i < len(c1)-1 && (c.Size < MinChunkSize || c.Size > MaxChunkSize) {
			t.Errorf("chunk %d size %d outside [%d, %d]", i, c.Size, MinChunkSize, MaxChunkSize)
		}
		if c.Size == 0 || c.Size > MaxChunkSize {
			t.Errorf("chunk %d invalid size %d", i, c.Size)
		}
		if got := sha256.Sum256(data[off : off+int64(c.Size)]); got != c.Digest {
			t.Errorf("chunk %d digest mismatch", i)
		}
		off += int64(c.Size)
	}
	if off != int64(len(data)) {
		t.Fatalf("sum = %d, want %d", off, len(data))
	}
	// Small/odd read sizes produce identical chunk boundaries.
	total2, c2, err := IndexCDC(iotest.HalfReader(iotest.TimeoutReader(bytes.NewReader(data))))
	if err == nil && (total2 != total1 || !slices.Equal(c1, c2)) {
		t.Fatal("FastCDC output differed with HalfReader")
	}
	total3, c3, err := IndexCDC(iotest.OneByteReader(bytes.NewReader(data[:4<<20])))
	if err != nil {
		t.Fatal(err)
	}
	_, c4, err := IndexCDC(bytes.NewReader(data[:4<<20]))
	if err != nil {
		t.Fatal(err)
	}
	if total3 != 4<<20 || !slices.Equal(c3, c4) {
		t.Fatal("FastCDC output differed with OneByteReader")
	}
}

func TestSplitCDCInsertionResync(t *testing.T) {
	t.Parallel()
	const size = 32 << 20
	v1 := pseudoBytes(7, size)
	// Insert 64 KiB (like a newly allocated QCOW2 guest cluster) at offset 8 MiB.
	ins := pseudoBytes(99, 64<<10)
	v2 := make([]byte, 0, size+len(ins))
	v2 = append(v2, v1[:8<<20]...)
	v2 = append(v2, ins...)
	v2 = append(v2, v1[8<<20:]...)

	_, c1, err := IndexCDC(bytes.NewReader(v1))
	if err != nil {
		t.Fatal(err)
	}
	_, c2, err := IndexCDC(bytes.NewReader(v2))
	if err != nil {
		t.Fatal(err)
	}
	have := make(map[[32]byte]bool, len(c1))
	for _, c := range c1 {
		have[c.Digest] = true
	}
	var reused int64
	for _, c := range c2 {
		if have[c.Digest] {
			reused += int64(c.Size)
		}
	}
	ratio := float64(reused) / float64(len(v2))
	if ratio < 0.80 {
		t.Fatalf("FastCDC insertion reuse = %.1f%% (%d/%d bytes), want >= 80%%", ratio*100, reused, len(v2))
	}
	t.Logf("FastCDC 64 KiB insertion reuse on 32 MiB stream: %.1f%% (%d chunks v1, %d chunks v2)", ratio*100, len(c1), len(c2))
}

func TestRecipeEncodeDecodeValidation(t *testing.T) {
	t.Parallel()
	// Empty recipe round-trip.
	raw, err := EncodeRecipe(0, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, total, err := DecodeRecipe(raw, 0)
	if err != nil || total != 0 || len(got) != 0 {
		t.Fatalf("empty round-trip: %v total=%d len=%d", err, total, len(got))
	}
	// Multi-chunk round-trip.
	chunks := []ChunkDesc{
		{Digest: sha256.Sum256([]byte("a")), Size: 1024},
		{Digest: sha256.Sum256([]byte("b")), Size: 2048},
	}
	raw, err = EncodeRecipe(3072, chunks)
	if err != nil {
		t.Fatal(err)
	}
	got, total, err = DecodeRecipe(raw, 3072)
	if err != nil || total != 3072 || !slices.Equal(got, chunks) {
		t.Fatalf("round-trip mismatch: %v total=%d got=%v", err, total, got)
	}
	// Reject bad magic, version, size mismatch, truncated entry, zero-size chunk,
	// oversized chunk, overflow total.
	cases := []struct {
		name string
		buf  []byte
		want int64
	}{
		{"too short", raw[:4], 3072},
		{"bad magic", append([]byte("XXXX"), raw[4:]...), 3072},
		{"bad version", func() []byte {
			b := slices.Clone(raw)
			binary.BigEndian.PutUint32(b[4:8], 99)
			return b
		}(), 3072},
		{"want total mismatch", raw, 3073},
		{"truncated entry", raw[:len(raw)-1], -1},
		{"zero chunk", func() []byte {
			b := slices.Clone(raw)
			binary.BigEndian.PutUint32(b[RecipeHeaderSize+32:], 0)
			return b
		}(), -1},
		{"oversized chunk", func() []byte {
			b := slices.Clone(raw)
			binary.BigEndian.PutUint32(b[RecipeHeaderSize+32:], RecipeMaxChunkSize+1)
			return b
		}(), -1},
		{"overflow total", func() []byte {
			b := make([]byte, RecipeHeaderSize)
			copy(b, RecipeMagic)
			binary.BigEndian.PutUint32(b[4:8], RecipeVersion)
			binary.BigEndian.PutUint64(b[8:16], math.MaxInt64+1)
			return b
		}(), -1},
	}
	for _, tc := range cases {
		if _, _, err := DecodeRecipe(tc.buf, tc.want); !errors.Is(err, ErrBadRecipe) {
			t.Errorf("%s: err = %v, want ErrBadRecipe", tc.name, err)
		}
	}
}

func FuzzDecodeRecipe(f *testing.F) {
	raw, _ := EncodeRecipe(0, nil)
	f.Add(raw)
	raw2, _ := EncodeRecipe(1024, []ChunkDesc{{Digest: sha256.Sum256([]byte("x")), Size: 1024}})
	f.Add(raw2)
	f.Add([]byte("RHM1"))
	f.Fuzz(func(t *testing.T, data []byte) {
		chunks, total, err := DecodeRecipe(data, -1)
		if err != nil {
			return
		}
		var sum int64
		for _, c := range chunks {
			if c.Size == 0 || c.Size > RecipeMaxChunkSize {
				t.Fatalf("accepted invalid chunk size %d", c.Size)
			}
			sum += int64(c.Size)
		}
		if sum != total {
			t.Fatalf("sum %d != total %d", sum, total)
		}
		re, err := EncodeRecipe(total, chunks)
		if err != nil {
			t.Fatalf("EncodeRecipe rejected decoded recipe: %v", err)
		}
		if !bytes.Equal(re, data) {
			t.Fatalf("canonical re-encode mismatch")
		}
	})
}
