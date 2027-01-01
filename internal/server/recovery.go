package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	recoveryMaxUnknownAgents   = 1024
	recoveryMaxLoggedVMs       = 64
	recoveryMaxLogUpdates      = 16
	recoveryMaxCriticalUpdates = 16
	recoveryMaxTextLen         = 128
	recoveryMaxBody            = 2 << 20
	recoveryRetryAfter         = 15 // seconds; matches agent max backoff

	recoveryHAWarning        = "Keep other servers stopped until recovery exits. On PostgreSQL, recovery holds the leader lock and replaces lead.token."
	recoveryExitInstructions = "Review unknown machines and untracked VMs. Let active jobs finish or stop them out of band. Reconcile removals, stop recovery, then start one normal server before its standbys."
)

// NewRecovery prepares a server in explicit foreground recovery mode after
// restoring an older database backup. It fails closed without creating a master
// key, SQLite file, schema, CA, or signing key.
func NewRecovery(ctx context.Context, cfg config.Server, log *slog.Logger) (*Server, error) {
	dsn, err := databaseURL(cfg)
	if err != nil {
		return nil, err
	}
	box, err := secrets.Open(ctx, cfg.MasterKey, false)
	if err != nil {
		return nil, fmt.Errorf("recovery mode requires the existing master key: %w", err)
	}
	db, err := store.OpenExisting(ctx, dsn, filepath.Join(cfg.DataDir, store.File))
	if err != nil {
		return nil, err
	}
	if _, err := pki.OpenExisting(ctx, db, box); err != nil {
		db.Close()
		return nil, err
	}
	if err := private.Ensure(cfg.DataDir, "runherd-server"); err != nil {
		db.Close()
		return nil, err
	}
	return &Server{
		cfg: cfg, log: log, db: db, box: box, recoveryMode: true,
		Addr: make(chan string, 1), ready: make(chan struct{}),
	}, nil
}

func (s *Server) openRecovery(ctx context.Context) error {
	ca, err := pki.OpenExisting(ctx, s.db, s.box)
	if err != nil {
		return err
	}
	s.ca = ca
	rec, err := newRecoveryState(ctx, s.db, s.log)
	if err != nil {
		return err
	}
	s.recovery = rec
	close(s.ready)
	s.log.Info("recovery mode active",
		"database", rec.database,
		"ca_fingerprint", ca.Fingerprint(),
		"known_agents", len(rec.known),
		"db_expected_vms", rec.dbExpectedVMs,
		"db_unplaced_vms", rec.dbUnplacedVMs,
		"ha_warning", recoveryHAWarning,
		"exit_instructions", recoveryExitInstructions,
	)
	return nil
}

type recoveryKnown struct {
	id, name               string
	certSerial, prevSerial string
	expected               map[string]recoveryVM
	ending                 map[string]struct{}
}

// A VM can have the same ID in both inventories but have taken a job
// since the backup. Keep only the information needed to detect that.
type recoveryVM struct {
	assigned bool
	started  bool
}

type recoveryObserved struct {
	serial          string
	lastSig         string // signature of last logged update (routine dedupe)
	lastIncomplete  bool   // completeness of last observed sync, logged or not
	hasIncomplete   bool   // whether any sync has been observed for this serial
	warnedComplete  bool   // true after a post-limit incomplete->complete transition was logged
	seenAdvanced    map[string]struct{}
	logUpdates      int
	criticalUpdates int
	warnedNewer     bool
	warnedSuppress  bool
	warnedCritLimit bool
}

type recoveryState struct {
	database      string
	log           *slog.Logger
	known         map[string]*recoveryKnown
	dbVMOwner     map[string]string // live VM ID -> agent ID in restored DB
	dbExpectedVMs int
	dbUnplacedVMs int

	mu                 sync.Mutex
	observed           map[string]*recoveryObserved
	unknown            map[string]*recoveryObserved
	warnedUnknownLimit bool
	warnedEnroll       bool
	warnedUnauth       bool
}

