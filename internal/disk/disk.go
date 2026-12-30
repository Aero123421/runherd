// Package disk reads and writes the image formats of the hypervisors.
package disk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Format is a disk image format.
type Format string

// Formats. Images are kept and copied as QCOW2, except Windows images, which
// are VHDX.
const (
	Raw   Format = "raw"
	QCOW2 Format = "qcow2" // QEMU
	VHDX  Format = "vhdx"  // Hyper-V, dynamic
)

// Info describes an image file.
type Info struct {
	Format  Format
	Size    int64 // of the disk that a VM sees, in bytes
	Backing string
}

// Stat finds out what an image file is. Everything unknown is Raw.
func Stat(path string) (Info, error) {
	out, err := run(context.Background(), "info", "-U", "--output=json", path)
	if err != nil {
		return Info{}, err
	}
	var i struct {
		Format  Format `json:"format"`
		Size    int64  `json:"virtual-size"`
		Backing string `json:"backing-filename"`
	}
	err = json.Unmarshal(out, &i)
	return Info{Format: i.Format, Size: i.Size, Backing: i.Backing}, err
}

// Convert copies the disk in the file src to a new file dst. Areas of zeros take
// up no space, nothing is compressed, and dst depends on no other file. On
// failure dst is removed.
func Convert(ctx context.Context, dst string, format Format, src string) error {
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("%s exists already", dst)
	}
	_, err := run(ctx, "convert", "-O", string(format), src, dst)
	if err != nil {
		os.Remove(dst)
	}
	return err
}

// CreateOverlay makes a QCOW2 file at path that starts with the content of the
// QCOW2 file backing and keeps all changes to itself. size is that of the new
// disk and must not be smaller than the old one's.
func CreateOverlay(path, backing string, size int64) error {
	_, err := run(context.Background(), "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", backing, path, strconv.FormatInt(size, 10))
	return err
}

// Grow makes the disk in a file that no VM uses larger. The new part is zero.
func Grow(path string, size int64) error {
	i, err := Stat(path)
	if err != nil {
		return err
	}
	if size < i.Size {
		return errors.New("a disk cannot shrink")
	}
	_, err = run(context.Background(), "resize", "-q", "-f", string(i.Format), path, strconv.FormatInt(size, 10))
	return err
}

func run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "qemu-img", args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("qemu-img %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
