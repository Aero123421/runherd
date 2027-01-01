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
	offer    api.TunnelOffer
	agent    string
	reserved bool
	opening  bool
	dial     context.Context
	cancel   context.CancelFunc
	taken    bool
	conn     chan io.ReadWriteCloser
}

const tunnelTimeout = 20 * time.Second

// Dial connects to a port of a guest. Agents cannot be dialed, so the agent is
// asked to call back.
func (f *Fleet) Dial(ctx context.Context, instance string, port int) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, tunnelTimeout)
	defer cancel()
	f.mu.Lock()
	if f.uncertain != nil {
		err := f.uncertainErr()
		f.mu.Unlock()
		return nil, err
	}
	i, ok := f.live[instance]
	if !ok || i.AgentID == "" || i.State == api.InstanceEnding {
		f.mu.Unlock()
		return nil, store.ErrNotFound
	}
	t := &tunnel{
		offer: api.TunnelOffer{ID: id.New("tun"), Instance: instance, Port: port},
		agent: i.AgentID, dial: ctx, cancel: cancel, conn: make(chan io.ReadWriteCloser, 1),
	}
	f.tunnels[t.offer.ID] = t
	f.poke(t.agent)
	f.mu.Unlock()

	select {
	case c := <-t.conn:
		f.mu.Lock()
		err := f.uncertainErr()
		f.mu.Unlock()
		if err != nil {
			_ = c.Close()
			return nil, err
		}
		return c, nil
	case <-ctx.Done():
	}
	f.mu.Lock()
	delete(f.tunnels, t.offer.ID)
	taken := t.taken
	uncertain := f.uncertainErr()
	f.poke(t.agent)
	f.mu.Unlock()
	if taken { // the agent was a moment too late
		(<-t.conn).Close()
	}
	if uncertain != nil {
		return nil, uncertain
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("the machine did not open the connection in time")
}

// ErrTunnelReserved means another connection is already completing the tunnel.
var ErrTunnelReserved = errors.New("the tunnel is already being opened")

// TunnelReservation holds an agent's offer while the HTTP connection upgrades.
type TunnelReservation struct {
	f        *Fleet
	t        *tunnel
	agentID  string
	tunnelID string
	done     bool
}

// ReserveTunnel checks and reserves a pending tunnel offer for agentID before
// switching protocols. The caller must call Accept or Release.
func (f *Fleet) ReserveTunnel(agentID, tunnelID string) (*TunnelReservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return nil, f.uncertainErr()
	}
	t := f.tunnels[tunnelID]
	if t == nil || t.agent != agentID || t.taken || t.dial.Err() != nil {
		return nil, store.ErrNotFound
	}
	if t.reserved {
		return nil, ErrTunnelReserved
	}
	t.reserved = true
	return &TunnelReservation{f: f, t: t, agentID: agentID, tunnelID: tunnelID}, nil
}

// BeginUpgrade rechecks the dial after the server's leadership check. Hide
// the offer while writing the HTTP upgrade, without blocking a canceled Dial.
func (r *TunnelReservation) BeginUpgrade() error {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if r.f.uncertain != nil {
		return r.f.uncertainErr()
	}
	t := r.f.tunnels[r.tunnelID]
	if r.done || t != r.t || !t.reserved || t.opening || t.dial.Err() != nil {
		return store.ErrNotFound
	}
	t.opening = true
	r.f.poke(t.agent)
	return nil
}

// Accept completes a reserved tunnel offer by handing over the connection.
func (r *TunnelReservation) Accept(c io.ReadWriteCloser) error {
	f := r.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.done {
		return store.ErrNotFound
	}
	r.done = true
	if f.uncertain != nil {
		if t := f.tunnels[r.tunnelID]; t == r.t && !t.taken {
			t.reserved = false
			t.opening = false
			delete(f.tunnels, r.tunnelID)
			f.poke(r.agentID)
		}
		return f.uncertainErr()
	}
	t := f.tunnels[r.tunnelID]
	if t != r.t || t.agent != r.agentID || t.taken || t.dial.Err() != nil {
		return store.ErrNotFound
	}
	t.reserved = false
	t.taken = true
	delete(f.tunnels, r.tunnelID)
	t.conn <- c
	f.poke(r.agentID)
	return nil
}

// Release frees the reservation if Accept has not completed.
func (r *TunnelReservation) Release() {
	f := r.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.done {
		return
	}
	r.done = true
	if t := f.tunnels[r.tunnelID]; t == r.t && !t.taken {
		t.reserved = false
		if t.opening {
			t.opening = false
			f.poke(t.agent)
		}
	}
}

// Accept hands over the agent's side of a tunnel.
func (f *Fleet) Accept(agentID, tunnelID string, c io.ReadWriteCloser) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	t := f.tunnels[tunnelID]
	if t == nil || t.agent != agentID || t.taken || t.reserved || t.dial.Err() != nil {
		return store.ErrNotFound
	}
	t.taken = true
	delete(f.tunnels, tunnelID)
	t.conn <- c
	f.poke(agentID)
	return nil
}
