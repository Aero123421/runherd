package agent

import (
	"context"
	"errors"
	"io"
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
