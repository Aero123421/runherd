package store_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

// pgCommitDropProxy forwards the PostgreSQL v3 wire protocol to a real server
// and can either drop the server's CommandComplete("COMMIT\x00") response or
// pause a client COMMIT / server response for deterministic cancellation tests.
type pgCommitDropProxy struct {
	ln      net.Listener
	network string
	address string

	armed   atomic.Bool
	dropped atomic.Bool

	pauseClientCommit atomic.Bool
	clientCommitSeen  chan struct{}
	releaseCommit     chan struct{}
	releaseOnce       sync.Once

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
}

func newPGCommitDropProxy(t *testing.T, pgURL string) (*pgCommitDropProxy, string) {
	t.Helper()
	cfg, err := pgx.ParseConfig(pgURL)
	check(t, err)

	network, address := "tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))
	if strings.HasPrefix(cfg.Host, "/") {
		network = "unix"
		address = filepath.Join(cfg.Host, fmt.Sprintf(".s.PGSQL.%d", cfg.Port))
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)

	p := &pgCommitDropProxy{
		ln:               ln,
		network:          network,
		address:          address,
		clientCommitSeen: make(chan struct{}, 1),
		releaseCommit:    make(chan struct{}),
		conns:            make(map[net.Conn]struct{}),
	}
	t.Cleanup(p.close)

	p.wg.Add(1)
	go p.acceptLoop()

	u, err := url.Parse(pgURL)
	check(t, err)
	u.Host = ln.Addr().String()
	q := u.Query()
	q.Del("host")
	q.Del("port")
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	return p, u.String()
}

func (p *pgCommitDropProxy) arm() {
	p.dropped.Store(false)
	p.armed.Store(true)
}

func (p *pgCommitDropProxy) armPauseClientCommit() {
	p.pauseClientCommit.Store(true)
}

func (p *pgCommitDropProxy) unblockCommit() {
	p.releaseOnce.Do(func() { close(p.releaseCommit) })
}

func (p *pgCommitDropProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		c.Close()
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *pgCommitDropProxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	c.Close()
}

func (p *pgCommitDropProxy) close() {
	p.unblockCommit()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.ln.Close()
	for c := range p.conns {
		c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *pgCommitDropProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		if !p.track(client) {
			continue
		}
		p.wg.Add(1)
		go p.serve(client)
	}
}

func isCommitQueryMessage(msgType byte, payload []byte) bool {
	var query []byte
	switch msgType {
	case 'Q':
		query = bytes.TrimSuffix(payload, []byte{0})
	case 'P':
		parts := bytes.SplitN(payload, []byte{0}, 3)
		if len(parts) < 2 {
			return false
		}
		query = parts[1]
	default:
		return false
	}
	return bytes.Equal(bytes.ToUpper(bytes.Trim(query, " \t\r\n;")), []byte("COMMIT"))
}

