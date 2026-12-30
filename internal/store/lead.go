package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Advisory lock numbers, unique to Runherd ("rher" in ASCII, then a counter).
const (
	lockLead    = 0x7268657200000001
	lockMigrate = 0x7268657200000002
)

// Lead waits until this process is the only active server on the database, and
// calls standby when another one leads. The returned channel closes when that is no
// longer certain; the caller must then stop at once, best by exiting. GitHub adds a
// second line of defence: it keeps one message session per scale set.
func (s *Store) Lead(ctx context.Context, standby func()) (lost <-chan struct{}, release func(), err error) {
	if !s.postgres {
		unlock, err := lockFile(ctx, s.path+".lock")
		if err != nil {
			return nil, nil, fmt.Errorf("another server uses %s: %w", s.path, err)
		}
		return make(chan struct{}), unlock, nil
	}
	// The lock lives as long as this connection, so it must not come from the
	// pool.
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return nil, nil, err
	}
	// Nobody tells the database when a server loses its power. With these settings
	// it notices, and frees the lock, within half a minute instead of hours.
	for _, set := range []string{"tcp_keepalives_idle = 10", "tcp_keepalives_interval = 5", "tcp_keepalives_count = 3"} {
		_, _ = conn.Exec(ctx, "SET "+set) // not every system can
	}
	for try := 1; ; try++ {
		var ok bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", int64(lockLead)).Scan(&ok); err != nil {
			conn.Close(context.WithoutCancel(ctx))
			return nil, nil, err
		}
		if ok {
			break
		}
		if try == 2 { // the first time it can be the server before this one, which has just ended
			standby()
		}
		select {
		case <-ctx.Done():
			conn.Close(context.WithoutCancel(ctx))
			return nil, nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	gone := make(chan struct{})
	watch, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-watch.Done():
				return
			case <-time.After(3 * time.Second):
			}
			check, cancel := context.WithTimeout(watch, 5*time.Second)
			_, err := conn.Exec(check, "SELECT 1")
			cancel()
			if err != nil && !errors.Is(watch.Err(), context.Canceled) {
				close(gone)
				return
			}
		}
	}()
	return gone, func() {
		stop()
		<-done
		conn.Close(context.Background())
	}, nil
}
