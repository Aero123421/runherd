// Package iso writes small CD images: the media that VMs are born with. Every
// guest system can read them without a driver.
package iso

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// File is one file of an image.
type File struct {
	Name string // no directories, at most 60 BMP characters
	Size int64
	Open func() (io.ReadCloser, error)
}

// Bytes is a file with the given content.
func Bytes(name string, data []byte) File {
	return File{Name: name, Size: int64(len(data)), Open: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }}
}

// Copy is a file with the content of the one at path.
func Copy(name, path string) (File, error) {
	st, err := os.Stat(path)
	if err != nil {
		return File{}, err
	}
	return File{Name: name, Size: st.Size(), Open: func() (io.ReadCloser, error) { return os.Open(path) }}, nil
}

const sector = 2048

// Positions of the fixed parts, in sectors.
const (
	primaryAt = 16 + iota
	jolietAt
	endAt
	primaryTableL
	primaryTableM
	jolietTableL
	jolietTableM
	primaryRoot
)

// Write creates an image with the label at path. The names survive in the Joliet
// part, which Linux, macOS and Windows all prefer to the plain ISO 9660 part.
func Write(path, label string, files ...File) (err error) {
	files, err = validateFiles(files)
	if err != nil {
		return err
	}
	if !validText(label, 16, "") {
		return errors.New("the label of a CD image needs 1 to 16 characters")
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if e := out.Close(); err == nil {
			err = e
		}
		if err != nil {
			os.Remove(path)
		}
	}()
	return write(out, label, files, time.Now().UTC())
}

// validText reports whether s holds 1..maxUnits valid UCS-2 (BMP) characters
// without control characters or any rune in reject.
func validText(s string, maxUnits int, reject string) bool {
	if s == "" || !utf8.ValidString(s) {
		return false
	}
	units := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r > 0xffff || (r >= 0xd800 && r <= 0xdfff) {
			return false
		}
		if reject != "" && strings.ContainsRune(reject, r) {
			return false
		}
		units++
		if units > maxUnits {
			return false
		}
	}
	return true
}

