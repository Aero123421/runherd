package server

import (
	"context"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/store"
)

// metricsPart keeps the numbers for Prometheus. Every value of a label costs
// memory there for a long time, so jobs are not named, and repositories only
// where the configuration lists them.
type metricsPart struct {
	registry      *prometheus.Registry
	wait          *prometheus.HistogramVec // by size
	boot          *prometheus.HistogramVec // by size
	place         *prometheus.HistogramVec // by size, purpose
	assignToStart *prometheus.HistogramVec // by size
	execution     *prometheus.HistogramVec // by size
	github        *prometheus.CounterVec   // by code
}

func (m *metricsPart) open() {
	m.wait = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "runherd_job_wait_seconds", Help: "Time that GitHub jobs spent in the queue until runner assignment, using GitHub's timestamps when available.",
		Buckets: []float64{1, 2, 5, 10, 20, 30, 60, 120, 300, 600, 1800, 3600, 7200},
	}, []string{"size"})
	m.boot = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "runherd_vm_boot_seconds", Help: "Time from choosing a machine for a VM until the VM was ready.",
		Buckets: []float64{1, 2, 3, 5, 10, 15, 20, 30, 45, 60, 90, 120, 180, 300},
	}, []string{"size"})
	m.place = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "runherd_vm_place_seconds", Help: "Time from creating a VM record until it was placed on a machine (scheduler wait), on the server clock. Warm preboot VMs use purpose=warm.",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300, 600, 1800, 3600},
	}, []string{"size", "purpose"})
	m.assignToStart = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "runherd_vm_assign_to_start_seconds", Help: "Time from persisting a GitHub VM assignment (JIT runner config) until the server first observed job start (non-refused agent job report or GitHub job-started message) for that VM, on the server clock. Excludes warm-pool idle time.",
		Buckets: []float64{1, 2, 3, 5, 10, 15, 20, 30, 45, 60, 90, 120, 180, 300, 600},
	}, []string{"size"})
	m.execution = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "runherd_vm_execution_seconds", Help: "Time from observed job start until the server recorded runner exit or GitHub job completion for a GitHub VM, on the server clock. Excludes stopped and timed-out VMs.",
		Buckets: []float64{1, 5, 10, 30, 60, 120, 300, 600, 1200, 1800, 3600, 7200, 14400, 21600},
	}, []string{"size"})
	m.github = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "runherd_github_requests_total", Help: "Requests to GitHub by the class of the answer's status code, or error when there was no answer.",
	}, []string{"code"})
	for _, code := range []string{"2xx", "4xx", "5xx", "error"} {
		m.github.WithLabelValues(code) // so that the first one is seen as a change
	}
	m.registry = prometheus.NewRegistry()
	m.registry.MustRegister(m.wait, m.boot, m.place, m.assignToStart, m.execution, m.github, collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
}

// observeDuration records end-start when both timestamps are set and not inverted.
func observeDuration(h *prometheus.HistogramVec, start, end time.Time, size string) {
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return
	}
	h.WithLabelValues(size).Observe(end.Sub(start).Seconds())
}

func (m *metricsPart) observeJobWait(size string, wait time.Duration) {
	m.wait.WithLabelValues(size).Observe(max(0, wait).Seconds())
}

// observeInstance records VM stage durations from synchronous fleet save
// transitions. It runs under the fleet's lock, so it must not mutate prev or
// next, do I/O, or call back into the fleet.
//
// No registration metric (ReadyAt to AssignedAt) is emitted because claimed
// warm VMs retain their preboot ReadyAt and have no persisted ClaimedAt.
func (m *metricsPart) observeInstance(prev, next store.Instance) {
	if prev.PlacedAt.IsZero() && !next.PlacedAt.IsZero() && next.Purpose != "" {
		if !next.CreatedAt.IsZero() && !next.PlacedAt.Before(next.CreatedAt) {
			m.place.WithLabelValues(next.Size, string(next.Purpose)).Observe(next.PlacedAt.Sub(next.CreatedAt).Seconds())
		}
	}
	if prev.ReadyAt.IsZero() && !next.ReadyAt.IsZero() {
		observeDuration(m.boot, next.PlacedAt, next.ReadyAt, next.Size)
	}
	if prev.StartedAt.IsZero() && !next.StartedAt.IsZero() && next.Purpose == api.PurposeGitHub {
		observeDuration(m.assignToStart, next.AssignedAt, next.StartedAt, next.Size)
	}
	if prev.FinishedAt.IsZero() && !next.FinishedAt.IsZero() && next.Purpose == api.PurposeGitHub && (next.Result != nil || next.RunnerDone) && next.Reason == "" {
		observeDuration(m.execution, next.StartedAt, next.FinishedAt, next.Size)
	}
}

// run answers Prometheus. There is no sign-in, so only Prometheus should be able
// to reach the address.
func (m *metricsPart) run(ctx context.Context, s *Server) {
	address := s.cfg.Metrics.Listen
	if address == "" || address == "off" {
		return
	}
	m.registry.MustRegister(metricsNow{ctx, adminAPI{s}})
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{
		ErrorLog: slog.NewLogLogger(s.log.Handler(), slog.LevelWarn), ErrorHandling: promhttp.ContinueOnError, MaxRequestsInFlight: 3,
	}))
	s.admin.keep(ctx, s, "metrics", func() (net.Listener, error) {
		return (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	}, &http.Server{Handler: mux, ReadTimeout: 30 * time.Second, WriteTimeout: time.Minute})
}

// metricsNow collects what is true at the moment when Prometheus asks.
type metricsNow struct {
	ctx context.Context // of the server; Collect has no room for one
	adminAPI
}