func newRecoveryState(ctx context.Context, db *store.Store, log *slog.Logger) (*recoveryState, error) {
	agents, err := db.Agents(ctx)
	if err != nil {
		return nil, err
	}
	live, err := db.LiveInstances(ctx)
	if err != nil {
		return nil, err
	}
	database := "sqlite"
	if db.Postgres() {
		database = "postgres"
	}
	rs := &recoveryState{
		database:  database,
		log:       log,
		known:     make(map[string]*recoveryKnown, len(agents)),
		dbVMOwner: make(map[string]string, len(live)),
		observed:  map[string]*recoveryObserved{},
		unknown:   map[string]*recoveryObserved{},
	}
	for _, a := range agents {
		rs.known[a.ID] = &recoveryKnown{
			id: a.ID, name: a.Name, certSerial: a.CertSerial, prevSerial: a.PrevSerial,
			expected: map[string]recoveryVM{}, ending: map[string]struct{}{},
		}
	}
	for _, inst := range live {
		keep := !(inst.State == api.InstanceEnding && !(inst.Silent && inst.Leftover()))
		rs.dbVMOwner[inst.ID] = inst.AgentID
		if inst.AgentID == "" {
			if keep {
				rs.dbUnplacedVMs++
			}
			continue
		}
		if keep {
			rs.dbExpectedVMs++
		}
		if ka := rs.known[inst.AgentID]; ka != nil {
			if keep {
				ka.expected[inst.ID] = recoveryVM{
					assigned: inst.Purpose != api.PurposeWarm && (inst.State == api.InstanceAssigned || inst.State == api.InstanceRunning || !inst.AssignedAt.IsZero()),
					started:  inst.HadJob() || inst.State == api.InstanceRunning,
				}
			} else {
				ka.ending[inst.ID] = struct{}{}
			}
		}
	}
	return rs, nil
}

func (rs *recoveryState) routes(ca *pki.CA, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/v1/enroll", func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		first := !rs.warnedEnroll
		rs.warnedEnroll = true
		rs.mu.Unlock()
		if first {
			log.Warn("recovery refused agent enrollment attempt")
		}
		writeRecoveryUnavailable(log, w, r, "server is in recovery mode after a database restore. Enrollment is disabled")
	})
	mux.HandleFunc("POST /agent/v1/sync", func(w http.ResponseWriter, r *http.Request) {
		agentID, known, certState, serial, err := rs.verifyAgent(ca, r)
		if err != nil {
			httpjson.WriteError(log, w, r, err)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, recoveryMaxBody)
		var in api.SyncRequest
		if err := httpjson.Read(r, &in); err != nil {
			httpjson.WriteError(log, w, r, err)
			return
		}
		rs.observeSync(agentID, known, certState, serial, in)
		msg := "server is in recovery mode after a database restore. Inventory recorded. Keep running VMs intact"
		if known == nil {
			msg = "server is in recovery mode after a database restore. Unknown agent recorded without access. Keep running VMs intact"
		}
		writeRecoveryUnavailable(log, w, r, msg)
	})
	observeOnly := func(w http.ResponseWriter, r *http.Request) {
		agentID, known, certState, serial, err := rs.verifyAgent(ca, r)
		if err != nil {
			httpjson.WriteError(log, w, r, err)
			return
		}
		rs.observeSighting(agentID, known, certState, serial)
		writeRecoveryUnavailable(log, w, r, "server is in recovery mode after a database restore. Normal agent operations are disabled")
	}
	mux.HandleFunc("GET /agent/v1/whoami", observeOnly)
	mux.HandleFunc("POST /agent/v1/renew", observeOnly)
	mux.HandleFunc("/agent/v1/", observeOnly)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeRecoveryUnavailable(log, w, r, "server is in recovery mode after a database restore. Normal server API is disabled, inspect the server recovery logs")
	})
	return mux
}

func writeRecoveryUnavailable(log *slog.Logger, w http.ResponseWriter, r *http.Request, msg string) {
	w.Header().Set("Retry-After", strconv.Itoa(recoveryRetryAfter))
	httpjson.WriteError(log, w, r, &api.Error{
		Code: api.CodeUnavailable, Message: msg, RetryAfterSeconds: recoveryRetryAfter,
	})
}

