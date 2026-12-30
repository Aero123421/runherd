package disk

import "testing"

// walk reads an image like Convert does, but only the beginning if there is
// much in it.
func walk(t *testing.T, img image) {
	size := img.info().Size
	if size < 0 || size > maxSize || size%sector != 0 {
		t.Fatalf("a disk of %d bytes", size)
	}
	buf := make([]byte, 128<<10)
	off := int64(0)
	for range 100 {
		end := min(off+searchSize, size)
		from, to, err := img.data(off, end)
		if err != nil {
			return
		}
		if from < off || to < from || to > end || from == to && to != end {
			t.Fatalf("data from %d to %d, between %d and %d", from, to, off, end)
		}
		if img.read(buf[:min(to-from, int64(len(buf)))], from) != nil {
			return
		}
		off = to
	}
}

func FuzzQCOW2(f *testing.F) {
	file, _ := smallQCOW2(f)
	f.Add(file)
	f.Fuzz(func(t *testing.T, file []byte) {
		if img, err := openQCOW2(inMemory(file)); err == nil {
			walk(t, img)
		}
	})
}

// FuzzVHDX changes the parts that matter and makes the checksums right.
func FuzzVHDX(f *testing.F) {
	v := smallVHDX(f)
	f.Add(v.header, v.regions, v.items, v.values, v.bat)
	f.Fuzz(func(t *testing.T, header, regions, items, values, bat []byte) {
		if img, err := openVHDX(vhdxParts{header, regions, items, values, bat}.file()); err == nil {
			walk(t, img)
		}
	})
}
