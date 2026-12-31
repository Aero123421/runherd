//go:build unix

package tart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/images/macos"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

// images looks after what VMs boot from. It prepares macOS images itself, one at a
// time: each takes a download of 25 GB or more and one of the two macOS VMs that
// this Mac may run. Preparing one again after a crash is slow but harmless, so all
// that lasts are the finished image and the download.
type images struct {
	b       *Backend
	wake    chan struct{}
	changed chan struct{}
	settle  time.Duration // until the server knows that there is room for one guest less
	pause   time.Duration // after the first failure

	mu       sync.Mutex
	known    bool            // whether the server has said what it wants
	want     []api.ImageSpec // with macOS
	files    []string        // names of the other ones
	progress map[string]*progress
	building string // ID of the build in the works
	cancel   context.CancelFunc
	reserved api.Resources // for the VM of the build in the works, one of two with macOS
	reported time.Time
}

// progress is how far a build is that is not ready.
type progress struct {
	phase, message string
	pause          time.Duration // after a failure
	retry          time.Time
}

func newImages(b *Backend) *images {
	return &images{
		b: b, wake: make(chan struct{}, 1), changed: make(chan struct{}, 1),
		settle: time.Minute, pause: time.Minute, progress: map[string]*progress{},
	}
}

func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// Want implements vm.Images. The images that are files belong to somebody else.
func (i *images) Want(s api.AgentSettings) {
	var macOS, others []api.ImageSpec
	var files []string
	for _, spec := range s.Images {
		if spec.Platform.OS != api.MacOS {
			others, files = append(others, spec), append(files, spec.Name)
		} else if spec.Build != nil {
			macOS = append(macOS, spec)
		}
	}
	s.Images = others
	i.b.o.Images.Want(s)

	i.mu.Lock()
	defer i.mu.Unlock()
	i.known, i.want, i.files = true, macOS, files
	wanted := func(build string) bool {
		return slices.ContainsFunc(macOS, func(s api.ImageSpec) bool { return s.Build.ID == build })
	}
	for build := range i.progress {
		if !wanted(build) {
			delete(i.progress, build)
		}
	}
	if i.cancel != nil && !wanted(i.building) {
		i.cancel()
	}
	poke(i.wake)
}

// States implements vm.Images. A macOS image counts as ready while an older build
// of it can be used.
func (i *images) States() []api.ImageState {
	states := slices.Clone(i.b.o.Images.States())
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, spec := range i.want {
		s := api.ImageState{Name: spec.Name, Phase: "missing"}
		p := i.progress[spec.Build.ID]
		name, current := i.find(spec.Name, spec.Build.ID)
		switch {
		case current:
			s.Phase = "ready"
		case name != "":
			s.Phase = "ready"
			if p != nil {
				s.Message = "the image before is in use; " + p.message
			}
		case p != nil:
			s.Phase, s.Message = p.phase, p.message
		}
		states = append(states, s)
	}
	return states
}

// find returns the VM of a macOS image: the build with this ID, or else the newest
// one there is.
func (i *images) find(image, build string) (name string, current bool) {
	name = imageName(macosPrefix, image, build)
	if i.b.exists(name) {
		return name, true
	}
	name = ""
	var newest time.Time
	all, _ := i.b.vms(imageName(macosPrefix, image, ""))
	for _, v := range all {
		if st, err := os.Stat(filepath.Join(i.b.vmDir(v), "config.json")); err == nil && st.ModTime().After(newest) {
			name, newest = v, st.ModTime()
		}
	}
	return name, false
}

// ready returns the VM to clone for a guest with a macOS image.
func (i *images) ready(image string) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	var build string
	for _, spec := range i.want {
		if spec.Name == image {
			build = spec.Build.ID
		}
	}
	name, _ := i.find(image, build)
	if name == "" {
		return "", fmt.Errorf("the image %s is not ready on this Mac", image)
	}
	return name, nil
}

// guestLimit is how many guests with macOS may run.
func (i *images) guestLimit() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.reserved != (api.Resources{}) {
		return maxMacOS - 1
	}
	return maxMacOS
}

