package fleet

import (
	"context"

	"github.com/Aero123421/runherd/internal/store"
)

// EndIf ends a live VM only if match returns true for its current state under
// the fleet lock. It returns store.ErrNotFound if the VM is gone, or ErrState
// if match returns false. match must not call the fleet or block.
func (f *Fleet) EndIf(ctx context.Context, id, reason string, match func(*store.Instance) bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	i, ok := f.live[id]
	if !ok {
		return store.ErrNotFound
	}
	if match != nil && !match(i) {
		return ErrState
	}
	return f.end(ctx, i, reason)
}

// EndIfPaused ends a live VM only if new work is paused and match returns true
// for its current state under the fleet lock. It returns store.ErrNotFound if
// the VM is gone, or ErrState if work is not paused or match returns false.
// match must not call the fleet or block.
func (f *Fleet) EndIfPaused(ctx context.Context, id, reason string, match func(*store.Instance) bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	i, ok := f.live[id]
	if !ok {
		return store.ErrNotFound
	}
	if f.paused == nil || (match != nil && !match(i)) {
		return ErrState
	}
	return f.end(ctx, i, reason)
}

// EndIfDrained ends a live VM only if its machine is currently drained and
// match returns true for its current state under the fleet lock. It returns
// store.ErrNotFound if the VM is gone, or ErrState if the machine is not
// drained or match returns false. match must not call the fleet or block.
func (f *Fleet) EndIfDrained(ctx context.Context, id, reason string, match func(*store.Instance) bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	i, ok := f.live[id]
	if !ok {
		return store.ErrNotFound
	}
	a := f.agents[i.AgentID]
	if a == nil || !a.row.Drained || (match != nil && !match(i)) {
		return ErrState
	}
	return f.end(ctx, i, reason)
}
