//go:build unix

package tart

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Aero123421/runherd/internal/private"
)

// What `tart pull` prints, one line each.
var (
	pullSize = regexp.MustCompile(`^pulling disk \(([0-9.,]+)[\s\p{Z}]*([KMGT]?B) compressed\)`)
	percent  = regexp.MustCompile(`^[0-9]{1,3}%$`)
)

// fetch makes sure that Tart has the current version of a registry image.
//
// Most commands of Tart begin with deleting the unfinished downloads in its home.
// Downloads go on where they stopped only because they have a home of their own. It
// shares the finished images with the other one and has links to the VMs there, as
// Tart deletes the parts of images that no VM in its home is made of.
func (i *images) fetch(ctx context.Context, build, source string) error {
	if err := validateSource(source); err != nil {
		return err
	}
	b := i.b
	if have := b.sources(); !slices.Contains(have, source) {
		if err := b.writeSources(append(have, source)); err != nil {
			return err
		}
	}
	if err := b.linkVMs(); err != nil {
		return err
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	cmd := b.command(ctx, b.pullHome(), "pull", "--", source)
	// After an interrupt, Tart would throw away what it has.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	lines := make(chan string)
	cmd.Stdout = &lineWriter{to: lines}
	cmd.Stderr = cmd.Stdout
	i.report(build, "fetching", "asking for "+source)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	heard := time.Now()
	var output tail
	var size string
	for {
		select {
		case line := <-lines:
			heard = time.Now()
			if percent.MatchString(line) {
				i.report(build, "fetching", fmt.Sprintf("downloading %s: %s%s", source, line, size))
				continue
			}
			fmt.Fprintln(&output, line)
			if m := pullSize.FindStringSubmatch(line); m != nil {
				size = " of " + m[1] + " " + m[2]
				i.report(build, "fetching", fmt.Sprintf("downloading %s:%s", source, strings.TrimPrefix(size, " of")))
				// The disk in it is about twice as large. Part of it may be here.
				parsed, err := size64(m[1], m[2])
				if err != nil {
					stop(fmt.Errorf("could not parse download size %q %q: %w", m[1], m[2], err))
					continue
				}
				need, err := downloadNeed(parsed, usedSpace(filepath.Join(b.pullHome(), "tmp")), workSpace)
				if err != nil {
					stop(fmt.Errorf("download size %q %q exceeds limit: %w", m[1], m[2], err))
					continue
				}
				if err := b.space(need); err != nil {
					stop(err)
				}
			}
		case <-tick.C:
			if err := b.space(0); err != nil {
				stop(err)
			}
			if time.Since(heard) > 2*time.Hour {
				stop(errors.New("nothing has arrived for two hours"))
			}
		case err := <-done:
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			if err != nil && len(output.b) > 0 {
				err = explain(string(output.b))
			}
			return err
		}
	}
}

// linkVMs shows the VMs of today in the home for downloads.
func (b *Backend) linkVMs() error {
	links := filepath.Join(b.pullHome(), "vms")
	all, err := b.vms("")
	if err != nil {
		return err
	}
	err = errors.Join(os.RemoveAll(links), os.Mkdir(links, 0o700))
	for _, name := range all {
		if !validVMName(name) {
			err = errors.Join(err, fmt.Errorf("invalid VM name %q", name))
			continue
		}
		target := filepath.Join(links, name)
		if werr := withinDir(links, target); werr != nil {
			err = errors.Join(err, werr)
			continue
		}
		err = errors.Join(err, os.Symlink(filepath.Join("..", "..", "tart", "vms", name), target))
	}
	return err
}

func downloadNeed(parsed, used, work int64) (int64, error) {
	if parsed < 0 || used < 0 || work < 0 {
		return 0, errors.New("negative size")
	}
	if parsed > math.MaxInt64/2 {
		return 0, errors.New("size exceeds limit")
	}
	rem := max(2*parsed-used, 0)
	if rem > math.MaxInt64-work {
		return 0, errors.New("required space exceeds limit")
	}
	return rem + work, nil
}

// usedSpace is what the files in a directory take up on the disk.
func usedSpace(dir string) int64 {
	var sum int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				if a := allocated(info); a > 0 {
					if a > math.MaxInt64-sum {
						sum = math.MaxInt64
					} else {
						sum += a
					}
				}
			}
		}
		return nil // what cannot be read does not count
	})
	return sum
}

