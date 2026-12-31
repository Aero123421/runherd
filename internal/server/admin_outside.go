package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

// adminOutside watches the requests to GitHub: how many fail, and whether the
// clock at the other end agrees with ours.
type adminOutside struct {
	count func(code string) // "2xx" and so on, or "error" without an answer

	mu    sync.Mutex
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
		o.compare(date, sent, time.Now())
	}
	return resp, nil
}

// compare notes when the date of an answer cannot be right. It was written at
// some time between sent and received, which is long for some requests.
func (o *adminOutside) compare(date, sent, received time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case date.Before(sent.Add(-adminClockTolerance)):
		o.ahead = sent.Sub(date)
	case date.After(received.Add(adminClockTolerance)):
		o.ahead = received.Sub(date)
	default:
		o.off = 0
		return
	}
	if o.off == 0 {
		o.since = received.UTC()
	}
	o.off++
}

func (o *adminOutside) problems() []api.Problem {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.off < adminClockAnswers {
		return nil
	}
	how := "ahead"
	if o.ahead < 0 {
		how = "behind"
	}
	return []api.Problem{{
		Subject: "clock", Message: fmt.Sprintf("The clock of this server is %v %s of GitHub's.", o.ahead.Abs().Round(time.Second), how), Since: o.since,
		Fix: "Turn on time synchronization on this server. GitHub refuses the App when the clocks differ too much, and certificates seem invalid.",
	}}
}