func validateFiles(files []File) ([]File, error) {
	files = slices.Clone(files)
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		if !validText(f.Name, 60, `*/:;?\`) || f.Name == "." || f.Name == ".." {
			return nil, fmt.Errorf("a CD image cannot hold the file name %q", f.Name)
		}
		key := strings.ToLower(f.Name)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("a CD image cannot hold the file name %q", f.Name)
		}
		seen[key] = struct{}{}
		if f.Size < 0 || f.Size > math.MaxUint32 {
			return nil, fmt.Errorf("%s is too large for a CD image", f.Name)
		}
		if f.Open == nil {
			return nil, fmt.Errorf("%s has no reader", f.Name)
		}
	}
	slices.SortFunc(files, func(a, b File) int { return slices.Compare(utf16.Encode([]rune(a.Name)), utf16.Encode([]rune(b.Name))) })
	return files, nil
}

func layout(files []File, now time.Time) (at []uint32, jolietRoot, total uint32, err error) {
	at = make([]uint32, len(files))
	proot := directory(0, files, at, now, plainName)
	jroot := directory(0, files, at, now, jolietName)
	if uint64(len(proot)) > math.MaxUint32 || uint64(len(jroot)) > math.MaxUint32 {
		return nil, 0, 0, errors.New("a CD image directory is too large")
	}
	next := uint64(primaryRoot) + uint64(sectors(len(proot)))
	if next > math.MaxUint32 {
		return nil, 0, 0, errors.New("the CD image is too large")
	}
	jolietRoot = uint32(next)
	next += uint64(sectors(len(jroot)))
	for i, f := range files {
		if next > math.MaxUint32 {
			return nil, 0, 0, errors.New("the CD image is too large")
		}
		at[i] = uint32(next)
		count := (uint64(f.Size) + sector - 1) / sector
		if count > math.MaxUint32-next {
			return nil, 0, 0, errors.New("the CD image is too large")
		}
		next += count
	}
	if next > math.MaxUint32 {
		return nil, 0, 0, errors.New("the CD image is too large")
	}
	return at, jolietRoot, uint32(next), nil
}

func write(out io.Writer, label string, files []File, now time.Time) error {
	// Directories first, to know where the files begin. Their size does not
	// depend on the positions in them.
	at, jolietRoot, next, err := layout(files, now)
	if err != nil {
		return err
	}

	w := bufio.NewWriterSize(out, 1<<20)
	pad := func(b []byte) { // to full sectors
		w.Write(b)
		w.Write(make([]byte, (sector-len(b)%sector)%sector))
	}
	pad(make([]byte, 16*sector))
	proot := directory(primaryRoot, files, at, now, plainName)
	jroot := directory(jolietRoot, files, at, now, jolietName)
	pad(descriptor(1, label, next, primaryTableL, primaryTableM, primaryRoot, len(proot), now))
	pad(descriptor(2, label, next, jolietTableL, jolietTableM, jolietRoot, len(jroot), now))
	pad(append([]byte{255}, "CD001\x01"...))
	pad(pathTable(binary.LittleEndian, primaryRoot))
	pad(pathTable(binary.BigEndian, primaryRoot))
	pad(pathTable(binary.LittleEndian, jolietRoot))
	pad(pathTable(binary.BigEndian, jolietRoot))
	pad(proot)
	pad(jroot)
	for _, f := range files {
		r, err := f.Open()
		if err != nil {
			return err
		}
		n, err := io.Copy(w, io.LimitReader(r, f.Size))
		if closeErr := r.Close(); err == nil {
			err = closeErr
		}
		if err == nil && n != f.Size {
			err = fmt.Errorf("%s has changed its size", f.Name)
		}
		if err != nil {
			return err
		}
		w.Write(make([]byte, (sector-n%sector)%sector))
	}
	return w.Flush() // it remembers earlier errors
}

func sectors(n int) uint32 { return uint32((n + sector - 1) / sector) }

// both encodes a number twice, as ISO 9660 wants it.
func both32(n uint32) []byte {
	return binary.BigEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, n), n)
}

func both16(n uint16) []byte {
	return binary.BigEndian.AppendUint16(binary.LittleEndian.AppendUint16(nil, n), n)
}

func pathTable(o binary.ByteOrder, root uint32) []byte {
	b := make([]byte, 10)
	b[0] = 1 // length of the name of the root, which is a zero byte
	o.PutUint32(b[2:], root)
	o.PutUint16(b[6:], 1)
	return b
}

// record is one directory entry.
func record(name []byte, at, size uint32, dir bool, now time.Time) []byte {
	n := 33 + len(name)
	n += n % 2
	b := make([]byte, n)
	b[0] = byte(n)
	copy(b[2:], both32(at))
	copy(b[10:], both32(size))
	copy(b[18:], []byte{byte(now.Year() - 1900), byte(now.Month()), byte(now.Day()), byte(now.Hour()), byte(now.Minute()), byte(now.Second()), 0})
	if dir {
		b[25] = 2
	}
	copy(b[28:], both16(1))
	b[32] = byte(len(name))
	copy(b[33:], name)
	return b
}

// directory is the root directory. Entries do not cross sectors.
func directory(self uint32, files []File, at []uint32, now time.Time, name func(int, string) []byte) []byte {
	var records [][]byte
	for i, f := range files {
		records = append(records, record(name(i, f.Name), at[i], uint32(f.Size), false, now))
	}
	size := 2 * len(record([]byte{0}, 0, 0, true, now))
	for _, r := range records {
		if size%sector+len(r) > sector {
			size += sector - size%sector
		}
		size += len(r)
	}
	size = int(sectors(size)) * sector
	b := append(record([]byte{0}, self, uint32(size), true, now), record([]byte{1}, self, uint32(size), true, now)...)
	for _, r := range records {
		if len(b)%sector+len(r) > sector {
			b = append(b, make([]byte, sector-len(b)%sector)...)
		}
		b = append(b, r...)
	}
	return append(b, make([]byte, size-len(b))...)
}

// plainName only has to be valid, unique and in order.
func plainName(i int, _ string) []byte { return fmt.Appendf(nil, "FILE%04d.;1", i) }

func jolietName(_ int, name string) []byte { return ucs2(name + ";1") }

func ucs2(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = binary.BigEndian.AppendUint16(b, u)
	}
	return b
}

// descriptor is the primary (1) or the Joliet (2) volume descriptor.
func descriptor(kind byte, label string, total, tableL, tableM, root uint32, rootSize int, now time.Time) []byte {
	b := make([]byte, sector)
	text := func(from, to int, s string) {
		if kind == 2 {
			for i := from; i+1 < to; i += 2 {
				b[i+1] = ' '
			}
			copy(b[from:to], ucs2(s))
			return
		}
		copy(b[from:to], bytes.Repeat([]byte{' '}, to-from))
		// Preserve ASCII verbatim (including lowercase "cidata" required by
		// LABEL=cidata in images/linux/user-data); replace non-ASCII runes.
		p := make([]byte, 0, len(s))
		for _, r := range s {
			if r > 0x7f {
				p = append(p, '_')
			} else {
				p = append(p, byte(r))
			}
		}
		copy(b[from:to], p)
	}
	b[0] = kind
	copy(b[1:], "CD001\x01")
	text(8, 40, "")
	text(40, 72, label)
	copy(b[80:], both32(total))
	if kind == 2 {
		copy(b[88:], "%/E") // UCS-2 level 3
	}
	copy(b[120:], both16(1))
	copy(b[124:], both16(1))
	copy(b[128:], both16(sector))
	copy(b[132:], both32(10))
	binary.LittleEndian.PutUint32(b[140:], tableL)
	binary.BigEndian.PutUint32(b[148:], tableM)
	copy(b[156:], record([]byte{0}, root, uint32(rootSize), true, now))
	text(190, 813, "")
	date := now.Format("20060102150405") + "00\x00"
	copy(b[813:], date)
	copy(b[830:], date)
	copy(b[847:], "0000000000000000\x00")
	copy(b[864:], "0000000000000000\x00")
	b[881] = 1
	return b
}
