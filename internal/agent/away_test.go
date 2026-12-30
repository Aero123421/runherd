package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"runherd/internal/api"
	"runherd/internal/vm/vmtest"
)

// strict remembers what guests may reach.
type strict struct {
	vmtest.Backend
	told []api.Reach
}

func (s *strict) Configure(_ context.Context, r api.Reach) error {
	s.told = append(s.told, r)
	return nil
}

type nowhere struct{}

func (nowhere) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no way to the server")
}

// TestAwayFromServer is a machine that was taken along into another network. Guests
// must not reach that one either, and only the backend sees where the machine is.
func TestAwayFromServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &strict{}
		a := &Agent{
			Options: Options{
				Link:    &Link{http: &http.Client{Transport: nowhere{}}, id: &Identity{Servers: []string{"https://server"}}},
				Backend: b, Log: slog.New(slog.DiscardHandler),
				Facts: func(context.Context) (api.Facts, error) { return api.Facts{}, nil },
				State: func() api.AgentState { return api.AgentState{} },
			},
			wake: make(chan struct{}, 1), instances: map[string]*instance{},
		}
		alone := func() {
			ctx, stop := context.WithTimeout(t.Context(), time.Minute)
			defer stop()
			if err := a.sync(ctx); err != nil {
				t.Error(err)
			}
		}
		alone()
		if len(b.told) != 0 {
			t.Errorf("a new process does not know yet what guests may reach, but says %v", b.told)
		}
		a.apply(t.Context(), &api.SyncResponse{Settings: api.AgentSettings{
			Reach: api.Reach{Block: []netip.Prefix{netip.MustParsePrefix("130.92.0.0/16")}},
		}})
		alone()
		if len(b.told) < 3 {
			t.Errorf("the backend was told %d times in a minute", len(b.told))
		}
		for _, r := range b.told {
			if len(r.Block) != 1 {
				t.Errorf("guests may reach %v", r)
			}
		}
	})
}