func (i *images) run(ctx context.Context, room func() api.Resources) error {
	i.b.tidy(ctx)
	for ctx.Err() == nil {
		i.clean(ctx)
		spec, wait := i.next(time.Now())
		if spec != nil {
			i.attempt(ctx, *spec, room())
			continue
		}
		select {
		case <-ctx.Done():
		case <-i.wake:
		case <-time.After(wait):
		}
	}
	return nil
}

// next returns the first image to prepare now, or else how long to wait.
func (i *images) next(now time.Time) (*api.ImageSpec, time.Duration) {
	i.mu.Lock()
	defer i.mu.Unlock()
	wait := time.Hour
	for _, spec := range i.want {
		if _, current := i.find(spec.Name, spec.Build.ID); current {
			continue
		}
		p := i.progress[spec.Build.ID]
		if p == nil || !p.retry.After(now) {
			return &spec, 0
		}
		wait = min(wait, p.retry.Sub(now))
	}
	return nil, wait
}

func (i *images) attempt(ctx context.Context, spec api.ImageSpec, room api.Resources) {
	id, log := spec.Build.ID, i.b.o.Log.With("image", spec.Name, "build", spec.Build.ID)
	if _, err := i.b.check(ctx); err != nil {
		i.fail(id, err, false) // somebody has to do something on this Mac
		return
	}
	log.Info("preparing a macOS image", "source", spec.Build.Source)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	i.mu.Lock()
	i.building, i.cancel = id, cancel
	i.mu.Unlock()

	err := i.prepare(ctx, spec, room)

	i.mu.Lock()
	i.building, i.cancel, i.reserved = "", nil, api.Resources{}
	if err == nil {
		delete(i.progress, id)
	}
	i.mu.Unlock()
	switch {
	case err == nil:
		log.Info("the macOS image is ready")
	case ctx.Err() == nil:
		log.Warn("could not prepare a macOS image", "error", err)
		i.fail(id, err, true)
	}
	poke(i.changed)
}

// fail reports why there is no image. The pause before the next attempt can grow
// with every failure, up to an hour.
func (i *images) fail(build string, err error, grow bool) {
	i.report(build, "failed", err.Error())
	i.mu.Lock()
	defer i.mu.Unlock()
	p := i.progress[build]
	if p == nil {
		return // nobody wants it any more
	}
	if grow {
		p.pause = min(2*p.pause, time.Hour)
	}
	p.pause = max(p.pause, i.pause)
	p.retry = time.Now().Add(p.pause)
}

// report says how far a build is. Percentages change often and are not worth a
// request to the server each time.
func (i *images) report(build, phase, message string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	p := i.progress[build]
	if p == nil {
		p = &progress{}
		i.progress[build] = p
	}
	if p.phase != phase || time.Since(i.reported) > 10*time.Second {
		i.reported = time.Now()
		poke(i.changed)
	}
	p.phase, p.message = phase, message
}

func (i *images) prepare(ctx context.Context, spec api.ImageSpec, room api.Resources) error {
	size, err := builderSize(room)
	if err != nil {
		return err
	}
	source := reference(spec.Build.Source)
	if err := i.fetch(ctx, spec.Build.ID, source); err != nil {
		return fmt.Errorf("could not download %s: %w", source, err)
	}
	if err := i.reserve(ctx, spec.Build.ID, size); err != nil {
		return err
	}
	i.report(spec.Build.ID, "building", "starting a VM from "+source)
	return i.build(ctx, spec, source, size)
}

// workSpace is what has to be free on the disk while an image is prepared.
const workSpace = 20e9

