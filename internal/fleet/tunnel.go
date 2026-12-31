package fleet

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/store"
)

// tunnel is a connection into a guest that waits for the agent's side.
type tunnel struct {
	offer api.TunnelOffer
	agent string
	taken bool
	conn  chan io.ReadWriteCloser
}

const tunnelTimeout = 20 * time.Second

// Dial connects to a port of a guest. Agents cannot be dialed, so the agent is
// asked to call back.
func (f *Fleet) Dial(ctx context.Context, instance string, port int) (io.ReadWriteCloser, error) {
	f.mu.Lock()
	i, ok := f.live[instance]
	if !ok || i.AgentID == "" || i.State == api.InstanceEnding {
		f.mu.Unlock()
		return nil, store.ErrNotFound
	}
	t := &tunnel{
		offer: api.TunnelOffer{ID: id.New("tun"), Instance: instance, Port: port},
		agent: i.AgentID, conn: make(chan io.ReadWriteCloser, 1),
	}
	f.tunnels[t.offer.ID] = t
	f.poke(t.agent)
	f.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, tunnelTimeout)
	defer cancel()
	select {
	case c := <-t.conn:
		return c, nil
	case <-ctx.Done():
	}
	f.mu.Lock()
	delete(f.tunnels, t.offer.ID)
	taken := t.taken
	f.poke(t.agent)
	f.mu.Unlock()
	if taken { // the agent was a moment too late
		(<-t.conn).Close()
	}
	return nil, errors.New("the machine did not open the connection in time")
}

// Accept hands over the agent's side of a tunnel.
func (f *Fleet) Accept(agentID, tunnelID string, c io.ReadWriteCloser) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.tunnels[tunnelID]
	if t == nil || t.agent != agentID || t.taken {
		return store.ErrNotFound
	}
	t.taken = true
	delete(f.tunnels, tunnelID)
	t.conn <- c
	f.poke(agentID)
	return nil
}
