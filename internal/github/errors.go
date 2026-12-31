package github

import (
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"

	"github.com/Aero123421/runherd/internal/store"
)

// problem is an error that is already written for people.
type problem string

func (p problem) Error() string { return string(p) }

// answered finds the status and GitHub's words in the errors of GitHub's client,
// which has a type for only a few of them.
var answered = regexp.MustCompile(`status="(\d{3})[^"]*"[^)]*\): (?:.*?: : |unexpected status code: \d+: (?:[\w.]*Exception[^:]*: )?)?(.*)`)

// said takes GitHub's status and words out of an error. The status is 0 when
// GitHub did not answer.
func said(err error) (status int, words string) {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Status, e.Message
	}
	m := answered.FindStringSubmatch(err.Error())
	if m == nil {
		return 0, err.Error()
	}
	status, _ = strconv.Atoi(m[1])
	return status, m[2]
}

// explain puts what keeps a target from working into words that say what to do.
// GitHub's own words follow, because it may mean something else than we think.
func explain(err error, t *store.Target) string {
	return explainFor(err, t, false)
}

// explainFor is like explain, with orgRepo indicating a repository selected
// individually under an organization installation (e.g. via policy.Only).
func explainFor(err error, t *store.Target, orgRepo bool) string {
	if p, ok := errors.AsType[problem](err); ok {
		return string(p)
	}
	status, words := said(err)
	if len(words) > 300 {
		words = strings.ToValidUTF8(words[:300], "") + " …"
	}
	account, _, _ := strings.Cut(t.Name, "/")
	permission, installed := `the organization permission "Self-hosted runners"`, settings(t, "/installations")
	if isRepo(t.Name) {
		permission = `the repository permission "Administration"`
		if orgRepo {
			installed = strings.TrimSuffix(t.URL, "/"+t.Name) + "/organizations/" + account + "/settings/installations"
		} else {
			installed = strings.TrimSuffix(t.URL, "/"+t.Name) + "/settings/installations"
		}
	}
	has := func(s string) bool { return strings.Contains(strings.ToLower(words), s) }
	advice := ""
	switch {
	case patience(err) > 0:
		return "GitHub asks for a pause after too many requests. This ends by itself."
	case status == 0:
		if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
			return "GitHub's certificate comes from an authority that this server does not know. If it is your company's own, for GitHub Enterprise Server or a proxy that looks into connections, name its certificate as ca_file in this server's configuration."
		}
		if e, ok := errors.AsType[*url.Error](err); ok {
			return fmt.Sprintf("GitHub cannot be reached: %v. Check this server's network, proxy and firewall.", e.Err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "GitHub does not answer. Check this server's network, proxy and firewall."
		}
		return words
	case status >= 500:
		return fmt.Sprintf("GitHub has trouble at the moment and answers with status %d. This server keeps trying.", status)
	case has("ip allow list"):
		advice = "The IP allow list of " + account + " keeps this server out. Add this server's public address to it: " + settings(t, "/security")
	case has("suspended"):
		advice = "The GitHub App is suspended for " + account + ". Lift that here: " + installed
	case account == "enterprises" && (status == 403 || status == 404):
		advice = "GitHub does not let an App run the runners of a whole enterprise. Install it on the organizations instead."
	case has("disabled"):
		advice = "GitHub does not allow it there. Check that Actions and self-hosted runners are enabled: " + settings(t, "/actions")
	case status == 401, has("integration not found"):
		advice = "GitHub does not accept the App's key. The App was deleted, the key was revoked, or the clock of this server is wrong."
	case status == 403, status == 404:
		advice = "The GitHub App may not manage runners for " + t.Name + ". Give it " + permission + " with write access"
		if orgRepo {
			advice += ` (required for "only" on an organization's repo; Runherd's org App manifest only requests Self-hosted runners)`
		}
		advice += ", then accept the change here: " + installed
	default:
		return words
	}
	return advice + " (GitHub says: " + words + ")"
}

// settings returns the address of a page in the settings of a target.
func settings(t *store.Target, page string) string {
	if strings.Contains(t.Name, "/") {
		return t.URL + "/settings" + page
	}
	return strings.TrimSuffix(t.URL, "/"+t.Name) + "/organizations/" + t.Name + "/settings" + page
}

// passing reports whether an error is about the state of GitHub or the network,
// so that the same request may succeed a moment later.
func passing(err error) bool {
	if _, ok := errors.AsType[problem](err); ok || errors.Is(err, errReopen) {
		return false
	}
	status, _ := said(err)
	return status/100 != 4 || patience(err) > 0
}

// patience is how long GitHub asks us to wait, or 0. Without a number a minute is
// the least, by GitHub's own rules. Its limits start anew every hour, so a longer
// wait only comes from a clock that is wrong.
func patience(err error) (asked time.Duration) {
	if e, ok := errors.AsType[*scaleset.RateLimitError](err); ok {
		asked = cmp.Or(e.RetryAfter, time.Minute)
	} else if e, ok := errors.AsType[*Error](err); ok {
		asked = e.RetryAfter
	}
	return min(asked, time.Hour)
}

// backoff says how long to wait before trying something again. The waits double,
// differ so that not everybody comes back at once, and are never shorter than
// what GitHub asks for. They stay short while GitHub is just not there, and get
// longer when only a person can help.
type backoff struct {
	next  time.Duration
	until time.Time
}

func (b *backoff) after(err error) time.Duration {
	most := 5 * time.Minute
	if passing(err) {
		most = time.Minute
	}
	if time.Since(b.until) > most { // it has worked in between
		b.next = time.Second
	}
	wait := min(b.next, most)
	b.next = 2 * wait
	wait = wait/2 + rand.N(wait)
	if asked := patience(err); asked > 0 {
		wait = max(wait, asked+rand.N(min(asked/4, time.Minute)+time.Second))
	}
	b.until = time.Now().Add(wait)
	return wait
}

// limit is GitHub's rate limit for one installation. All who share it keep quiet
// once one of them has run into it.
type limit struct {
	mu    sync.Mutex
	until time.Time
}

func (l *limit) hit(err error) {
	if asked := patience(err); asked > 0 {
		l.mu.Lock()
		defer l.mu.Unlock()
		if until := time.Now().Add(asked); until.After(l.until) {
			l.until = until
		}
	}
}

func (l *limit) left() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return max(time.Until(l.until), 0)
}

// sleep waits, or returns ctx's error.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