var (
	metricsJobs         = metricsGauge("jobs", "GitHub jobs that have not finished yet.", "state", "target", "size")
	metricsOnline       = metricsGauge("machine_online", "Whether the machine is connected.", "machine")
	metricsRoomCPUs     = metricsGauge("machine_room_cpus", "CPUs that VMs may have there in total.", "machine")
	metricsUsedCPUs     = metricsGauge("machine_used_cpus", "CPUs of the VMs that are there.", "machine")
	metricsReservedCPUs = metricsGauge("machine_reserved_cpus", "Real CPU cores reserved by the VMs that are there.", "machine")
	metricsRoomMemory   = metricsGauge("machine_room_memory_bytes", "Memory that VMs may have there in total.", "machine")
	metricsUsedMemory   = metricsGauge("machine_used_memory_bytes", "Memory of the VMs that are there.", "machine")
	metricsRoomDisk     = metricsGauge("machine_room_disk_bytes", "Disk space that VMs may have there in total.", "machine")
	metricsUsedDisk     = metricsGauge("machine_used_disk_bytes", "Disk space of the VMs that are there.", "machine")
	metricsEntries      = metricsGauge("cache_entries", "Entries in the cache.")
	metricsBytes        = metricsGauge("cache_bytes", "Size of all entries in the cache.")
	metricsHits         = metricsCounter("cache_hits_total", "Lookups that found something in the cache. Starts again at midnight UTC.")
	metricsMisses       = metricsCounter("cache_misses_total", "Lookups that found nothing in the cache. Starts again at midnight UTC.")
	metricsImage        = metricsGauge("image_created_timestamp_seconds", "When the image that new VMs use was built.", "image")
	metricsDatabase     = metricsGauge("database_up", "Whether the database could be read just now. If not, jobs, cache and images are missing here.")
)

// metricsNumber is something that is looked up when Prometheus asks.
type metricsNumber struct {
	desc *prometheus.Desc
	kind prometheus.ValueType
}

func metricsGauge(name, help string, labels ...string) metricsNumber {
	return metricsNumber{prometheus.NewDesc("runherd_"+name, help, labels, nil), prometheus.GaugeValue}
}

func metricsCounter(name, help string) metricsNumber {
	return metricsNumber{prometheus.NewDesc("runherd_"+name, help, nil, nil), prometheus.CounterValue}
}

func (n metricsNumber) send(ch chan<- prometheus.Metric, value float64, labels ...string) {
	m, err := prometheus.NewConstMetric(n.desc, n.kind, value, labels...)
	if err != nil {
		m = prometheus.NewInvalidMetric(n.desc, err)
	}
	ch <- m
}

// Describe names nothing in advance, which is how a collector says that it
// depends on the moment what there is.
func (metricsNow) Describe(chan<- *prometheus.Desc) {}

func (m metricsNow) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
	defer cancel()
	for _, v := range m.fleet.Machines() {
		online, room, used := 0.0, v.State.Room, v.Used
		if v.Online {
			online = 1
		}
		metricsOnline.send(ch, online, v.Name)
		metricsRoomCPUs.send(ch, math.Floor(float64(room.CPU)*max(v.State.CPURatio, 1)), v.Name)
		metricsUsedCPUs.send(ch, float64(used.CPU), v.Name)
		metricsReservedCPUs.send(ch, float64(used.CPUReserveMilli)/1000, v.Name)
		metricsRoomMemory.send(ch, float64(room.MemoryMiB)*(1<<20), v.Name)
		metricsUsedMemory.send(ch, float64(used.MemoryMiB)*(1<<20), v.Name)
		metricsRoomDisk.send(ch, float64(room.DiskGiB)*(1<<30), v.Name)
		metricsUsedDisk.send(ch, float64(used.DiskGiB)*(1<<30), v.Name)
	}
	if err := m.stored(ctx, ch); err != nil {
		m.log.Warn("could not read the database for the metrics", "error", err)
		metricsDatabase.send(ch, 0)
		return
	}
	metricsDatabase.send(ch, 1)
}

// stored sends what the database knows.
func (m metricsNow) stored(ctx context.Context, ch chan<- prometheus.Metric) error {
	v, err := m.view(ctx, auth.Identity{})
	if err != nil {
		return err
	}
	counts, err := m.db.CountJobs(ctx)
	if err != nil {
		return err
	}
	jobs := map[[3]string]int{}
	for id, t := range v.targets {
		if t.Gone {
			continue
		}
		for _, set := range v.sets[id] {
			for _, state := range []api.JobState{api.JobQueued, api.JobAssigned, api.JobRunning} {
				jobs[[3]string{string(state), m.target(t), set.Label}] += counts[set.ID][state]
			}
		}
	}
	for labels, n := range jobs {
		metricsJobs.send(ch, float64(n), labels[:]...)
	}

	// Old days are dropped after some months, and a sum over all of them would
	// then shrink.
	entries, bytes, hits, misses, err := m.db.CacheTotals(ctx, 1)
	if err != nil {
		return err
	}
	metricsEntries.send(ch, float64(entries))
	metricsBytes.send(ch, float64(bytes))
	metricsHits.send(ch, float64(hits))
	metricsMisses.send(ch, float64(misses))

	images, err := m.db.Images(ctx)
	if err != nil {
		return err
	}
	for _, i := range images {
		if i.Active {
			metricsImage.send(ch, float64(i.CreatedAt.Unix()), i.Name)
		}
	}
	return nil
}

// target names a target. Single repositories go by their owner, unless the App's
// policy lists what it may serve, which bounds how many there can be.
func (m metricsNow) target(t *store.Target) string {
	if owner, _, ok := strings.Cut(t.Name, "/"); ok && len(m.policy(t.App).Only) == 0 {
		return owner
	}
	return t.Name
}
