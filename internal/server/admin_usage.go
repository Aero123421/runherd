package server

import (
	"cmp"
	"context"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	defaultUsageCacheTTL = 5 * time.Second
	usageLoadTimeout     = 30 * time.Second
)

var usageWindows = map[string]time.Duration{
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
}

type usageCache struct {
	mu        sync.Mutex
	entries   map[string]cachedUsage
	inflight  map[string]*usageCall
	ttl       time.Duration
	now       func() time.Time
	scanLimit int // 0 defaults to store.MaxUsageScan
}

type cachedUsage struct {
	snap    *usageSnapshot
	expires time.Time
}

type usageCall struct {
	done chan struct{}
	snap *usageSnapshot
	err  error
}

func (c *usageCache) init() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]cachedUsage{}
	}
	if c.inflight == nil {
		c.inflight = map[string]*usageCall{}
	}
	if c.ttl <= 0 {
		c.ttl = defaultUsageCacheTTL
	}
	if c.now == nil {
		c.now = func() time.Time { return time.Now().UTC() }
	}
}

func (c *usageCache) load(ctx context.Context, window string, fn func(context.Context, time.Time) (*usageSnapshot, error)) (*usageSnapshot, error) {
	c.init()
	now := c.now().UTC()
	c.mu.Lock()
	if entry, ok := c.entries[window]; ok && now.Before(entry.expires) {
		c.mu.Unlock()
		return entry.snap, nil
	}
	if call, ok := c.inflight[window]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.snap, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &usageCall{done: make(chan struct{})}
	c.inflight[window] = call
	ttl := c.ttl
	c.mu.Unlock()

	go func() {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageLoadTimeout)
		defer cancel()
		snap, err := fn(loadCtx, now)

		c.mu.Lock()
		call.snap, call.err = snap, err
		if err == nil && snap != nil {
			c.entries[window] = cachedUsage{snap: snap, expires: now.Add(ttl)}
		}
		delete(c.inflight, window)
		close(call.done)
		c.mu.Unlock()
	}()

	select {
	case <-call.done:
		return call.snap, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type usageSnapshot struct {
	window      string
	from        time.Time
	to          time.Time
	truncated   bool
	coveredFrom time.Time
	singleHost  string
	repos       []usageRepoBucket
	gitlab      []api.UsageGitLabGroup
	overhead    api.UsageOverhead
}

type usageRepoKey struct {
	targetID  string
	host      string
	lowerRepo string
}

type usageSizeAgg struct {
	jobs         int
	vms          int
	executionMS  int64
	vmMS         int64
	billedMS     int64
	costMicros   int64
	pricedJobs   int
	unpricedJobs int
	excludedJobs int
}

type usageRepoBucket struct {
	targetID        string
	host            string
	repo            string
	latestAt        time.Time
	jobs            int
	succeededJobs   int
	failedJobs      int
	canceledJobs    int
	refusedJobs     int
	vms             int
	executionMS     int64
	vmMS            int64
	waitMS          int64
	waitCount       int
	billedMS        int64
	costMicros      int64
	unpricedJobs    int
	unpricedExecMS  int64
	excludedJobs    int
	pricingExcluded bool
	sizes           map[string]usageSizeAgg
}

type usageGitLabKey struct {
	group string
	size  string
}

type usageGitLabAgg struct {
	vms  int
	vmMS int64
}

func (a adminAPI) showUsage(r *http.Request, who auth.Identity) (any, error) {
	q := r.URL.Query()
	window := q.Get("window")
	if window == "" {
		window = "7d"
	}
	dur, ok := usageWindows[window]
	if !ok {
		return nil, httpjson.Errorf(api.CodeBadRequest, "window: 24h, 7d or 30d")
	}
	sortBy := q.Get("sort")
	if sortBy == "" {
		sortBy = "execution"
	}
	switch sortBy {
	case "execution", "vm", "jobs", "cost":
	default:
		return nil, httpjson.Errorf(api.CodeBadRequest, "sort: execution, vm, jobs or cost")
	}
	limit, err := adminNumber(q, "limit", 50, 1, 200)
	if err != nil {
		return nil, err
	}

	ctx := r.Context()
	v, err := a.view(ctx, who)
	if err != nil {
		return nil, err
	}
	snap, err := a.admin.usage.load(ctx, window, func(loadCtx context.Context, now time.Time) (*usageSnapshot, error) {
		return a.buildUsageSnapshot(loadCtx, window, now.Add(-dur), now, nil)
	})
	if err != nil {
		return nil, err
	}
	if snap.truncated && !v.everything() {
		snap, err = a.buildUsageSnapshot(ctx, window, snap.from, snap.to, v)
		if err != nil {
			return nil, err
		}
	}
	return a.filterUsage(snap, v, sortBy, int(limit)), nil
}

func viewScopeTerms(v *adminView) (targetIDs, repos, accounts []string) {
	targetIDs = make([]string, 0, len(v.targets))
	for id := range v.targets {
		targetIDs = append(targetIDs, id)
	}
	for _, name := range v.who.Targets {
		if strings.Contains(name, "/") {
			repos = append(repos, name)
		} else if name != "" {
			accounts = append(accounts, name)
		}
	}
	return targetIDs, repos, accounts
}

func (a adminAPI) buildUsageSnapshot(ctx context.Context, window string, from, to time.Time, scope *adminView) (*usageSnapshot, error) {
	targets, err := a.db.Targets(ctx)
	if err != nil {
		return nil, err
	}
	targetHost := make(map[string]string, len(targets))
	hostSet := map[string]bool{}
	for _, t := range targets {
		h := targetOriginHost(t.URL)
		targetHost[t.ID] = h
		if h != "" && (t.Kind == "github" || t.Kind == "") {
			hostSet[h] = true
		}
	}
	var singleHost string
	if len(hostSet) == 1 {
		for h := range hostSet {
			singleHost = h
		}
	}

	maxJob := max(a.cfg.Jobs.MaxDuration.D(), 24*time.Hour)
	createdFrom := from.Add(-maxJob - 25*time.Hour)
	if clamp := to.Add(-31 * 24 * time.Hour); createdFrom.Before(clamp) {
		createdFrom = clamp
	}

	scanLimit := a.admin.usage.scanLimit
	if scanLimit <= 0 {
		scanLimit = store.MaxUsageScan
	}

	var (
		jobs        []store.UsageJob
		jobsTrunc   bool
		jobsCovered time.Time
		instances   []store.UsageInstance
		instTrunc   bool
		instCovered time.Time
	)
	if scope != nil && !scope.everything() {
		targetIDs, repos, accounts := viewScopeTerms(scope)
		jobs, jobsTrunc, jobsCovered, err = a.db.UsageJobsFor(ctx, from, to, scanLimit, targetIDs, repos, accounts)
		if err != nil {
			return nil, err
		}
		instances, instTrunc, instCovered, err = a.db.UsageInstancesFor(ctx, createdFrom, to, scanLimit, targetIDs, repos, accounts)
		if err != nil {
			return nil, err
		}
	} else {
		jobs, jobsTrunc, jobsCovered, err = a.db.UsageJobs(ctx, from, to, scanLimit)
		if err != nil {
			return nil, err
		}
		instances, instTrunc, instCovered, err = a.db.UsageInstances(ctx, createdFrom, to, scanLimit)
		if err != nil {
			return nil, err
		}
	}

	snap := &usageSnapshot{
		window:     window,
		from:       from,
		to:         to,
		truncated:  jobsTrunc || instTrunc,
		singleHost: singleHost,
	}
	if jobsTrunc && instTrunc {
		if jobsCovered.After(instCovered) {
			snap.coveredFrom = jobsCovered
		} else {
			snap.coveredFrom = instCovered
		}
	} else if jobsTrunc {
		snap.coveredFrom = jobsCovered
	} else if instTrunc {
		snap.coveredFrom = instCovered
	}

	byID := make(map[string]*store.UsageInstance, len(instances))
	for i := range instances {
		byID[instances[i].ID] = &instances[i]
	}
	// Completed jobs may still reference running/ending VMs (not in the gone
	// scan) or older VMs outside createdFrom/scanLimit. Check the in-memory
	// fleet first, then fetch remaining IDs in bounded chunks.
	var missingIDs []string
	seenMissing := map[string]bool{}
	for _, job := range jobs {
		if job.InstanceID == "" || byID[job.InstanceID] != nil || seenMissing[job.InstanceID] {
			continue
		}
		seenMissing[job.InstanceID] = true
		if live, ok := a.fleet.Instance(job.InstanceID); ok {
			ui := store.UsageInstanceFromStore(live)
			byID[ui.ID] = &ui
			continue
		}
		missingIDs = append(missingIDs, job.InstanceID)
	}
	if len(missingIDs) > 0 {
		extra, err := a.db.UsageInstancesByIDs(ctx, missingIDs)
		if err != nil {
			return nil, err
		}
		for i := range extra {
			byID[extra[i].ID] = &extra[i]
		}
	}

	jobsByID := make(map[string]*store.UsageJob, len(jobs))
	for i := range jobs {
		jobsByID[jobs[i].ID] = &jobs[i]
	}
	consumed := make(map[string]bool, len(jobs))
	repoMap := map[usageRepoKey]*usageRepoBucket{}
	gitlabMap := map[usageGitLabKey]usageGitLabAgg{}
	var warmIdleMS, unassignedVMMS int64
	var unassignedVMs, failedBeforeJobVMs int

	pricing := a.cfg.Pricing
	pricingEnabled := pricing.Enabled()

	getBucket := func(targetID, repo string, at time.Time) *usageRepoBucket {
		host := targetHost[targetID]
		key := usageRepoKey{targetID: targetID, host: host, lowerRepo: strings.ToLower(repo)}
		b := repoMap[key]
		if b == nil {
			b = &usageRepoBucket{
				targetID:        targetID,
				host:            host,
				repo:            repo,
				latestAt:        at,
				pricingExcluded: pricingEnabled && pricing.ExcludesRepo(repo),
				sizes:           map[string]usageSizeAgg{},
			}
			repoMap[key] = b
		} else if at.After(b.latestAt) || (at.Equal(b.latestAt) && repo < b.repo) {
			b.repo = repo
			b.latestAt = at
		}
		return b
	}

	addSize := func(b *usageRepoBucket, size string, delta usageSizeAgg) {
		cur := b.sizes[size]
		cur.jobs += delta.jobs
		cur.vms += delta.vms
		cur.executionMS += delta.executionMS
		cur.vmMS += delta.vmMS
		cur.billedMS += delta.billedMS
		cur.costMicros = satAdd(cur.costMicros, delta.costMicros)
		cur.pricedJobs += delta.pricedJobs
		cur.unpricedJobs += delta.unpricedJobs
		cur.excludedJobs += delta.excludedJobs
		b.sizes[size] = cur
	}

	for _, job := range jobs {
		var vm *store.UsageInstance
		if job.InstanceID != "" {
			if found, ok := byID[job.InstanceID]; ok {
				vm = found
				consumed[found.ID] = true
			}
		}

		targetID := job.TargetID
		if targetID == "" && vm != nil {
			targetID = vm.TargetID
		}
		sizeName := job.Label
		if sizeName == "" && vm != nil {
			sizeName = vm.Size
		}

		b := getBucket(targetID, job.Repo, job.FinishedAt)

		if vm != nil && vm.Refused != "" {
			b.refusedJobs++
			if !vm.PlacedAt.IsZero() {
				bootMS, idleMS, activeMS := partitionVM(*vm)
				if bootMS+idleMS+activeMS > 0 {
					warmIdleMS += idleMS
					unassignedVMMS += bootMS + activeMS
					unassignedVMs++
				}
			}
			continue
		}

		started := (vm != nil && !vm.StartedAt.IsZero()) || !job.StartedAt.IsZero()
		if !started {
			b.canceledJobs++
			if vm != nil && !vm.PlacedAt.IsZero() {
				bootMS, idleMS, activeMS := partitionVM(*vm)
				if bootMS+idleMS+activeMS > 0 {
					b.vms++
					b.vmMS += bootMS + activeMS
					warmIdleMS += idleMS
					addSize(b, sizeName, usageSizeAgg{vms: 1, vmMS: bootMS + activeMS})
				}
			}
			continue
		}

		b.jobs++
		switch strings.ToLower(job.Result) {
		case "succeeded", "success":
			b.succeededJobs++
		case "failed", "failure", "timed_out", "timeout":
			b.failedJobs++
		case "canceled", "cancelled", "stopped":
			b.canceledJobs++
		}

		var execMS int64
		var execKnown bool
		if vm != nil && !vm.StartedAt.IsZero() && !vm.FinishedAt.IsZero() && !vm.FinishedAt.Before(vm.StartedAt) {
			execMS = intervalMS(vm.StartedAt, vm.FinishedAt)
			execKnown = true
		} else if !job.StartLocal && job.Result != "gone" && !job.StartedAt.IsZero() && !job.FinishedAt.IsZero() && !job.FinishedAt.Before(job.StartedAt) {
			execMS = intervalMS(job.StartedAt, job.FinishedAt)
			execKnown = true
		}

		var waitMS int64
		var waitCount int
		if !job.StartLocal && !job.StartedAt.IsZero() && !job.QueuedAt.IsZero() && !job.StartedAt.Before(job.QueuedAt) {
			waitMS = intervalMS(job.QueuedAt, job.StartedAt)
			waitCount = 1
		}

		var vmDedicatedMS int64
		var vmCount int
		if vm != nil && !vm.PlacedAt.IsZero() {
			bootMS, idleMS, activeMS := partitionVM(*vm)
			if bootMS+idleMS+activeMS > 0 {
				vmDedicatedMS = bootMS + activeMS
				vmCount = 1
				warmIdleMS += idleMS
			}
		}

		var billedMS, costMicros int64
		var pricedCount, unpricedCount, excludedCount int
		if pricingEnabled {
			if b.pricingExcluded {
				b.excludedJobs++
				excludedCount = 1
			} else if rate, hasRate := pricing.Rates[sizeName]; !hasRate {
				b.unpricedJobs++
				b.unpricedExecMS += execMS
				unpricedCount = 1
			} else if !execKnown {
				b.unpricedJobs++
				unpricedCount = 1
			} else if bm, cm, ok := pricing.BillJob(execMS, rate); ok {
				billedMS, costMicros = bm, cm
				pricedCount = 1
			} else {
				b.unpricedJobs++
				b.unpricedExecMS += execMS
				unpricedCount = 1
			}
		}

		b.vms += vmCount
		b.executionMS += execMS
		b.vmMS += vmDedicatedMS
		b.waitMS += waitMS
		b.waitCount += waitCount
		b.billedMS += billedMS
		b.costMicros = satAdd(b.costMicros, costMicros)
		addSize(b, sizeName, usageSizeAgg{
			jobs:         1,
			vms:          vmCount,
			executionMS:  execMS,
			vmMS:         vmDedicatedMS,
			billedMS:     billedMS,
			costMicros:   costMicros,
			pricedJobs:   pricedCount,
			unpricedJobs: unpricedCount,
			excludedJobs: excludedCount,
		})
	}

	// Process unmatched ended VMs whose end timestamp falls inside [from, to].
	for i := range instances {
		vm := instances[i]
		if vm.State != api.InstanceGone || consumed[vm.ID] || vm.PlacedAt.IsZero() {
			continue
		}
		end := vmEndTime(vm)
		if end.IsZero() || end.Before(from) || end.After(to) {
			continue
		}
		switch vm.Purpose {
		case api.PurposeWarm:
			warmIdleMS += intervalMS(vm.PlacedAt, end)
			unassignedVMs++
		case api.PurposeGitLab:
			key := usageGitLabKey{group: vm.Group, size: vm.Size}
			agg := gitlabMap[key]
			agg.vms++
			agg.vmMS += intervalMS(vm.PlacedAt, end)
			gitlabMap[key] = agg
		case api.PurposeGitHub:
			repo := vm.Repository
			targetID := vm.TargetID
			if repo == "" && vm.Refused == "" && vm.JobID != "" {
				if j := jobsByID[vm.JobID]; j != nil {
					repo = j.Repo
					if targetID == "" {
						targetID = j.TargetID
					}
				}
			}
			bootMS, idleMS, activeMS := partitionVM(vm)
			if repo != "" && vm.Refused == "" {
				b := getBucket(targetID, repo, end)
				b.vms++
				b.vmMS += bootMS + activeMS
				warmIdleMS += idleMS
				addSize(b, vm.Size, usageSizeAgg{vms: 1, vmMS: bootMS + activeMS})
			} else {
				warmIdleMS += idleMS
				unassignedVMMS += bootMS + activeMS
				unassignedVMs++
				if vm.Failed {
					failedBeforeJobVMs++
				}
			}
		}
	}

	snap.repos = make([]usageRepoBucket, 0, len(repoMap))
	for _, b := range repoMap {
		snap.repos = append(snap.repos, *b)
	}
	snap.gitlab = make([]api.UsageGitLabGroup, 0, len(gitlabMap))
	for k, agg := range gitlabMap {
		snap.gitlab = append(snap.gitlab, api.UsageGitLabGroup{
			Group:     k.group,
			Size:      k.size,
			VMs:       agg.vms,
			VMSeconds: msToSeconds(agg.vmMS),
		})
	}
	slices.SortFunc(snap.gitlab, func(a, b api.UsageGitLabGroup) int {
		return cmp.Or(
			cmp.Compare(b.VMSeconds, a.VMSeconds),
			cmp.Compare(strings.ToLower(a.Group), strings.ToLower(b.Group)),
			cmp.Compare(a.Size, b.Size),
		)
	})
	snap.overhead = api.UsageOverhead{
		WarmIdleSeconds:     msToSeconds(warmIdleMS),
		UnassignedVMSeconds: msToSeconds(unassignedVMMS),
		UnassignedVMs:       unassignedVMs,
		FailedBeforeJobVMs:  failedBeforeJobVMs,
	}
	return snap, nil
}

func (a adminAPI) filterUsage(snap *usageSnapshot, v *adminView, sortBy string, limit int) api.UsageResponse {
	pricing := a.cfg.Pricing
	pricingEnabled := pricing.Enabled()

	res := api.UsageResponse{
		Window:      snap.window,
		From:        snap.from,
		To:          snap.to,
		Truncated:   snap.truncated,
		CoveredFrom: snap.coveredFrom,
		Repos:       []api.UsageRepo{},
		Sizes:       []api.UsageSize{},
		GitLab:      []api.UsageGitLabGroup{},
	}
	if pricingEnabled {
		rates := make(map[string]string, len(pricing.Rates))
		for k, r := range pricing.Rates {
			rates[k] = r.String()
		}
		res.Pricing = &api.UsagePricing{
			Currency:           pricing.Currency,
			RoundToSeconds:     int64(pricing.EffectiveRoundTo() / time.Second),
			MinDurationSeconds: int64(pricing.EffectiveMinDuration() / time.Second),
			Rates:              rates,
		}
	}

	merged := map[usageRepoKey]*usageRepoBucket{}
	sizeTotals := map[string]usageSizeAgg{}
	var totalExecMS, totalVMMS, totalWaitMS, totalBilledMS, totalUnpricedExecMS, totalCost int64

	for _, b := range snap.repos {
		if !v.everything() && v.targets[b.targetID] == nil && !v.who.Sees(b.repo) {
			continue
		}
		host := b.host
		if host == "" && snap.singleHost != "" {
			host = snap.singleHost
		}
		mkey := usageRepoKey{host: host, lowerRepo: strings.ToLower(b.repo)}
		dst := merged[mkey]
		if dst == nil {
			cp := b
			cp.host = host
			cp.sizes = nil
			merged[mkey] = &cp
		} else {
			if b.latestAt.After(dst.latestAt) || (b.latestAt.Equal(dst.latestAt) && b.repo < dst.repo) {
				dst.repo = b.repo
				dst.latestAt = b.latestAt
			}
			dst.jobs += b.jobs
			dst.succeededJobs += b.succeededJobs
			dst.failedJobs += b.failedJobs
			dst.canceledJobs += b.canceledJobs
			dst.refusedJobs += b.refusedJobs
			dst.vms += b.vms
			dst.executionMS += b.executionMS
			dst.vmMS += b.vmMS
			dst.waitMS += b.waitMS
			dst.waitCount += b.waitCount
			dst.billedMS += b.billedMS
			dst.costMicros = satAdd(dst.costMicros, b.costMicros)
			dst.unpricedJobs += b.unpricedJobs
			dst.unpricedExecMS += b.unpricedExecMS
			dst.excludedJobs += b.excludedJobs
			dst.pricingExcluded = dst.pricingExcluded && b.pricingExcluded
		}
		res.Total.Jobs += b.jobs
		res.Total.SucceededJobs += b.succeededJobs
		res.Total.FailedJobs += b.failedJobs
		res.Total.CanceledJobs += b.canceledJobs
		res.Total.RefusedJobs += b.refusedJobs
		res.Total.VMs += b.vms
		totalExecMS += b.executionMS
		totalVMMS += b.vmMS
		totalWaitMS += b.waitMS
		totalBilledMS += b.billedMS
		totalCost = satAdd(totalCost, b.costMicros)
		res.Total.UnpricedJobs += b.unpricedJobs
		totalUnpricedExecMS += b.unpricedExecMS
		res.Total.ExcludedJobs += b.excludedJobs

		for sz, agg := range b.sizes {
			cur := sizeTotals[sz]
			cur.jobs += agg.jobs
			cur.vms += agg.vms
			cur.executionMS += agg.executionMS
			cur.vmMS += agg.vmMS
			cur.billedMS += agg.billedMS
			cur.costMicros = satAdd(cur.costMicros, agg.costMicros)
			cur.pricedJobs += agg.pricedJobs
			cur.unpricedJobs += agg.unpricedJobs
			cur.excludedJobs += agg.excludedJobs
			sizeTotals[sz] = cur
		}
	}
	visible := make([]usageRepoBucket, 0, len(merged))
	for _, b := range merged {
		if b.jobs == 0 && b.vms == 0 {
			continue
		}
		visible = append(visible, *b)
	}
	res.Total.Repos = len(visible)

	res.Total.ExecutionSeconds = msToSeconds(totalExecMS)
	res.Total.VMSeconds = msToSeconds(totalVMMS)
	res.Total.WaitSeconds = msToSeconds(totalWaitMS)
	if pricingEnabled {
		res.Total.BilledSeconds = msToSeconds(totalBilledMS)
		res.Total.CostMicros = totalCost
		res.Total.Cost = config.FormatCost(totalCost, pricing.Currency)
		res.Total.UnpricedExecutionSeconds = msToSeconds(totalUnpricedExecMS)
	}

	slices.SortFunc(visible, func(x, y usageRepoBucket) int {
		var primary int
		switch sortBy {
		case "vm":
			primary = cmp.Compare(y.vmMS, x.vmMS)
		case "jobs":
			primary = cmp.Compare(y.jobs, x.jobs)
		case "cost":
			if pricingEnabled {
				primary = cmp.Compare(y.costMicros, x.costMicros)
			} else {
				primary = cmp.Compare(y.executionMS, x.executionMS)
			}
		default:
			primary = cmp.Compare(y.executionMS, x.executionMS)
		}
		return cmp.Or(
			primary,
			cmp.Compare(y.executionMS, x.executionMS),
			cmp.Compare(y.vmMS, x.vmMS),
			cmp.Compare(y.jobs, x.jobs),
			cmp.Compare(strings.ToLower(x.repo), strings.ToLower(y.repo)),
			cmp.Compare(x.host, y.host),
		)
	})

	shown := min(limit, len(visible))
	res.Repos = make([]api.UsageRepo, 0, shown)
	for _, b := range visible[:shown] {
		var avgWait int64
		if b.waitCount > 0 {
			avgWait = msToSeconds(b.waitMS / int64(b.waitCount))
		}
		item := api.UsageRepo{
			Repo:             b.repo,
			Host:             b.host,
			Jobs:             b.jobs,
			FailedJobs:       b.failedJobs,
			VMs:              b.vms,
			ExecutionSeconds: msToSeconds(b.executionMS),
			VMSeconds:        msToSeconds(b.vmMS),
			AvgWaitSeconds:   avgWait,
			UnpricedJobs:     b.unpricedJobs,
			PricingExcluded:  b.pricingExcluded,
		}
		if pricingEnabled {
			item.BilledSeconds = msToSeconds(b.billedMS)
			item.CostMicros = b.costMicros
			item.Cost = config.FormatCost(b.costMicros, pricing.Currency)
		}
		res.Repos = append(res.Repos, item)
	}

	if len(visible) > shown {
		var other api.UsageTotals
		var otherExecMS, otherVMMS, otherWaitMS, otherBilledMS, otherUnpricedExecMS, otherCost int64
		for _, b := range visible[shown:] {
			other.Repos++
			other.Jobs += b.jobs
			other.SucceededJobs += b.succeededJobs
			other.FailedJobs += b.failedJobs
			other.CanceledJobs += b.canceledJobs
			other.RefusedJobs += b.refusedJobs
			other.VMs += b.vms
			otherExecMS += b.executionMS
			otherVMMS += b.vmMS
			otherWaitMS += b.waitMS
			otherBilledMS += b.billedMS
			otherCost = satAdd(otherCost, b.costMicros)
			other.UnpricedJobs += b.unpricedJobs
			otherUnpricedExecMS += b.unpricedExecMS
			other.ExcludedJobs += b.excludedJobs
		}
		other.ExecutionSeconds = msToSeconds(otherExecMS)
		other.VMSeconds = msToSeconds(otherVMMS)
		other.WaitSeconds = msToSeconds(otherWaitMS)
		if pricingEnabled {
			other.BilledSeconds = msToSeconds(otherBilledMS)
			other.CostMicros = otherCost
			other.Cost = config.FormatCost(otherCost, pricing.Currency)
			other.UnpricedExecutionSeconds = msToSeconds(otherUnpricedExecMS)
		}
		res.OtherRepos = &other
	}

	for sz, agg := range sizeTotals {
		item := api.UsageSize{
			Size:             sz,
			Jobs:             agg.jobs,
			VMs:              agg.vms,
			ExecutionSeconds: msToSeconds(agg.executionMS),
			VMSeconds:        msToSeconds(agg.vmMS),
		}
		if pricingEnabled {
			item.BilledSeconds = msToSeconds(agg.billedMS)
			item.PricedJobs = agg.pricedJobs
			item.UnpricedJobs = agg.unpricedJobs
			item.ExcludedJobs = agg.excludedJobs
			if rate, hasRate := pricing.Rates[sz]; hasRate {
				item.Priced = true
				item.Rate = rate.String()
				item.CostMicros = agg.costMicros
				item.Cost = config.FormatCost(agg.costMicros, pricing.Currency)
			}
		}
		res.Sizes = append(res.Sizes, item)
	}
	slices.SortFunc(res.Sizes, func(x, y api.UsageSize) int {
		return cmp.Or(
			cmp.Compare(y.ExecutionSeconds, x.ExecutionSeconds),
			cmp.Compare(y.VMSeconds, x.VMSeconds),
			cmp.Compare(x.Size, y.Size),
		)
	})

	for _, gl := range snap.gitlab {
		if v.everything() || (gl.Group != "" && v.who.Sees(gl.Group)) {
			res.GitLab = append(res.GitLab, gl)
		}
	}

	if v.everything() {
		ov := snap.overhead
		res.Overhead = &ov
	}
	return res
}

func formatOrigin(scheme, hostname, port string) string {
	scheme = strings.ToLower(scheme)
	host := strings.ToLower(hostname)
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]"
	}
	return scheme + "://" + host
}

func targetOriginHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Hostname() == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return formatOrigin(scheme, u.Hostname(), u.Port())
}

func parseHostFilter(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if raw != strings.TrimSpace(raw) || strings.Contains(raw, "#") {
		return "", httpjson.Errorf(api.CodeBadRequest, "host: http(s) origin URL such as https://github.com")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Hostname() == "" {
		return "", httpjson.Errorf(api.CodeBadRequest, "host: http(s) origin URL such as https://github.com")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", httpjson.Errorf(api.CodeBadRequest, "host: http(s) origin URL such as https://github.com")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", httpjson.Errorf(api.CodeBadRequest, "host: http(s) origin URL such as https://github.com")
	}
	return formatOrigin(scheme, u.Hostname(), u.Port()), nil
}

func vmEndTime(vm store.UsageInstance) time.Time {
	if !vm.GoneAt.IsZero() && !vm.GoneAt.Before(vm.FinishedAt) {
		return vm.GoneAt
	}
	return vm.FinishedAt
}

func intervalMS(start, end time.Time) int64 {
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return 0
	}
	return end.Sub(start).Milliseconds()
}

func partitionVM(vm store.UsageInstance) (bootMS, idleMS, activeMS int64) {
	end := vmEndTime(vm)
	totalMS := intervalMS(vm.PlacedAt, end)
	if totalMS == 0 {
		return 0, 0, 0
	}
	ready := vm.ReadyAt
	if !ready.IsZero() {
		if ready.Before(vm.PlacedAt) {
			ready = time.Time{}
		} else if ready.After(end) {
			ready = end
		}
	}
	assigned := vm.AssignedAt
	if !assigned.IsZero() {
		if assigned.Before(vm.PlacedAt) {
			assigned = time.Time{}
		} else if assigned.After(end) {
			assigned = end
		}
	}
	if !ready.IsZero() && !assigned.IsZero() && assigned.Before(ready) {
		assigned = ready
	}
	switch {
	case !ready.IsZero() && !assigned.IsZero():
		return intervalMS(vm.PlacedAt, ready), intervalMS(ready, assigned), intervalMS(assigned, end)
	case !ready.IsZero():
		return intervalMS(vm.PlacedAt, ready), intervalMS(ready, end), 0
	case !assigned.IsZero():
		return intervalMS(vm.PlacedAt, assigned), 0, intervalMS(assigned, end)
	default:
		return totalMS, 0, 0
	}
}

func msToSeconds(ms int64) int64 {
	if ms <= 0 {
		return 0
	}
	return (ms + 500) / 1000
}

func satAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}