func (p *pgCommitDropProxy) serve(client net.Conn) {
	defer p.wg.Done()
	defer p.untrack(client)

	backend, err := net.Dial(p.network, p.address)
	if err != nil {
		return
	}
	if !p.track(backend) {
		return
	}
	defer p.untrack(backend)

	// Forward the PostgreSQL startup packet(s), declining SSLRequest if sent.
	for {
		var lenBuf [4]byte
		if _, err := io.ReadFull(client, lenBuf[:]); err != nil {
			return
		}
		msgLen := binary.BigEndian.Uint32(lenBuf[:])
		if msgLen < 8 || msgLen > 1<<20 {
			return
		}
		body := make([]byte, msgLen-4)
		if _, err := io.ReadFull(client, body); err != nil {
			return
		}
		if msgLen == 8 && binary.BigEndian.Uint32(body) == 80877103 { // SSLRequest
			if _, err := client.Write([]byte{'N'}); err != nil {
				return
			}
			continue
		}
		if _, err := backend.Write(lenBuf[:]); err != nil {
			return
		}
		if _, err := backend.Write(body); err != nil {
			return
		}
		break
	}

	var pipeWG sync.WaitGroup
	pipeWG.Add(1)
	go func() {
		defer pipeWG.Done()
		var hdr [5]byte
		for {
			if _, err := io.ReadFull(client, hdr[:]); err != nil {
				break
			}
			msgLen := binary.BigEndian.Uint32(hdr[1:])
			if msgLen < 4 || msgLen > 64<<20 {
				break
			}
			payload := make([]byte, msgLen-4)
			if _, err := io.ReadFull(client, payload); err != nil {
				break
			}
			if isCommitQueryMessage(hdr[0], payload) && p.pauseClientCommit.CompareAndSwap(true, false) {
				select {
				case p.clientCommitSeen <- struct{}{}:
				default:
				}
				<-p.releaseCommit
			}
			if _, err := backend.Write(hdr[:]); err != nil {
				break
			}
			if _, err := backend.Write(payload); err != nil {
				break
			}
		}
		_ = backend.Close()
	}()

	var hdr [5]byte
	for {
		if _, err := io.ReadFull(backend, hdr[:]); err != nil {
			break
		}
		msgLen := binary.BigEndian.Uint32(hdr[1:])
		if msgLen < 4 || msgLen > 64<<20 {
			break
		}
		payload := make([]byte, msgLen-4)
		if _, err := io.ReadFull(backend, payload); err != nil {
			break
		}
		if hdr[0] == 'C' && bytes.Equal(payload, []byte("COMMIT\x00")) && p.armed.CompareAndSwap(true, false) {
			p.dropped.Store(true)
			_ = client.Close()
			_ = backend.Close()
			break
		}
		if _, err := client.Write(hdr[:]); err != nil {
			break
		}
		if _, err := client.Write(payload); err != nil {
			break
		}
	}
	_ = client.Close()
	_ = backend.Close()
	pipeWG.Wait()
}

func TestPostgresDroppedCommitResponseLosesLeadership(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, s *store.Store)
		write   func(t *testing.T, s *store.Store) error
		verify  func(t *testing.T, conn *pgx.Conn)
	}{
		{
			name: "tx",
			write: func(t *testing.T, s *store.Store) error {
				return s.Set(t.Context(), "dropped-tx-key", []byte(`"committed"`))
			},
			verify: func(t *testing.T, conn *pgx.Conn) {
				var val []byte
				check(t, conn.QueryRow(t.Context(), "SELECT value FROM kv WHERE id = 'dropped-tx-key'").Scan(&val))
				if string(val) != `"committed"` {
					t.Fatalf("kv value = %q, want %q", val, `"committed"`)
				}
			},
		},
		{
			name: "audit_tx",
			write: func(t *testing.T, s *store.Store) error {
				ev := &api.AuditEvent{Actor: "alice", Action: "drop_commit_test", Object: "obj-1"}
				err := s.AppendAudit(t.Context(), ev)
				if ev.Seq != 0 || ev.Hash != "" || !ev.At.IsZero() {
					t.Fatalf("failed AppendAudit mutated event: %+v", ev)
				}
				return err
			},
			verify: func(t *testing.T, conn *pgx.Conn) {
				var count int
				check(t, conn.QueryRow(t.Context(), "SELECT COUNT(*) FROM audit WHERE actor = 'alice' AND action = 'drop_commit_test'").Scan(&count))
				if count != 1 {
					t.Fatalf("audit row count = %d, want 1", count)
				}
			},
		},
		{
			name: "expire_cache_pg",
			prepare: func(t *testing.T, s *store.Store) {
				ctx := t.Context()
				check(t, s.PutAgent(ctx, &store.Agent{ID: "agt-1", Name: "agent-1"}))
				check(t, s.ReserveCache(ctx, &store.CacheUpload{
					ID: "up-1", Agent: "agt-1", Instance: "ins-1", RepoID: "repo-1",
					Entry: api.CacheEntry{Kind: api.CacheActions, Scope: "refs/heads/main", Key: "old-key", Version: "v1", Repo: "org/repo"},
					Until: time.Now().Add(time.Hour),
				}))
				_, err := s.CommitCache(ctx, "up-1", "ins-1", "agt-1", "sha256:old", 42)
				check(t, err)
			},
			write: func(t *testing.T, s *store.Store) error {
				_, err := s.ExpireCache(t.Context(), time.Now().UTC().Add(48*time.Hour), 1024*1024, 100)
				return err
			},
			verify: func(t *testing.T, conn *pgx.Conn) {
				var count int
				check(t, conn.QueryRow(t.Context(), "SELECT COUNT(*) FROM cache_entries WHERE key = 'old-key'").Scan(&count))
				if count != 0 {
					t.Fatalf("expired cache entry still present: count = %d", count)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pgURL := storetest.PostgresURL(t)
			proxy, proxyURL := newPGCommitDropProxy(t, pgURL)
			s := openPG(t, proxyURL)

			lost, release, err := s.Lead(t.Context(), func() { t.Error("unexpected standby") })
			check(t, err)
			t.Cleanup(release)

			if tc.prepare != nil {
				tc.prepare(t, s)
			}

			proxy.arm()
			err = tc.write(t, s)
			if !proxy.dropped.Load() {
				t.Fatalf("proxy did not intercept COMMIT response; err=%v", err)
			}
			if !errors.Is(err, store.ErrCommitUncertain) {
				t.Fatalf("write err = %v, want ErrCommitUncertain", err)
			}
			var u interface{ Uncertain() bool }
			if !errors.As(err, &u) || !u.Uncertain() {
				t.Fatalf("write err does not report Uncertain()=true: %v", err)
			}

			select {
			case <-lost:
			default:
				t.Fatal("leader loss channel was not closed immediately after dropped COMMIT response")
			}
			if got := s.CheckLead(t.Context()); !errors.Is(got, store.ErrNotLeader) {
				t.Fatalf("CheckLead = %v, want ErrNotLeader", got)
			}
			if got := s.Set(t.Context(), "after-loss", []byte(`"no"`)); !errors.Is(got, store.ErrNotLeader) {
				t.Fatalf("subsequent Set = %v, want ErrNotLeader", got)
			}

			// Verify directly against real PostgreSQL that the transaction truly committed.
			conn := pgCtrl(t, pgURL)
			defer conn.Close(t.Context())
			tc.verify(t, conn)
		})
	}
}