func (i *images) build(ctx context.Context, spec api.ImageSpec, source string, size api.Resources) (err error) {
	const name = workPrefix + "macos"
	b := i.b
	if err := errors.Join(b.space(workSpace), b.remove(ctx, name)); err != nil {
		return err
	}
	defer func() {
		if err := b.remove(context.WithoutCancel(ctx), name); err != nil {
			b.o.Log.Warn("could not remove an unfinished image", "error", err)
		}
	}()
	ctx, cancel := context.WithTimeoutCause(ctx, 4*time.Hour, errors.New("it took more than four hours"))
	defer cancel()
	defer func() {
		if cause := context.Cause(ctx); err != nil && cause != nil {
			err = cause
		}
	}()
	if _, err := b.tart(ctx, "clone", source, name); err != nil {
		return err
	}
	if err := b.configure(ctx, name, size); err != nil {
		return err
	}
	m, err := b.boot(ctx, name)
	if err != nil {
		return err
	}
	if err := i.provision(ctx, name, m, spec); err != nil {
		return err
	}
	_, err = b.tart(ctx, "rename", name, imageName(macosPrefix, spec.Name, spec.Build.ID))
	return err
}

// builderSize is the VM in which an image is prepared. Its disk is as large as the
// default for macOS guests, so that those need not make it larger when they start.
func builderSize(room api.Resources) (api.Resources, error) {
	if room.CPU < 2 || room.MemoryMiB < 4<<10 { // macOS does not start with less
		return api.Resources{}, fmt.Errorf("it takes a VM with at least 2 CPUs and 4GiB of memory, but on this Mac VMs may only use %d and %s (see limits in agent.yaml)",
			room.CPU, config.Bytes(room.MemoryMiB)*config.MiB)
	}
	return api.Resources{CPU: min(4, room.CPU), MemoryMiB: min(8<<10, room.MemoryMiB), DiskGiB: 100}, nil
}

// reserve waits until one of the two macOS VMs is free. The server hears first
// that there is room for one guest less, so that it does not start one meanwhile.
func (i *images) reserve(ctx context.Context, build string, size api.Resources) error {
	i.mu.Lock()
	i.reserved = size
	i.mu.Unlock()
	i.report(build, "building", "waiting for room for a macOS VM")
	poke(i.changed)
	// Without a finished image there are no guests that could be on their way.
	finished, _ := i.b.vms(macosPrefix)
	told := time.Now()
	for i.b.macOSGuests() >= maxMacOS || len(finished) > 0 && time.Since(told) < i.settle {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(5*time.Second, i.settle)):
		}
	}
	return nil
}

// macOSGuests counts the guests with macOS, also those that start or end.
func (b *Backend) macOSGuests() int {
	var n int
	all, _ := b.vms(guestPrefix)
	for _, name := range all {
		data, err := os.ReadFile(filepath.Join(b.vmDir(name), "config.json"))
		var is struct{ OS string }
		if err == nil && json.Unmarshal(data, &is) == nil && is.OS != "linux" {
			n++
		}
	}
	return n
}

// provision runs the scripts that turn a plain VM into an image, and switches it
// off.
func (i *images) provision(ctx context.Context, name string, m *machine, spec api.ImageSpec) error {
	b, id := i.b, spec.Build.ID
	if err := b.answers(ctx, name, m); err != nil {
		return err
	}
	path := filepath.Join(b.path("logs"), url.PathEscape(spec.Name)+".log")
	log, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	out := &capped{w: log, left: 16 << 20}
	for _, s := range []struct{ name, text string }{
		{"Runherd's setup script", macos.Provision},
		{"the provision script of the image", spec.Build.Provision},
	} {
		if s.text == "" {
			continue
		}
		i.report(id, "building", "running "+s.name)
		if err := b.script(ctx, name, s.text, spec.Build.Proxy, out); err != nil {
			return fmt.Errorf("%s failed, and %s has all of its output: %w", s.name, path, err)
		}
	}
	i.report(id, "building", "shutting down the VM")
	// The guest may end before it can answer. What counts is that the VM does.
	_, err = b.tart(ctx, "exec", name, "sudo", "-n", "shutdown", "-h", "now")
	select {
	case <-m.done:
		if m.err != nil {
			return m.failure()
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Minute):
		return errors.Join(errors.New("the guest does not shut down"), err)
	}
}

