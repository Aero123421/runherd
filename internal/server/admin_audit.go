package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/store"
)

// adminAudit looks after the audit log: it copies new events to audit.file,
// notices when somebody else has changed the log, and drops what is too old.
type adminAudit struct {
	wake chan struct{} // capacity 1: there are new events
	// walk is held while the chain is verified or shortened, which must not
	// happen at the same time.
	walk sync.Mutex

	mu     sync.Mutex
	last   adminMark // as of the last look
	behind error     // why events could not be copied; nil when all are
	since  time.Time // since when
}

// adminMark says where the audit log begins, and where it ended when the server
// last looked. Every event up to there has been copied. The mark is sealed with the
// master key, so whoever can write to the database can still not cut events off, or
// replace the whole chain by one of their own, without it showing.
type adminMark struct {
	sealed []byte // bytes read from the database, for conditional updates
	Seq    int64  `json:"seq"`
	Hash   string `json:"hash"`
	// Start is the newest event that was dropped because of its age.
	Start     int64  `json:"start,omitempty"`
	StartHash string `json:"start_hash,omitempty"`
	// Damage is what was wrong the last time that something was, noticed At.
	Damage string    `json:"damage,omitempty"`
	At     time.Time `json:"at,omitzero"`
}

const adminMarkKey = "audit.mark"

var errAuditMarkChanged = errors.New("the audit mark changed while updating it")

// prepare readies the audit log loop and returns the sealed initial audit mark
// to write atomically alongside first-time PKI initialization. A new
// installation gets its mark together with its CA, so where there is a CA and
// no mark, somebody has removed the mark.
func (l *adminAudit) prepare(s *Server) (map[string][]byte, error) {
	l.wake = make(chan struct{}, 1)
	plain, err := json.Marshal(adminMark{})
	if err != nil {
		return nil, err
	}
	sealed, err := s.box.Seal(adminMarkKey, plain)
	if err != nil {
		return nil, err
	}
	return map[string][]byte{adminMarkKey: sealed}, nil
}

// poke says that there are new events.
func (l *adminAudit) poke() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *adminAudit) run(ctx context.Context, s *Server) {
	for next := time.Now(); ; {
		err := l.pass(ctx, s)
		if ctx.Err() != nil {
			return
		}
		l.mu.Lock()
		if err != nil && l.behind == nil {
			l.since = time.Now().UTC()
		}
		l.behind = err
		l.mu.Unlock()
		wait := time.Until(next)
		backoff := false
		switch {
		case err != nil:
			s.log.Error("the audit log is behind, trying again", "error", err)
			wait = 30 * time.Second
			backoff = errors.Is(err, errAuditMarkChanged)
		case wait <= 0:
			// Only now, so that no event is dropped before it is copied.
			if err := l.tidy(ctx, s, time.Now()); err != nil && ctx.Err() == nil {
				if errors.Is(err, errAuditMarkChanged) {
					s.log.Error("the audit log is behind, trying again", "error", err)
					wait = 30 * time.Second
					backoff = true
					break
				}
				s.log.Error("could not tidy the audit log, trying again tomorrow", "error", err)
			}
			wait = 24 * time.Hour
			next = time.Now().Add(wait)
		}
		if backoff {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		case <-time.After(wait):
		}
	}
}

// mark returns the mark, and what is wrong when the log does not reach up to it.
func (l *adminAudit) mark(ctx context.Context, s *Server) (m adminMark, damage string, err error) {
	sealed, err := s.db.Get(ctx, adminMarkKey)
	if errors.Is(err, store.ErrNotFound) {
		return m, "the server's mark at the end of the audit log was removed", nil
	}
	if err != nil {
		return m, "", err
	}
	plain, err := s.box.Open(adminMarkKey, sealed)
	if err == nil {
		err = json.Unmarshal(plain, &m)
	}
	if err != nil {
		return adminMark{sealed: sealed}, "the server's mark at the end of the audit log was replaced", nil
	}
	m.sealed = sealed
	if m.Seq == 0 {
		return m, "", nil
	}
	events, err := s.db.Audit(ctx, m.Seq-1, 1)
	if err != nil {
		return m, "", err
	}
	if len(events) == 0 || events[0].Seq != m.Seq || events[0].Hash != m.Hash {
		damage = fmt.Sprintf("the audit log was changed: event %d, and maybe some before it, was removed or replaced", m.Seq)
	}
	return m, damage, nil
}

func (l *adminAudit) set(ctx context.Context, s *Server, m *adminMark) error {
	plain, err := json.Marshal(m)
	if err != nil {
		return err
	}
	sealed, err := s.box.Seal(adminMarkKey, plain)
	if err != nil {
		return err
	}
	ok, err := s.db.CompareAndSet(ctx, adminMarkKey, m.sealed, sealed)
	if err != nil {
		return err
	}
	if !ok {
		return errAuditMarkChanged
	}
	m.sealed = sealed
	l.mu.Lock()
	defer l.mu.Unlock()
	l.last = *m
	return nil
}

