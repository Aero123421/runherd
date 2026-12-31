package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

// adminOutside watches the requests to GitHub: how many fail, and whether the
// clock at the other end agrees with ours.
type adminOutside struct {
	count func(code string) // "2xx" and so on, or "error" without an answer

	mu     sync.Mutex
	clocks map[string]*adminClock // keyed by normalized host
}

type adminClock struct {
	off   int           // answers in a row that had another time
	ahead time.Duration // by how much our clock is ahead, in the last one
	since time.Time
}

const (
	adminClockTolerance = 30 * time.Second
	// adminClockAnswers is how many answers it takes, because one may come out of a
	// cache.
	adminClockAnswers = 3
)

func (o *adminOutside) watch(next http.RoundTripper) http.RoundTripper { return adminWatched{o, next} }

type adminWatched struct {
	*adminOutside
	next http.RoundTripper
}

func (o adminWatched) RoundTrip(r *http.Request) (*http.Response, error) {
	sent := time.Now()
	resp, err := o.next.RoundTrip(r)
	if err != nil {
		if !errors.Is(r.Context().Err(), context.Canceled) { // that would be us
			o.count("error")
		}
		return nil, err
	}
	o.count(fmt.Sprintf("%dxx", resp.StatusCode/100))
	if date, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		o.compareHost(adminClockHost(r.URL), date, sent, time.Now())
	}
	return resp, nil
}

func adminClockHost(u *url.URL) string {
	if u == nil || u.Host == "" {
		return ""
	}
	h := strings.ToLower(u.Host)
	if host, port, err := net.SplitHostPort(h); err == nil {
		if (strings.EqualFold(u.Scheme, "https") && port == "443") || (strings.EqualFold(u.Scheme, "http") && port == "80") {
			if strings.Contains(host, ":") {
				return "[" + host + "]"
			}
			return host
		}
	}
	return h
}

// compare notes when the date of an answer cannot be right. It was written at
// some time between sent and received, which is long for some requests.
func (o *adminOutside) compare(date, sent, received time.Time) {
	o.compareHost("", date, sent, received)
}

func (o *adminOutside) compareHost(host string, date, sent, received time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var ahead time.Duration
	switch {
	case date.Before(sent.Add(-adminClockTolerance)):
		ahead = sent.Sub(date)
	case date.After(received.Add(adminClockTolerance)):
		ahead = received.Sub(date)
	default:
		delete(o.clocks, host)
		return
	}
	if o.clocks == nil {
		o.clocks = map[string]*adminClock{}
	}
	c := o.clocks[host]
	if c == nil {
		c = &adminClock{since: received.UTC()}
		o.clocks[host] = c
	}
	c.ahead = ahead
	c.off++
}

func (o *adminOutside) problems() []api.Problem {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []api.Problem
	for _, host := range slices.Sorted(maps.Keys(o.clocks)) {
		c := o.clocks[host]
		if c.off < adminClockAnswers {
			continue
		}
		how := "ahead"
		if c.ahead < 0 {
			how = "behind"
		}
		out = append(out, api.Problem{
			Subject: "clock", Message: fmt.Sprintf("The clock of this server is %v %s of GitHub's.", c.ahead.Abs().Round(time.Second), how), Since: c.since,
			Fix: "Turn on time synchronization on this server. GitHub refuses the App when the clocks differ too much, and certificates seem invalid.",
		})
	}
	return out
}