func (rs *recoveryState) verifyAgent(ca *pki.CA, r *http.Request) (agentID string, known *recoveryKnown, certState, serial string, err error) {
	agentID, serial = ca.Agent(r.TLS)
	if agentID == "" {
		rs.warnUnauth("unauthenticated or untrusted client certificate")
		return "", nil, "", "", httpjson.Errorf(api.CodeUnauthorized, "this needs a machine's certificate; a machine that was away for more than 90 days has to be removed and added again")
	}
	known = rs.known[agentID]
	if known == nil {
		return agentID, nil, "unknown_agent", serial, nil
	}
	switch {
	case serial == known.certSerial:
		return agentID, known, "current", serial, nil
	case pki.Newer(serial, known.certSerial):
		return agentID, known, "newer_than_snapshot", serial, nil
	case known.prevSerial != "" && serial == known.prevSerial:
		return agentID, known, "previous", serial, nil
	default:
		rs.warnUnauth("replaced certificate")
		return "", nil, "", "", httpjson.Errorf(api.CodeUnauthorized, "a newer certificate has replaced this one; a machine that was copied or restored from a backup has to be added again")
	}
}

func (rs *recoveryState) warnUnauth(reason string) {
	rs.mu.Lock()
	first := !rs.warnedUnauth
	rs.warnedUnauth = true
	rs.mu.Unlock()
	if first {
		rs.log.Warn("recovery rejected invalid agent certificate", "reason", reason)
	}
}

func (rs *recoveryState) slotLocked(agentID string, known *recoveryKnown, serial string) (*recoveryObserved, bool, bool) {
	m := rs.unknown
	if known != nil {
		m = rs.observed
	}
	obs := m[agentID]
	if obs == nil {
		if known == nil && len(m) >= recoveryMaxUnknownAgents {
			warn := !rs.warnedUnknownLimit
			rs.warnedUnknownLimit = true
			return nil, false, warn
		}
		obs = &recoveryObserved{serial: serial}
		m[agentID] = obs
		return obs, true, false
	}
	if pki.Newer(serial, obs.serial) {
		obs.serial = serial
	}
	return obs, false, false
}

func (rs *recoveryState) observeSighting(agentID string, known *recoveryKnown, certState, serial string) {
	rs.mu.Lock()
	obs, isNew, warnLimit := rs.slotLocked(agentID, known, serial)
	var logNewer, logUnknown bool
	if obs != nil {
		logUnknown = isNew && known == nil
		if known != nil && certState == "newer_than_snapshot" && !obs.warnedNewer {
			obs.warnedNewer = true
			logNewer = true
		}
	}
	rs.mu.Unlock()
	if warnLimit {
		rs.log.Warn("recovery unknown agent tracking limit reached", "limit", recoveryMaxUnknownAgents)
	}
	if logUnknown {
		rs.log.Warn("recovery observed unknown agent without granting access", "agent_id", recoveryClean(agentID, recoveryMaxTextLen))
	}
	if logNewer {
		rs.log.Warn("recovery observed known agent with certificate newer than restored snapshot", "agent_id", agentID, "name", known.name)
	}
}