// pass deals with everything that is new since the mark.
func (l *adminAudit) pass(ctx context.Context, s *Server) error {
	m, damage, err := l.mark(ctx, s)
	if err != nil {
		return fmt.Errorf("look for new events: %w", err)
	}
	if damage != "" {
		s.log.Error(damage)
		// Nobody can tell which of the events that are there now are new, so all
		// are copied again. Their numbers and hashes tell them apart.
		m = adminMark{sealed: m.sealed, Damage: damage, At: time.Now().UTC(), Start: m.Start, StartHash: m.StartHash}
	}
	for saved := damage == ""; ; saved = true {
		events, err := s.db.Audit(ctx, m.Seq, 500)
		if err != nil {
			return fmt.Errorf("look for new events: %w", err)
		}
		if len(events) == 0 {
			if !saved {
				return l.set(ctx, s, &m)
			}
			l.mu.Lock()
			defer l.mu.Unlock()
			l.last = m
			return nil
		}
		if s.cfg.Audit.File != "" {
			if err := adminAppend(s.cfg.Audit.File, events); err != nil {
				return fmt.Errorf("copy new events to audit.file: %w", err)
			}
		}
		newest := events[len(events)-1]
		m.Seq, m.Hash = newest.Seq, newest.Hash
		if err := l.set(ctx, s, &m); err != nil {
			return err
		}
	}
}

// adminAppend adds events to a file as JSON lines. It opens the file each time,
// so whoever rotates it can simply move it away. An event may appear twice when
// the server is stopped in between, but none is left out.
func adminAppend(path string, events []*api.AuditEvent) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o640)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	var b bytes.Buffer
	regular := info.Mode().IsRegular()
	if regular && info.Size() > 0 {
		// A crash or a full disk may have left half a line.
		end := make([]byte, 1)
		if _, err := f.ReadAt(end, info.Size()-1); err != nil {
			return err
		}
		if end[0] != '\n' {
			b.WriteByte('\n')
		}
	}
	lines := json.NewEncoder(&b)
	for _, e := range events {
		if err := lines.Encode(e); err != nil {
			return err
		}
	}
	if !regular {
		// A pipe, whose reader may be stuck.
		_ = f.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, err := f.Write(b.Bytes())
		return err
	}
	if _, err := f.Write(b.Bytes()); err != nil {
		return err
	}
	return f.Sync()
}

// tidy checks the log and then drops old events.
func (l *adminAudit) tidy(ctx context.Context, s *Server, now time.Time) error {
	l.walk.Lock()
	defer l.walk.Unlock()
	m, damage, err := l.mark(ctx, s)
	if err != nil || damage != "" {
		return err // the next pass deals with the damage
	}
	_, err = s.db.VerifyAudit(ctx, m.Start, m.StartHash)
	if errors.Is(err, store.ErrTampered) {
		s.log.Error(err.Error())
		if m.Damage != err.Error() {
			m.Damage, m.At = err.Error(), time.Now().UTC()
			return l.set(ctx, s, &m)
		}
		return nil
	} else if err != nil {
		return err
	}
	seq, hash, err := s.db.AuditBefore(ctx, now.Add(-s.cfg.Audit.Retention.D()))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && seq > m.Start && seq <= m.Seq { // later ones are not copied yet
		m.Start, m.StartHash = seq, hash
		// The mark comes first. After a crash, the next pass retries the deletion.
		if err := l.set(ctx, s, &m); err != nil {
			return err
		}
	}
	return s.db.DropAudit(ctx, m.Start)
}

func (l *adminAudit) problems() (out []api.Problem) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.behind != nil {
		out = append(out, api.Problem{
			Subject: "audit log", Message: "Could not " + l.behind.Error(), Since: l.since,
			Fix: "Make sure that the server may write there and that the disk is not full. The events are in the database and follow by themselves.",
		})
	}
	if l.last.Damage != "" && time.Since(l.last.At) < 30*24*time.Hour {
		out = append(out, api.Problem{
			Subject: "audit log", Message: l.last.Damage, Since: l.last.At,
			Fix: "Compare the log with audit.file or a backup, and find out who can write to the database besides this server.",
		})
	}
	return out
}

func (a adminAPI) listAudit(r *http.Request, who auth.Identity) (any, error) {
	q := r.URL.Query()
	after, err := adminNumber(q, "after", -1, 0, math.MaxInt64)
	if err != nil {
		return nil, err
	}
	limit, err := adminLimit(q)
	if err != nil {
		return nil, err
	}
	events, err := a.db.Audit(r.Context(), after, limit)
	return adminList(events), err
}

func (a adminAPI) verifyAudit(r *http.Request, who auth.Identity) (any, error) {
	l := &a.admin.audit
	l.walk.Lock()
	defer l.walk.Unlock()
	m, damage, err := l.mark(r.Context(), a.Server)
	if err != nil {
		return nil, err
	}
	n, err := a.db.VerifyAudit(r.Context(), m.Start, m.StartHash)
	if err != nil && !errors.Is(err, store.ErrTampered) {
		return nil, err
	}
	var problems []string
	if damage != "" {
		problems = append(problems, damage)
	}
	if err != nil {
		problems = append(problems, err.Error())
	}
	if len(problems) > 0 {
		return api.AuditVerifyResponse{Checked: n, Problem: strings.Join(problems, "; ")}, nil
	}
	if m.Damage != "" {
		return api.AuditVerifyResponse{Checked: n, Problem: m.Damage + ", which was noticed on " + m.At.Format(time.DateOnly)}, nil
	}
	return api.AuditVerifyResponse{Checked: n}, nil
}
