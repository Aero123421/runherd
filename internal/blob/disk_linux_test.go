package blob

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPreallocate(t *testing.T) {
	dir := t.TempDir()
	total, free, err := space(dir)
	if err != nil || free <= 0 || free > total {
		t.Errorf("%d of %d bytes are free, %v", free, total, err)
	}
	f, err := os.Create(filepath.Join(dir, "file"))
	check(t, err)
	defer f.Close()
	done, err := preallocate(f, 0, mib)
	check(t, err)
	if !done {
		t.Skip("the file system here cannot do that")
	}
	info, err := f.Stat()
	check(t, err)
	if got := info.Sys().(*syscall.Stat_t).Blocks * 512; got < mib {
		t.Errorf("the file has %d bytes on the disk", got)
	}
}

func TestDeviceRotates(t *testing.T) {
	sys := t.TempDir()
	write := func(path, text string) {
		path = filepath.Join(sys, path)
		check(t, os.MkdirAll(filepath.Dir(path), 0o755))
		check(t, os.WriteFile(path, []byte(text), 0o644))
	}
	link := func(from, to string) {
		check(t, os.MkdirAll(filepath.Dir(filepath.Join(sys, from)), 0o755))
		check(t, os.Symlink(filepath.Join(sys, to), filepath.Join(sys, from)))
	}
	// Two HDDs, two SSDs and a virtual disk, with what is built of them.
	for _, d := range []struct{ dir, dev, rotational string }{
		{"devices/ata1/block/sda", "8:0", "1"},
		{"devices/ata2/block/sdb", "8:16", "1"},
		{"devices/pci/nvme0/nvme0n1", "259:0", "0"},
		{"devices/pci/nvme1/nvme1n1", "259:1", "0"},
		{"devices/pci/virtio3/block/vda", "254:0", "1"},
		{"devices/virtual/block/md0", "9:0", "0"},
		{"devices/virtual/block/md1", "9:1", "0"},
		{"devices/virtual/block/dm-0", "253:0", "0"},
		{"devices/virtual/block/dm-1", "253:1", "0"},
		{"devices/virtual/block/dm-2", "253:2", "0"},
	} {
		write(d.dir+"/dev", d.dev+"\n")
		write(d.dir+"/queue/rotational", d.rotational+"\n")
		link("dev/block/"+d.dev, d.dir)
	}
	for _, p := range []struct{ dir, dev string }{
		{"devices/ata1/block/sda/sda1", "8:1"},
		{"devices/ata2/block/sdb/sdb1", "8:17"},
		{"devices/pci/nvme0/nvme0n1/nvme0n1p2", "259:2"},
		{"devices/virtual/block/md0/md0p1", "259:9"},
	} {
		write(p.dir+"/dev", p.dev+"\n")
		write(p.dir+"/partition", "1\n")
		link("dev/block/"+p.dev, p.dir)
	}
	check(t, os.MkdirAll(filepath.Join(sys, "devices/ata1/block/sda/slaves"), 0o755)) // empty for real disks
	for _, m := range []struct{ of, member string }{
		{"md0", "devices/ata1/block/sda/sda1"},
		{"md0", "devices/ata2/block/sdb/sdb1"},
		{"md1", "devices/pci/nvme0/nvme0n1/nvme0n1p2"},
		{"md1", "devices/pci/nvme1/nvme1n1"},
		{"dm-0", "devices/virtual/block/md0"},
		{"dm-1", "devices/virtual/block/md1"},
		{"dm-2", "devices/pci/nvme1/nvme1n1"}, // a volume on an SSD and an HDD
		{"dm-2", "devices/ata2/block/sdb/sdb1"},
	} {
		link("devices/virtual/block/"+m.of+"/slaves/"+filepath.Base(m.member), m.member)
	}
	link("devices/pci/virtio3/driver", "bus/virtio/drivers/virtio_blk")
	link("devices/pci/virtio3/block/vda/device", "devices/pci/virtio3")

	for _, c := range []struct {
		what         string
		major, minor uint32
		want         bool
		unknown      bool
	}{
		{"an HDD", 8, 0, true, false},
		{"a partition of an HDD", 8, 1, true, false},
		{"an SSD", 259, 0, false, false},
		{"a partition of an SSD", 259, 2, false, false},
		{"a RAID of HDDs", 9, 0, true, false},
		{"a partition of a RAID of HDDs", 259, 9, true, false},
		{"a RAID of SSDs", 9, 1, false, false},
		{"a volume on a RAID of HDDs", 253, 0, true, false},
		{"a volume on a RAID of SSDs", 253, 1, false, false},
		{"a volume on both", 253, 2, true, false},
		{"a virtual disk", 254, 0, false, true},
		{"no disk", 1, 2, false, true},
	} {
		got, err := deviceRotates(sys, c.major, c.minor)
		if got != c.want || (err != nil) != c.unknown {
			t.Errorf("%s: %v, %v", c.what, got, err)
		}
	}
}