func (rs *recoveryState) observeSync(agentID string, known *recoveryKnown, certState, serial string, in api.SyncRequest) {
	hostname := recoveryClean(in.Facts.Hostname, recoveryMaxTextLen)
	platform := ""
	if in.Facts.Platform.OS != "" || in.Facts.Platform.Arch != "" {
		platform = recoveryClean(in.Facts.Platform.String(), recoveryMaxTextLen)
	}
	incomplete := in.IncompleteInventory()
	seen := make(map[string]struct{}, len(in.Instances))
	var untracked, ending, missing, advanced []string
	observedCount, invalid := 0, 0
	for _, st := range in.Instances {
		vmID := recoveryClean(st.ID, recoveryMaxTextLen)
		if vmID == "" {
			invalid++
			continue
		}
		if _, dup := seen[vmID]; dup {
			continue
		}
		seen[vmID] = struct{}{}
		observedCount++
		if known != nil {
			if saved, ok := known.expected[vmID]; ok {
				if (!saved.assigned && (st.Phase == api.PhaseRunning || st.AssignmentReceived)) || (!saved.started && st.Job != nil) {
					advanced = append(advanced, vmID)
				}
				continue
			}
			if _, ok := known.ending[vmID]; ok {
				ending = append(ending, vmID)
				continue
			}
		}
		if owner, ok := rs.dbVMOwner[vmID]; ok && owner != agentID {
			vmID = fmt.Sprintf("%s(db_agent=%s)", vmID, owner)
		}
		untracked = append(untracked, vmID)
	}
	if known != nil && !incomplete {
		for id := range known.expected {
			if _, ok := seen[id]; !ok {
				missing = append(missing, id)
			}
		}
	}
	slices.Sort(untracked)
	slices.Sort(ending)
	slices.Sort(missing)
	slices.Sort(advanced)
	uSample, uTr := capStrings(untracked, recoveryMaxLoggedVMs)
	eSample, eTr := capStrings(ending, recoveryMaxLoggedVMs)
	mSample, mTr := capStrings(missing, recoveryMaxLoggedVMs)
	aSample, aTr := capStrings(advanced, recoveryMaxLoggedVMs)
	truncated := invalid > 0 || uTr || eTr || mTr || aTr
	sig := fmt.Sprintf("%s|%s|%t|%d|%v|%v|%v|%v|%t", certState, hostname, incomplete, observedCount, uSample, eSample, mSample, aSample, truncated)

	rs.mu.Lock()
	obs, _, warnLimit := rs.slotLocked(agentID, known, serial)
	var logNow, logNewer, logSuppress, logCritLimit, logCompleteTransition bool
	var newAdvIDs []string
	if obs != nil && obs.serial == serial {
		// Track observed inventory completeness independently of log emission
		// so exhausting the routine log budget with complete reports never
		// hides a subsequent incomplete -> complete transition.
		prevHasIncomplete, prevIncomplete := obs.hasIncomplete, obs.lastIncomplete
		obs.hasIncomplete = true
		obs.lastIncomplete = incomplete
		markAdvanced := func() {
			if len(advanced) == 0 {
				return
			}
			if obs.seenAdvanced == nil {
				obs.seenAdvanced = make(map[string]struct{}, len(advanced))
			}
			for _, id := range advanced {
				obs.seenAdvanced[id] = struct{}{}
			}
		}
		if known != nil {
			for _, id := range advanced {
				if _, ok := obs.seenAdvanced[id]; !ok {
					newAdvIDs = append(newAdvIDs, id)
				}
			}
		}
		recoveredComplete := prevHasIncomplete && prevIncomplete && !incomplete
		if obs.logUpdates < recoveryMaxLogUpdates {
			if obs.lastSig != sig || len(newAdvIDs) > 0 {
				obs.lastSig = sig
				obs.logUpdates++
				markAdvanced()
				logNow = true
				logCompleteTransition = recoveredComplete
			}
		} else {
			completeTransition := recoveredComplete && !obs.warnedComplete
			if completeTransition || len(newAdvIDs) > 0 {
				if obs.criticalUpdates < recoveryMaxCriticalUpdates {
					obs.lastSig = sig
					if completeTransition {
						obs.warnedComplete = true
						logCompleteTransition = true
					}
					obs.criticalUpdates++
					markAdvanced()
					logNow = true
				} else if !obs.warnedCritLimit {
					obs.warnedCritLimit = true
					logCritLimit = true
				}
			} else if obs.lastSig != sig && !obs.warnedSuppress {
				obs.warnedSuppress = true
				logSuppress = true
			}
		}
		if known != nil && certState == "newer_than_snapshot" && !obs.warnedNewer {
			obs.warnedNewer = true
			logNewer = true
		}
	}
	rs.mu.Unlock()

	if warnLimit {
		rs.log.Warn("recovery unknown agent tracking limit reached", "limit", recoveryMaxUnknownAgents)
	}
	if logNewer {
		rs.log.Warn("recovery observed known agent with certificate newer than restored snapshot", "agent_id", agentID, "name", known.name)
	}
	if logSuppress {
		args := []any{"agent_id", recoveryClean(agentID, recoveryMaxTextLen), "limit", recoveryMaxLogUpdates}
		if known != nil {
			args = append(args, "name", known.name)
		}
		rs.log.Warn("recovery reached per-agent log update limit; suppressing routine updates", args...)
	}
	if logCritLimit {
		args := []any{"agent_id", recoveryClean(agentID, recoveryMaxTextLen), "limit", recoveryMaxCriticalUpdates}
		if known != nil {
			args = append(args, "name", known.name)
		}
		rs.log.Warn("recovery reached per-agent critical log update limit; suppressing further updates", args...)
	}
	if !logNow {
		return
	}
	var newAdvSample []string
	if len(newAdvIDs) > 0 {
		newAdvSample, _ = capStrings(newAdvIDs, recoveryMaxLoggedVMs)
	}
	if incomplete {
		reason := recoveryClean(in.State.Reason, recoveryMaxTextLen)
		if known == nil {
			rs.log.Warn("recovery observed unknown agent with incomplete inventory without granting access",
				"agent_id", recoveryClean(agentID, recoveryMaxTextLen),
				"hostname", hostname,
				"platform", platform,
				"inventory_incomplete", true,
				"reason", reason,
				"observed_vms", observedCount,
				"untracked_vm_ids", uSample,
				"vms_truncated", truncated,
			)
			return
		}
		attrs := []any{
			"agent_id", agentID,
			"name", known.name,
			"cert_state", certState,
			"hostname", hostname,
			"platform", platform,
			"inventory_incomplete", true,
			"reason", reason,
			"expected_vms", len(known.expected),
			"observed_vms", observedCount,
			"untracked_vms", len(untracked),
			"ending_vms", len(ending),
			"advanced_vms", len(advanced),
			"untracked_vm_ids", uSample,
			"ending_vm_ids", eSample,
			"advanced_vm_ids", aSample,
			"vms_truncated", truncated,
		}
		if len(newAdvSample) > 0 {
			attrs = append(attrs, "new_advanced_vm_ids", newAdvSample)
		}
		rs.log.Warn("recovery observed known agent with incomplete inventory", attrs...)
		return
	}
	if known == nil {
		attrs := []any{
			"agent_id", recoveryClean(agentID, recoveryMaxTextLen),
			"hostname", hostname,
			"platform", platform,
			"observed_vms", observedCount,
			"untracked_vm_ids", uSample,
			"vms_truncated", truncated,
		}
		if logCompleteTransition {
			attrs = append(attrs, "inventory_transition", "incomplete_to_complete")
		}
		rs.log.Warn("recovery observed unknown agent without granting access", attrs...)
		return
	}
	attrs := []any{
		"agent_id", agentID,
		"name", known.name,
		"cert_state", certState,
		"hostname", hostname,
		"platform", platform,
		"observed_vms", observedCount,
		"untracked_vms", len(untracked),
		"ending_vms", len(ending),
		"missing_vms", len(missing),
		"advanced_vms", len(advanced),
		"advanced_vm_ids", aSample,
		"untracked_vm_ids", uSample,
		"ending_vm_ids", eSample,
		"missing_vm_ids", mSample,
		"vms_truncated", truncated,
	}
	if logCompleteTransition {
		attrs = append(attrs, "inventory_transition", "incomplete_to_complete")
	}
	if len(newAdvSample) > 0 {
		attrs = append(attrs, "new_advanced_vm_ids", newAdvSample)
	}
	if len(untracked) > 0 || len(ending) > 0 || len(advanced) > 0 {
		rs.log.Warn("recovery observed known agent drift", attrs...)
	} else {
		rs.log.Info("recovery observed known agent inventory", attrs...)
	}
}

func capStrings(list []string, limit int) ([]string, bool) {
	if len(list) > limit {
		return list[:limit], true
	}
	return list, false
}

func recoveryClean(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	n := 0
	for _, r := range s {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			continue
		}
		if n >= maxRunes {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}
