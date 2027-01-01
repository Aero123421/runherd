//go:build unix

package tart

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/images/macos"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/private"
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
	wantGen  uint64          // incremented whenever Want updates i.want or i.files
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
	i.wantGen++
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
	if !validImage(image) {
		return "", false
	}
	if build != "" && validVersion(build) {
		name = imageName(macosPrefix, image, build)
		if i.b.exists(name) {
			return name, true
		}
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
	reserved := i.reserved != (api.Resources{})
	i.mu.Unlock()
	if reserved || (i.b != nil && i.b.macOSBuildSlotUsed()) {
		return maxMacOS - 1
	}
	return maxMacOS
}

func (i *images) run(ctx context.Context, room func() api.Resources) error {
	i.b.tidy(ctx)
	for ctx.Err() == nil {
		if removed, err := i.b.cleanStaleMacOSWork(ctx); err != nil {
			if ctx.Err() == nil {
				i.b.o.Log.Warn("could not remove leftover macOS build VM", "error", err)
			}
		} else if removed {
			poke(i.changed)
		}
		i.clean(ctx)
		spec, wait := i.next(time.Now())
		if spec != nil {
			if _, err := builderSize(room()); err != nil {
				i.postpone(spec.Build.ID, err)
				i.waitRoom(ctx)
				continue
			}
			if !i.attempt(ctx, *spec, room) {
				i.waitRoom(ctx)
			}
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

func (i *images) waitRoom(ctx context.Context) {
	wait := min(5*time.Second, max(i.settle, 10*time.Millisecond))
	select {
	case <-ctx.Done():
	case <-i.wake:
	case <-time.After(wait):
	}
}

type noRoomError struct{ err error }

func (e *noRoomError) Error() string { return e.err.Error() }
func (e *noRoomError) Unwrap() error { return e.err }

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

func (i *images) wantedLocked(build string) bool {
	return slices.ContainsFunc(i.want, func(s api.ImageSpec) bool { return s.Build.ID == build })
}

func (i *images) attempt(ctx context.Context, spec api.ImageSpec, room func() api.Resources) bool {
	id, log := spec.Build.ID, i.b.o.Log.With("image", spec.Name, "build", spec.Build.ID)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	i.mu.Lock()
	if !i.wantedLocked(id) {
		i.mu.Unlock()
		return true
	}
	i.building, i.cancel = id, cancel
	i.mu.Unlock()
	released := false
	release := func() bool {
		if released {
			return false
		}
		released = true
		releasedSlot := i.b.releaseMacOSBuild()
		i.mu.Lock()
		hadReserved := i.reserved != (api.Resources{})
		i.building, i.cancel, i.reserved = "", nil, api.Resources{}
		i.mu.Unlock()
		return releasedSlot || hadReserved
	}
	defer func() {
		if release() {
			poke(i.changed)
		}
	}()

	if _, err := i.b.check(ctx); err != nil {
		release()
		if ctx.Err() == nil {
			i.fail(id, err, false) // somebody has to do something on this Mac
			poke(i.changed)
		}
		return true
	}
	i.mu.Lock()
	stillWanted := i.wantedLocked(id)
	i.mu.Unlock()
	if !stillWanted || ctx.Err() != nil {
		return true
	}

	log.Info("preparing a macOS image", "source", spec.Build.Source)
	err := i.prepare(ctx, spec, room)
	releasedSlot := release()

	if err == nil {
		i.mu.Lock()
		delete(i.progress, id)
		i.mu.Unlock()
	}
	var nr *noRoomError
	ok := true
	switch {
	case err == nil:
		log.Info("the macOS image is ready")
	case ctx.Err() != nil:
	case errors.As(err, &nr):
		log.Info("postponing macOS image build until the Mac has room", "reason", nr.err)
		i.postpone(id, nr.err)
		ok = false
	default:
		log.Warn("could not prepare a macOS image", "error", err)
		i.fail(id, err, true)
	}
	if releasedSlot || ctx.Err() == nil {
		poke(i.changed)
	}
	return ok
}

// postpone records that a build is waiting for host resources without entering
// failure backoff.
func (i *images) postpone(build string, err error) {
	msg := "waiting for room: " + err.Error()
	i.mu.Lock()
	defer i.mu.Unlock()
	if !slices.ContainsFunc(i.want, func(s api.ImageSpec) bool { return s.Build.ID == build }) {
		return
	}
	p := i.progress[build]
	if p == nil {
		p = &progress{}
		i.progress[build] = p
	}
	if p.phase != "missing" || time.Since(i.reported) > 10*time.Second {
		i.reported = time.Now()
		poke(i.changed)
	}
	p.phase, p.message = "missing", msg
}

// fail reports why there is no image. The pause before the next attempt can grow
// with every failure, up to an hour.
func (i *images) fail(build string, err error, grow bool) {
	i.report(build, "failed", err.Error())
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.known && !i.wantedLocked(build) {
		return
	}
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
	if i.known && !i.wantedLocked(build) {
		return
	}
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

func (i *images) prepare(ctx context.Context, spec api.ImageSpec, room func() api.Resources) error {
	if !validImage(spec.Name) {
		return fmt.Errorf("invalid image name %q", spec.Name)
	}
	if !validID(spec.Build.ID) {
		return fmt.Errorf("invalid build ID %q", spec.Build.ID)
	}
	if err := validateSource(spec.Build.Source); err != nil {
		return err
	}
	if _, err := builderSize(room()); err != nil {
		return &noRoomError{err: err}
	}
	source := reference(spec.Build.Source)
	if err := validateSource(source); err != nil {
		return err
	}
	if err := i.fetch(ctx, spec.Build.ID, source); err != nil {
		return fmt.Errorf("could not download %s: %w", source, err)
	}
	size, err := i.reserve(ctx, spec.Build.ID, room)
	if err != nil {
		return err
	}
	i.report(spec.Build.ID, "building", "starting a VM from "+source)
	return i.build(ctx, spec, source, size)
}

// workSpace is what has to be free on the disk while an image is prepared.
const workSpace = 20e9

func (i *images) build(ctx context.Context, spec api.ImageSpec, source string, size api.Resources) (err error) {
	if !validImage(spec.Name) {
		return fmt.Errorf("invalid image name %q", spec.Name)
	}
	if !validID(spec.Build.ID) {
		return fmt.Errorf("invalid build ID %q", spec.Build.ID)
	}
	if err := validateSource(source); err != nil {
		return err
	}
	const name = workPrefix + "macos"
	b := i.b
	if err := errors.Join(b.space(workSpace), b.remove(ctx, name)); err != nil {
		return err
	}
	defer func() {
		if err := b.remove(context.WithoutCancel(ctx), name); err != nil {
			b.o.Log.Warn("could not remove an unfinished image", "error", err)
			poke(i.changed)
		}
	}()
	ctx, cancel := context.WithTimeoutCause(ctx, 4*time.Hour, errors.New("it took more than four hours"))
	defer cancel()
	defer func() {
		if cause := context.Cause(ctx); err != nil && cause != nil {
			err = cause
		}
	}()
	if _, err := b.tart(ctx, "clone", "--", source, name); err != nil {
		return err
	}
	if err := b.configure(ctx, name, size); err != nil {
		return err
	}
	var bootArgs []string
	if spec.Build.CA != "" {
		if err := private.Dir(b.guestDir(name)); err != nil {
			return err
		}
		buildDir := filepath.Join(b.guestDir(name), "build")
		if err := os.Mkdir(buildDir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(buildDir, "ca.pem"), []byte(spec.Build.CA), 0o644); err != nil {
			return err
		}
		bootArgs = append(bootArgs, "--dir=runherd-build:"+buildDir+":ro")
	}
	m, err := b.boot(ctx, name, bootArgs...)
	if err != nil {
		return err
	}
	if err := i.provision(ctx, name, m, spec); err != nil {
		return err
	}
	target := imageName(macosPrefix, spec.Name, spec.Build.ID)
	if !validVMName(target) {
		return fmt.Errorf("invalid image VM name %q", target)
	}
	_, err = b.tart(ctx, "rename", "--", name, target)
	return err
}

// builderSize is the VM in which an image is prepared. Its disk is as large as the
// default for macOS guests, so that those need not make it larger when they start.
func builderSize(room api.Resources) (api.Resources, error) {
	if room.CPU < 2 || room.MemoryMiB < 4<<10 { // macOS does not start with less
		return api.Resources{}, fmt.Errorf("it takes a VM with at least 2 CPUs and 4GiB of memory, but on this Mac VMs may only use %d and %s (see limits in agent.yaml)",
			room.CPU, config.Bytes(room.MemoryMiB)*config.MiB)
	}
	if room.DiskGiB < 100 {
		return api.Resources{}, fmt.Errorf("it takes a VM with at least 100GiB of disk, but on this Mac VMs may only use %dGiB (see limits in agent.yaml)",
			room.DiskGiB)
	}
	return api.Resources{CPU: min(4, room.CPU), MemoryMiB: min(8<<10, room.MemoryMiB), DiskGiB: 100}, nil
}

// reserve rechecks host room and waits until one of the two macOS VMs is free,
// then atomically claims the builder slot. The server hears first that there is
// room for one guest less, so that it does not start one meanwhile.
func (i *images) reserve(ctx context.Context, build string, room func() api.Resources) (api.Resources, error) {
	size, err := builderSize(room())
	if err != nil {
		return api.Resources{}, &noRoomError{err: err}
	}
	i.mu.Lock()
	i.reserved = size
	i.mu.Unlock()
	i.report(build, "building", "waiting for room for a macOS VM")
	poke(i.changed)
	// Clear any leftover runherd-work-macos before checking the 2-VM limit so a
	// failed prior cleanup cannot deadlock slot acquisition.
	if _, err := i.b.cleanStaleMacOSWork(ctx); err != nil {
		return api.Resources{}, err
	}
	// Without a finished image there are no guests that could be on their way.
	finished, err := i.b.vms(macosPrefix)
	if err != nil {
		return api.Resources{}, err
	}
	told := time.Now()
	first := true
	for {
		if !first {
			next, err := builderSize(room())
			if err != nil {
				return api.Resources{}, &noRoomError{err: err}
			}
			i.mu.Lock()
			changed := i.reserved != next
			i.reserved = next
			i.mu.Unlock()
			size = next
			if changed {
				poke(i.changed)
			}
		}
		first = false
		if len(finished) == 0 || time.Since(told) >= i.settle {
			ok, err := i.b.tryAcquireMacOSBuild()
			if err != nil {
				return api.Resources{}, err
			}
			if ok {
				return size, nil
			}
		}
		select {
		case <-ctx.Done():
			return api.Resources{}, ctx.Err()
		case <-time.After(min(5*time.Second, i.settle)):
		}
	}
}

// provision runs the scripts that turn a plain VM into an image, and switches it
// off.
func (i *images) provision(ctx context.Context, name string, m *machine, spec api.ImageSpec) error {
	b, id := i.b, spec.Build.ID
	if err := b.answers(ctx, name, m); err != nil {
		return err
	}
	path := filepath.Join(b.path("logs"), url.PathEscape(spec.Name)+".log")
	if err := withinDir(b.path("logs"), path); err != nil {
		return err
	}
	log, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	out := &capped{w: log, left: 16 << 20}
	var setupEnv, userEnv []string
	if spec.Build.CA != "" {
		setupEnv = []string{"RUNHERD_CA_FILE=/Volumes/My Shared Files/runherd-build/ca.pem"}
		userEnv = []string{
			"NODE_EXTRA_CA_CERTS=/etc/ssl/runherd.pem",
			"SSL_CERT_FILE=/etc/ssl/runherd-bundle.pem",
			"CURL_CA_BUNDLE=/etc/ssl/runherd-bundle.pem",
		}
	}
	for _, s := range []struct {
		name, text string
		env        []string
	}{
		{"Runherd's setup script", macos.Provision, setupEnv},
		{"the provision script of the image", spec.Build.Provision, userEnv},
	} {
		if s.text == "" {
			continue
		}
		i.report(id, "building", "running "+s.name)
		if err := b.script(ctx, name, s.text, spec.Build.Proxy, s.env, out); err != nil {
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
// Note: `tart exec` does not take `--` before name because swift-argument-parser
// treats `--` as the start of passthrough command arguments; name is strictly
// validated against validVMName so it can never begin with `-`.
func (b *Backend) script(ctx context.Context, name, text string, proxy *api.Proxy, env []string, out io.Writer) error {
	if !validVMName(name) {
		return fmt.Errorf("invalid VM name %q", name)
	}
	args := []string{"exec", "-i", name, "sudo", "-n", "/usr/bin/env"}
	if proxy != nil {
		args = append(args, proxy.Environment()...)
	}
	args = append(args, env...)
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

var deleteSeq atomic.Uint64

// removeIfUnchanged stops name outside i.mu, then atomically verifies wantGen
// and moves the VM directory to a work tombstone while holding i.mu so a
// concurrent Want() cannot re-request an image right before deletion.
func (i *images) removeIfUnchanged(ctx context.Context, name string, gen uint64) (aborted bool, err error) {
	if !validVMName(name) {
		return false, fmt.Errorf("invalid VM name %q", name)
	}
	b := i.b
	vmPath := b.vmDir(name)
	guestPath := b.guestDir(name)
	if err := errors.Join(withinDir(b.vmDir(""), vmPath), withinDir(b.path("guests"), guestPath)); err != nil {
		return false, err
	}
	if err := b.stop(ctx, name); err != nil {
		return false, err
	}
	tombName := fmt.Sprintf("%sdel-%d-%d", workPrefix, time.Now().UnixNano(), deleteSeq.Add(1))
	tombPath := b.vmDir(tombName)
	var moved bool
	i.mu.Lock()
	if i.wantGen != gen {
		i.mu.Unlock()
		return true, nil
	}
	if rerr := os.Rename(vmPath, tombPath); rerr == nil {
		moved = true
	} else if !errors.Is(rerr, os.ErrNotExist) {
		i.mu.Unlock()
		return false, rerr
	}
	i.mu.Unlock()
	b.dropControl(name)
	if moved {
		err = os.RemoveAll(tombPath)
	}
	return false, errors.Join(err, os.RemoveAll(guestPath))
}

// clean removes images and downloads that nobody wants any more. Guests do not
// need the image that they were cloned from.
func (i *images) clean(ctx context.Context) {
	b := i.b
	// Avoid deleting finished images or OCI downloads while a temporary keychain or
	// probe failure may have hidden this Mac's backend from the server.
	if _, err := b.check(ctx); err != nil {
		return
	}
	i.mu.Lock()
	known, gen, files := i.known, i.wantGen, i.files
	keep, sources := map[string]bool{}, map[string]bool{}
	for _, spec := range i.want {
		if name, _ := i.find(spec.Name, spec.Build.ID); name != "" {
			keep[name] = true
		}
		if err := validateSource(spec.Build.Source); err == nil {
			sources[reference(spec.Build.Source)] = true
		}
	}
	i.mu.Unlock()
	if !known || !b.bases.TryLock() { // a guest is being cloned; there is always a next time
		return
	}
	defer b.bases.Unlock()
	unchanged := func() bool {
		i.mu.Lock()
		same := i.wantGen == gen
		i.mu.Unlock()
		return same
	}
	for _, image := range files {
		if !validImage(image) {
			continue
		}
		if path, release, err := b.o.Images.File(image); err == nil {
			release()
			keep[linuxName(image, path)] = true
			continue
		}
		all, err := b.vms(imageName(linuxPrefix, image, ""))
		if err != nil {
			b.o.Log.Warn("could not list converted images", "image", image, "error", err)
			return
		}
		for _, name := range all {
			keep[name] = true
		}
	}
	macOS, err1 := b.vms(macosPrefix)
	linux, err2 := b.vms(linuxPrefix)
	if err := errors.Join(err1, err2); err != nil {
		if ctx.Err() == nil {
			b.o.Log.Warn("could not list images for cleanup", "error", err)
		}
		return
	}
	var err error
	for _, name := range append(macOS, linux...) {
		if !keep[name] {
			aborted, rmErr := i.removeIfUnchanged(ctx, name, gen)
			if aborted {
				return
			}
			err = errors.Join(err, rmErr)
		}
	}
	if !unchanged() {
		return
	}
	if err = errors.Join(err, b.dropSourcesIf(ctx, sources, unchanged)); err != nil && ctx.Err() == nil {
		b.o.Log.Warn("could not remove old images", "error", err)
	}
}

// space says what is missing for need more bytes. Some space always stays free.
func (b *Backend) space(need int64) error {
	disk, err := b.o.Space(b.o.Dir)
	if err != nil {
		return err
	}
	if need < 0 {
		return fmt.Errorf("invalid required disk space %d", need)
	}
	reserve := max(hostinfo.DiskReserve(disk.Total), 0)
	free := max(disk.Free, 0)
	// Compute missing = need + reserve - free without int64 overflow.
	var missing int64
	if need <= free {
		remaining := free - need
		if reserve > remaining {
			missing = reserve - remaining
		}
	} else {
		short := need - free
		if short > math.MaxInt64-reserve {
			return fmt.Errorf("required disk space exceeds limit for %s", b.o.Dir)
		}
		missing = short + reserve
	}
	if missing > 0 {
		return fmt.Errorf("%d GB more of free disk space are needed for %s", (missing-1)/1e9+1, b.o.Dir)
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
