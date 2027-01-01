package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/vm"
)

// TestCrowd opens more connections than a VM may have.
func TestCrowd(t *testing.T) {
	s := httptest.NewUnstartedServer(http.NotFoundHandler())
	s.Config.ConnState = (&crowd{open: map[string]int{}}).watch
	s.Start()
	defer s.Close()
	dial := func() net.Conn {
		t.Helper()
		c, err := net.Dial("tcp", s.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	// works reports whether the server answers on c.
	works := func(c net.Conn) bool {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			return false
		}
		n, err := c.Read(make([]byte, 16))
		if err != nil && errors.Is(err, net.ErrClosed) {
			t.Fatal(err)
		}
		return n > 0
	}
	var all []net.Conn
	for range guestConnections {
		all = append(all, dial())
	}
	if !works(all[0]) || !works(all[len(all)-1]) {
		t.Error("the server does not answer on a connection that is allowed")
	}
	if works(dial()) {
		t.Error("there is no limit")
	}
	all[0].Close()
	for deadline := time.Now().Add(5 * time.Second); !works(dial()); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a connection that has ended still counts")
		}
	}
}

// volumes has every volume, on a hypervisor that can attach only one.
type volumes struct {
	Cache
	vm.Backend
	attached []vm.Disk
}

func (*volumes) PrepareVolume(_ context.Context, _ string, r api.AttachRequest) (api.AttachResponse, string, func(bool), error) {
	return api.AttachResponse{Hit: true, MatchedKey: r.Key, Serial: r.Key}, "/cache/" + r.Key, func(bool) {}, nil
}

func (v *volumes) Attach(_ context.Context, _ string, d vm.Disk) error {
	if len(v.attached) > 0 {
		return vm.ErrUnsupported
	}
	v.attached = append(v.attached, d)
	return nil
}

func TestAttach(t *testing.T) {
	v := &volumes{}
	a, i := &Agent{Options: Options{Backend: v}}, &instance{attached: map[string]bool{}}
	attach := func(key string) (any, error) {
		return a.attach(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"key": "`+key+`"}`)), i)
	}
	if _, err := attach("one"); !httpjson.IsCode(err, api.CodeUnsupported) {
		t.Error("without a cache the VM is told", err)
	}
	a.Cache = v
	for range 2 {
		if r, err := attach("one"); err != nil || r.(api.AttachResponse).Serial != "one" {
			t.Errorf("got %+v, %v", r, err)
		}
	}
	if _, err := attach("two"); !httpjson.IsCode(err, api.CodeUnsupported) || len(i.attached) != 1 {
		t.Errorf("once no more disks fit, the VM is told %v; it has %v", err, i.attached)
	}
	if len(v.attached) != 1 || v.attached[0] != (vm.Disk{Serial: "one", Path: "/cache/one"}) {
		t.Errorf("attached %+v", v.attached)
	}
}

// TestHalfGiB runs a job in a VM whose memory is not a whole number of GiB.
func TestHalfGiB(t *testing.T) {
	a := &Agent{}
	i := &instance{record: record{Spec: api.InstanceSpec{Size: "small", Resources: api.Resources{CPU: 2, MemoryMiB: 1536}}}}
	resp, err := a.jobCompleted(post(`{"peak_memory_mib": 1434}`), i)
	if err != nil {
		t.Fatal(err)
	}
	got := append(a.banner(i), resp.(api.JobCompletedResponse).Lines...)
	want := []string{
		"Runherd: small with 2 CPUs and 1.5 GiB of memory, started for this job only.",
		"Runherd: the job used up to 1.4 of 1.5 GiB of memory.",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the job's log says %q", got)
	}
}

func TestAvgCPUReporting(t *testing.T) {
	a := &Agent{Log: slog.New(slog.DiscardHandler)}
	withReserve := &instance{record: record{Spec: api.InstanceSpec{
		Size:      "test",
		Resources: api.Resources{CPU: 4, CPUReserveMilli: 2000, MemoryMiB: 4096},
	}}}
	withReserve.Status.Job = &api.JobReport{Repository: "org/repo"}
	legacy := &instance{record: record{Spec: api.InstanceSpec{
		Size:      "legacy",
		Resources: api.Resources{CPU: 4, MemoryMiB: 4096},
	}}}
	legacy.Status.Job = &api.JobReport{Repository: "org/repo"}

	resp, err := a.jobCompleted(post(`{"peak_memory_mib": 1024, "avg_cpu_milli": 800}`), withReserve)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Runherd: the job used up to 1.0 of 4 GiB of memory.",
		"Runherd: the job used 0.8 CPUs on average (4 allocated, 2.0 reserved).",
	}
	if got := resp.(api.JobCompletedResponse).Lines; !slices.Equal(got, want) {
		t.Errorf("with reserve lines = %q, want %q", got, want)
	}

	resp, err = a.jobCompleted(post(`{"peak_memory_mib": 0, "avg_cpu_milli": 800}`), legacy)
	if err != nil {
		t.Fatal(err)
	}
	wantLegacy := []string{
		"Runherd: the job used 0.8 CPUs on average (4 allocated).",
	}
	if got := resp.(api.JobCompletedResponse).Lines; !slices.Equal(got, wantLegacy) {
		t.Errorf("legacy lines = %q, want %q", got, wantLegacy)
	}

	// Missing / unsupported observation emits no CPU line.
	resp, err = a.jobCompleted(post(`{"peak_memory_mib": 0, "avg_cpu_milli": 0}`), withReserve)
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.(api.JobCompletedResponse).Lines; len(got) != 0 {
		t.Errorf("zero avg_cpu_milli emitted %q, want none", got)
	}

	// exited stores AvgCPUMilli and clamps negative values to 0.
	if _, err := a.exited(post(`{"exit_code": 0, "peak_memory_mib": 512, "avg_cpu_milli": 1250}`), withReserve); err != nil {
		t.Fatal(err)
	}
	if withReserve.Status.Result == nil || withReserve.Status.Result.AvgCPUMilli != 1250 {
		t.Errorf("result = %+v, want AvgCPUMilli=1250", withReserve.Status.Result)
	}
	if _, err := a.exited(post(`{"exit_code": 0, "avg_cpu_milli": -5}`), legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Status.Result == nil || legacy.Status.Result.AvgCPUMilli != 0 {
		t.Errorf("negative avg_cpu_milli result = %+v, want AvgCPUMilli=0", legacy.Status.Result)
	}

	for milli, wantStr := range map[int]string{
		250:  "0.25",
		500:  "0.5",
		1000: "1.0",
		1500: "1.5",
		2000: "2.0",
	} {
		if got := formatCores(milli); got != wantStr {
			t.Errorf("formatCores(%d) = %q, want %q", milli, got, wantStr)
		}
	}
}