// answers waits until a guest takes commands.
func (b *Backend) answers(ctx context.Context, name string, m *machine) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	for {
		err := b.ask(ctx, name)
		if err == nil {
			return nil
		}
		select {
		case <-m.done:
			return m.failure()
		case <-ctx.Done():
			return fmt.Errorf("the guest takes no commands; its image has to log in a user automatically and to contain Tart's guest agent, as ghcr.io/cirruslabs/macos-tahoe-base does: %w", err)
		case <-time.After(time.Second):
		}
	}
}

func (b *Backend) ask(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := b.tart(ctx, "exec", name, "true")
	return err
}

// script runs a script as root in a guest. It becomes a file there, so that its
// first line can name any interpreter.
func (b *Backend) script(ctx context.Context, name, text string, proxy *api.Proxy, out io.Writer) error {
	args := []string{"exec", "-i", name, "sudo", "-n", "/usr/bin/env"}
	if proxy != nil {
		args = append(args, proxy.Environment()...)
	}
	cmd := b.command(ctx, b.home(), append(args, "/bin/sh", "-c", runInput(len(text)))...)
	cmd.Stdin = strings.NewReader(text)
	var end tail
	cmd.Stdout = io.MultiWriter(out, &end)
	cmd.Stderr = cmd.Stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, lastLines(string(end.b)))
	}
	return nil
}

// runInput is a shell command that runs the first n bytes of its input.
func runInput(n int) string {
	return fmt.Sprintf(`f=$(mktemp) && head -c %d >"$f" && chmod 700 "$f" && "$f" </dev/null; code=$?; rm -f "$f"; exit $code`, n)
}

// clean removes images and downloads that nobody wants any more. Guests do not
// need the image that they were cloned from.
func (i *images) clean(ctx context.Context) {
	b := i.b
	i.mu.Lock()
	known, files := i.known, i.files
	keep, sources := map[string]bool{}, map[string]bool{}
	for _, spec := range i.want {
		name, _ := i.find(spec.Name, spec.Build.ID)
		keep[name] = true
		sources[reference(spec.Build.Source)] = true
	}
	i.mu.Unlock()
	if !known || !b.bases.TryLock() { // a guest is being cloned; there is always a next time
		return
	}
	defer b.bases.Unlock()
	for _, image := range files {
		if path, release, err := b.o.Images.File(image); err == nil {
			release()
			keep[linuxName(image, path)] = true
			continue
		}
		all, _ := b.vms(imageName(linuxPrefix, image, ""))
		for _, name := range all {
			keep[name] = true
		}
	}
	macOS, err1 := b.vms(macosPrefix)
	linux, err2 := b.vms(linuxPrefix)
	err := errors.Join(err1, err2)
	for _, name := range append(macOS, linux...) {
		if !keep[name] {
			err = errors.Join(err, b.remove(ctx, name))
		}
	}
	if err = errors.Join(err, b.dropSources(ctx, sources)); err != nil && ctx.Err() == nil {
		b.o.Log.Warn("could not remove old images", "error", err)
	}
}

// space says what is missing for need more bytes. Some space always stays free.
func (b *Backend) space(need int64) error {
	disk, err := b.o.Space(b.o.Dir)
	if err != nil {
		return err
	}
	if missing := need + hostinfo.DiskReserve(disk.Total) - disk.Free; missing > 0 {
		return fmt.Errorf("%d GB more of free disk space are needed for %s", (missing+1e9-1)/1e9, b.o.Dir)
	}
	return nil
}

// capped drops what exceeds a limit: guests decide how much they print.
type capped struct {
	w    io.Writer
	left int
}

func (c *capped) Write(p []byte) (int, error) {
	n := min(len(p), c.left)
	c.left -= n
	if _, err := c.w.Write(p[:n]); err != nil {
		return 0, err
	}
	return len(p), nil
}

// tail keeps the end of what is written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	const most = 4096
	t.b = append(t.b, p...)
	t.b = append(t.b[:0], t.b[max(0, len(t.b)-most):]...)
	return len(p), nil
}