func TestPostgresCallerCancelDuringCommitKeepsLeadership(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, s *store.Store)
		write   func(ctx context.Context, s *store.Store) error
		verify  func(t *testing.T, conn *pgx.Conn)
	}{
		{
			name: "tx",
			write: func(ctx context.Context, s *store.Store) error {
				return s.Set(ctx, "cancel-during-commit-key", []byte(`"saved"`))
			},
			verify: func(t *testing.T, conn *pgx.Conn) {
				var val []byte
				check(t, conn.QueryRow(t.Context(), "SELECT value FROM kv WHERE id = 'cancel-during-commit-key'").Scan(&val))
				if string(val) != `"saved"` {
					t.Fatalf("kv value = %q, want %q", val, `"saved"`)
				}
			},
		},
		{
			name: "audit_tx",
			write: func(ctx context.Context, s *store.Store) error {
				return s.AppendAudit(ctx, &api.AuditEvent{Actor: "bob", Action: "cancel_during_commit"})
			},
			verify: func(t *testing.T, conn *pgx.Conn) {
				var count int
				check(t, conn.QueryRow(t.Context(), "SELECT COUNT(*) FROM audit WHERE actor = 'bob' AND action = 'cancel_during_commit'").Scan(&count))
				if count != 1 {
					t.Fatalf("audit row count = %d, want 1", count)
				}
			},
		},
		{
			name: "expire_cache_pg",
			prepare: func(t *testing.T, s *store.Store) {
				ctx := t.Context()
				check(t, s.PutAgent(ctx, &store.Agent{ID: "agt-1", Name: "agent-1"}))
				check(t, s.ReserveCache(ctx, &store.CacheUpload{
					ID: "up-2", Agent: "agt-1", Instance: "ins-1", RepoID: "repo-1",
					Entry: api.CacheEntry{Kind: api.CacheActions, Scope: "refs/heads/main", Key: "stale-key", Version: "v1", Repo: "org/repo"},
					Until: time.Now().Add(time.Hour),
				}))
				_, err := s.CommitCache(ctx, "up-2", "ins-1", "agt-1", "sha256:stale", 42)
				check(t, err)
			},
			write: func(ctx context.Context, s *store.Store) error {
				_, err := s.ExpireCache(ctx, time.Now().UTC().Add(48*time.Hour), 1024*1024, 100)
				return err
			},
			verify: func(t *testing.T, conn *pgx.Conn) {
				var count int
				check(t, conn.QueryRow(t.Context(), "SELECT COUNT(*) FROM cache_entries WHERE key = 'stale-key'").Scan(&count))
				if count != 0 {
					t.Fatalf("expired cache entry still present: count = %d", count)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pgURL := storetest.PostgresURL(t)
			proxy, proxyURL := newPGCommitDropProxy(t, pgURL)
			s := openPG(t, proxyURL)

			lost, release, err := s.Lead(t.Context(), func() { t.Error("unexpected standby") })
			check(t, err)
			t.Cleanup(release)

			if tc.prepare != nil {
				tc.prepare(t, s)
			}

			proxy.armPauseClientCommit()
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- tc.write(ctx, s)
			}()

			select {
			case <-proxy.clientCommitSeen:
			case err := <-done:
				t.Fatalf("write finished before COMMIT was intercepted: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for client COMMIT")
			}

			// Cancel the caller context while COMMIT is already paused in flight,
			// wait briefly to verify it does not abort COMMIT or lose leadership,
			// then let PostgreSQL finish committing.
			cancel()
			time.Sleep(50 * time.Millisecond)
			select {
			case err := <-done:
				t.Fatalf("caller cancel aborted in-flight COMMIT: %v", err)
			default:
			}
			proxy.unblockCommit()

			if err := <-done; err != nil {
				t.Fatalf("write failed after caller canceled during COMMIT: %v", err)
			}
			select {
			case <-lost:
				t.Fatal("leader resigned when caller canceled during COMMIT")
			default:
			}
			check(t, s.CheckLead(t.Context()))
			check(t, s.Set(t.Context(), "still-leader", []byte(`"yes"`)))

			conn := pgCtrl(t, pgURL)
			defer conn.Close(t.Context())
			tc.verify(t, conn)
		})
	}
}