// size64 reads sizes such as 24.9 GB, 812,3 MB, or 1,234.5 GB.
func size64(number, unit string) (int64, error) {
	s := strings.TrimSpace(number)
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	lastComma := strings.LastIndexByte(s, ',')
	lastDot := strings.LastIndexByte(s, '.')
	switch {
	case lastComma >= 0 && lastDot >= 0:
		if lastComma > lastDot {
			s = strings.ReplaceAll(s, ".", "")
			s = strings.Replace(s, ",", ".", 1)
		} else {
			s = strings.ReplaceAll(s, ",", "")
		}
	case lastComma >= 0:
		if strings.Count(s, ",") > 1 || len(s)-lastComma-1 == 3 {
			s = strings.ReplaceAll(s, ",", "")
		} else {
			s = strings.Replace(s, ",", ".", 1)
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return 0, fmt.Errorf("invalid size %q", number)
	}
	var mult float64
	switch unit {
	case "B":
		mult = 1
	case "KB":
		mult = 1e3
	case "MB":
		mult = 1e6
	case "GB":
		mult = 1e9
	case "TB":
		mult = 1e12
	default:
		return 0, fmt.Errorf("unknown unit %q", unit)
	}
	total := n * mult
	if math.IsNaN(total) || math.IsInf(total, 0) || total >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("size %q %q overflows", number, unit)
	}
	return int64(total), nil
}

// lineWriter sends every line that is written to it.
type lineWriter struct {
	to   chan<- string
	rest []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.rest = append(w.rest, p...)
	for {
		line, rest, found := bytes.Cut(w.rest, []byte("\n"))
		if !found {
			break
		}
		w.rest = rest
		w.to <- strings.TrimSpace(string(line))
	}
	if len(w.rest) > 4096 {
		w.rest = nil // not something we wait for
	}
	return len(p), nil
}

// reference completes the name of a registry image the way Tart does.
func reference(source string) string {
	if source == "" {
		return ""
	}
	if strings.ContainsAny(source[strings.LastIndex(source, "/")+1:], ":@") {
		return source
	}
	return source + ":latest"
}

// sources lists the registry images that Tart has, or has begun to download.
func (b *Backend) sources() []string {
	data, _ := os.ReadFile(b.path("sources"))
	return strings.Fields(string(data))
}

func (b *Backend) writeSources(s []string) error {
	return private.Write(b.path("sources"), []byte(strings.Join(s, "\n")+"\n"))
}

// dropSources deletes the registry images that no image is made from any more.
func (b *Backend) dropSources(ctx context.Context, wanted map[string]bool) error {
	return b.dropSourcesIf(ctx, wanted, nil)
}

func (b *Backend) dropSourcesIf(ctx context.Context, wanted map[string]bool, unchanged func() bool) error {
	data, err := os.ReadFile(b.path("sources"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	have := strings.Fields(string(data))
	keep := slices.DeleteFunc(slices.Clone(have), func(s string) bool { return !wanted[s] })
	if len(keep) == len(have) {
		return nil
	}
	var deleted []string
	aborted := false
	for _, s := range have {
		if wanted[s] {
			continue
		}
		if unchanged != nil && !unchanged() {
			aborted = true
			break
		}
		if err := validateSource(s); err != nil {
			return err
		}
		if _, err := b.tart(ctx, "delete", "--", s); err != nil && !strings.Contains(err.Error(), "does not exist") {
			return err
		}
		deleted = append(deleted, s)
	}
	if aborted || (unchanged != nil && !unchanged()) {
		if len(deleted) == 0 {
			return nil
		}
		remaining := slices.DeleteFunc(slices.Clone(have), func(s string) bool { return slices.Contains(deleted, s) })
		return b.writeSources(remaining)
	}
	// Nothing tells which image an unfinished download belongs to.
	if err := os.RemoveAll(filepath.Join(b.pullHome(), "tmp")); err != nil {
		return err
	}
	return b.writeSources(keep)
}
