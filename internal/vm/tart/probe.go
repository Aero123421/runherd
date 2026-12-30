//go:build unix

package tart

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"runherd/internal/api"
)

const (
	minTart    = "2.40.0"
	minSoftnet = "0.25.0" // the first one with rules for ports
	maxMacOS   = 2        // VMs with macOS on one Mac, says Apple's licence, and macOS enforces it
)

// errKeychain says why macOS 15 and newer did not start a VM. Only a VM can find that
// out: asking macOS puts a dialog on the screen or counts as a wrong password.
var errKeychain = errors.New("macOS starts VMs only while the login keychain is unlocked: log in at the screen of this Mac, best with automatic login (System Settings > Users & Groups), or run `security unlock-keychain login.keychain` in Terminal there, not over SSH")

// facts are what decides whether this Mac can run guests. The version of a program
// that is not installed is empty.
type facts struct {
	appleSilicon bool
	macOS        string
	tart         string
	softnet      string
	softnetPath  string
	softnetRoot  bool // whether Softnet may act as root
}

// problem says in one sentence what keeps this Mac from running guests at all.
func (f facts) problem() error {
	switch {
	case !f.appleSilicon:
		return errors.New("this Mac has an Intel processor, and guests need one with Apple silicon")
	case older(f.macOS, "14"):
		return fmt.Errorf("this Mac has macOS %s, and guests need macOS 14 or newer: update macOS", f.macOS)
	case f.tart == "":
		return errors.New("Tart is not installed: run `brew install openai/tools/tart openai/tools/softnet`, with Homebrew from https://brew.sh")
	case older(f.tart, minTart):
		return fmt.Errorf("Tart %s is too old, at least %s is needed: run `brew upgrade openai/tools/tart`", f.tart, minTart)
	}
	return nil
}

// softnetProblem says what keeps Softnet from guarding the network of guests.
func (f facts) softnetProblem() error {
	switch {
	case older(f.macOS, "26"):
		return fmt.Errorf("this Mac has macOS %s, and keeping guests away from the local network needs macOS 26 or newer: update macOS", f.macOS)
	case f.softnet == "":
		return errors.New("Softnet, which keeps guests away from the local network, is not installed: run `brew install openai/tools/softnet`")
	case older(f.softnet, minSoftnet):
		return fmt.Errorf("Softnet %s is too old, at least %s is needed: run `brew upgrade openai/tools/softnet`", f.softnet, minSoftnet)
	case !f.softnetRoot:
		return fmt.Errorf("Softnet, which keeps guests away from the local network, has to act as root: run `sudo chown root '%[1]s' && sudo chmod u+s '%[1]s'`, and again after each update of Softnet", f.softnetPath)
	}
	return nil
}

// older compares versions such as 2.40.0. One that somebody built on their own
// has another form and counts as new.
func older(version, than string) bool {
	v := strings.Split(version, ".")
	for i, s := range strings.Split(than, ".") {
		want, _ := strconv.Atoi(s)
		var have int
		if i < len(v) {
			var err error
			if have, err = strconv.Atoi(v[i]); err != nil {
				return false
			}
		}
		if have != want {
			return have < want
		}
	}
	return false
}

// Probe reports whether this Mac can run guests. While a macOS image is being
// prepared, there is room for one macOS guest less.
func (b *Backend) Probe(ctx context.Context) (api.BackendFacts, error) {
	f := api.BackendFacts{Name: b.Name()}
	if _, err := b.check(ctx); err != nil {
		return f, err
	}
	f.Guests = []api.Platform{{OS: api.MacOS, Arch: api.ARM64}, {OS: api.Linux, Arch: api.ARM64}}
	f.MaxPerOS = map[api.OS]int{api.MacOS: b.images.guestLimit()}
	return f, nil
}

// check returns what is wrong with this Mac, and whether Softnet guards guests. It
// remembers the answer for a while, because it starts several programs.
func (b *Backend) check(ctx context.Context) (softnet bool, err error) {
	b.checking.Lock()
	defer b.checking.Unlock()
	valid := time.Minute
	if errors.Is(b.problem, errKeychain) {
		valid = 5 * time.Minute // then the next VM shows whether it is still so
	}
	if !b.checked.IsZero() && time.Since(b.checked) < valid {
		return b.softnet, b.problem
	}
	f := b.look(ctx)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	first := b.checked.IsZero()
	unguarded := f.softnetProblem()
	b.checked, b.softnet, b.problem = time.Now(), unguarded == nil, f.problem()
	if b.problem == nil && unguarded != nil {
		if !b.o.Network.Unprotected {
			b.problem = fmt.Errorf("%w; with `network.unprotected: true` guests run without this protection", unguarded)
		} else if first {
			b.o.Log.Warn("guests can reach the local network and other programs on this Mac", "reason", unguarded)
		}
	}
	return b.softnet, b.problem
}