func TestPostgresCallerCancelBeforeCommitKeepsLeadership(t *testing.T) {
	pgURL := storetest.PostgresURL(t)
	s := openPG(t, pgURL)

	lost, release, err := s.Lead(t.Context(), func() { t.Error("unexpected standby") })
	check(t, err)
	t.Cleanup(release)

	// Hold the audit advisory lock on a separate PG connection so AppendAudit
	// blocks inside auditTx before reaching COMMIT.
	const lockAudit = int64(0x7268657200000003)
	blocker := pgCtrl(t, pgURL)
	defer blocker.Close(t.Context())
	_, err = blocker.Exec(t.Context(), "SELECT pg_advisory_lock($1)", lockAudit)
	check(t, err)
	t.Cleanup(func() {
		_, _ = blocker.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", lockAudit)
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- s.AppendAudit(ctx, &api.AuditEvent{Actor: "carol", Action: "canceled_before_commit"})
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if errors.Is(err, store.ErrCommitUncertain) || !errors.Is(err, context.Canceled) {
			t.Fatalf("AppendAudit = %v, want plain context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled AppendAudit did not abort promptly while blocked on advisory lock")
	}

	select {
	case <-lost:
		t.Fatal("leader resigned on cancel before COMMIT")
	default:
	}
	check(t, s.CheckLead(t.Context()))
	check(t, s.Set(t.Context(), "still-leader-after-abort", []byte(`"yes"`)))

	var count int
	check(t, blocker.QueryRow(t.Context(), "SELECT COUNT(*) FROM audit WHERE actor = 'carol'").Scan(&count))
	if count != 0 {
		t.Fatalf("audit row committed despite pre-COMMIT cancel: count = %d", count)
	}
}
