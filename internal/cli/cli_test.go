package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/client/clienttest"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/service"
)

// To stand by is no failure, except for a program that wants to see the state.
func TestStatusOfStandby(t *testing.T) {
	socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: httpjson.Handle(slog.New(slog.DiscardHandler), func(*http.Request) (any, error) {
		return nil, httpjson.Errorf(api.CodeNotLeader, "")
	})}
	go srv.Serve(l)
	defer srv.Close()
	var out strings.Builder
	c := &cli{out: &out, open: func() (*client.Client, error) { return client.Local(socket), nil }}
	cmd := c.statusCommand()
	cmd.SetContext(t.Context())
	if err := cmd.RunE(cmd, nil); err != nil || !strings.Contains(out.String(), "stands by") {
		t.Errorf("%v, %q", err, &out)
	}
	c.json = true
	if err := cmd.RunE(cmd, nil); err != client.ErrStandby {
		t.Error(err)
	}
}

// Memory need not be a whole number of GiB.
func TestSizeList(t *testing.T) {
	socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: httpjson.Handle(slog.New(slog.DiscardHandler), func(*http.Request) (any, error) {
		return []api.Size{{Name: "small", Resources: api.Resources{CPU: 2, MemoryMiB: 1536, DiskGiB: 32}}, {Name: "large", Resources: api.Resources{CPU: 32, MemoryMiB: 128 << 10, DiskGiB: 32}}}, nil
	})}
	go srv.Serve(l)
	defer srv.Close()
	var out strings.Builder
	c := &cli{out: &out, open: func() (*client.Client, error) { return client.Local(socket), nil }}
	cmd := c.sizeCommand()
	cmd.SetArgs([]string{"list"})
	if err := cmd.ExecuteContext(t.Context()); err != nil || !strings.Contains(out.String(), " 1.5 GiB ") || !strings.Contains(out.String(), " 128 GiB ") {
		t.Errorf("%v, %q", err, &out)
	}
}

func TestCPUReserveDisplay(t *testing.T) {
	var out strings.Builder
	c := &cli{out: &out}
	mixed := api.Machine{
		Name: "m1", Online: true,
		Facts:     api.Facts{Platform: api.Platform{OS: api.Linux, Arch: api.X64}, CPUs: 8, MemoryMiB: 64 << 10},
		State:     api.AgentState{Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 64 << 10}, CPURatio: 2},
		Used:      api.Resources{CPU: 20, CPUReserveMilli: 8000, MemoryMiB: 24 << 10},
		Instances: 5,
	}
	c.machines([]api.Machine{mixed})
	if got := out.String(); !strings.Contains(got, "8/8 cores (20 vCPUs)") {
		t.Errorf("machines() = %q, want reserved cores and vCPUs", got)
	}
	out.Reset()
	c.machine(mixed)
	if got := out.String(); !strings.Contains(got, "8 of 8 cores reserved (20 vCPUs)") {
		t.Errorf("machine() = %q, want reserved cores and vCPUs", got)
	}
	// Legacy machine keeps simple display.
	out.Reset()
	legacy := api.Machine{
		Name: "m2", Online: true,
		Facts:     api.Facts{Platform: api.Platform{OS: api.Linux, Arch: api.X64}, CPUs: 8, MemoryMiB: 64 << 10},
		State:     api.AgentState{Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 64 << 10}, CPURatio: 2},
		Used:      api.Resources{CPU: 4, CPUReserveMilli: 2000, MemoryMiB: 8 << 10},
		Instances: 1,
	}
	c.machines([]api.Machine{legacy})
	if got := out.String(); !strings.Contains(got, "4/16 CPUs") {
		t.Errorf("legacy machines() = %q, want 4/16 CPUs", got)
	}
	// Missing reserve field (older server) keeps simple display.
	out.Reset()
	old := legacy
	old.Used.CPUReserveMilli = 0
	c.machines([]api.Machine{old})
	if got := out.String(); !strings.Contains(got, "4/16 CPUs") {
		t.Errorf("old server machines() = %q, want 4/16 CPUs", got)
	}

	// size list shows RESERVE column when any size sets cpu_reserve.
	socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: httpjson.Handle(slog.New(slog.DiscardHandler), func(*http.Request) (any, error) {
		return []api.Size{
			{Name: "build", Resources: api.Resources{CPU: 4, CPUReserveMilli: 4000, MemoryMiB: 8 << 10, DiskGiB: 64}},
			{Name: "test", Resources: api.Resources{CPU: 4, CPUReserveMilli: 1000, MemoryMiB: 4 << 10, DiskGiB: 64}},
			{Name: "legacy", Resources: api.Resources{CPU: 4, MemoryMiB: 8 << 10, DiskGiB: 64}},
		}, nil
	})}
	go srv.Serve(l)
	defer srv.Close()
	out.Reset()
	c2 := &cli{out: &out, open: func() (*client.Client, error) { return client.Local(socket), nil }}
	cmd := c2.sizeCommand()
	cmd.SetArgs([]string{"list"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "RESERVE") || !strings.Contains(got, "auto") {
		t.Errorf("size list with reserve = %q", got)
	}
}

// Ctrl-C needs no message, but trouble does.
func TestStopped(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	for _, press := range []bool{false, true} {
		cmd := command("wait", "", cobra.NoArgs, func(ctx context.Context, _ []string) error {
			if press {
				stop()
				<-ctx.Done()
			}
			return fmt.Errorf("no answer: %w", context.Canceled)
		})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{})
		if err := cmd.ExecuteContext(ctx); errors.Is(err, errStopped) != press || err == nil {
			t.Errorf("stopped: %v, %v", press, err)
		}
	}
	in, w := io.Pipe()
	defer w.Close()
	if text, err := (&cli{in: in}).secret(ctx, "-"); !errors.Is(err, context.Canceled) {
		t.Errorf("a question that nobody answers: %q, %v", text, err)
	}
}

// A server that stands by is still waiting for its turn when it has to end. What it
// says then is no trouble, whatever it is.
func TestStoppedWhileStarting(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	trouble := errors.New("connection closed")
	for _, stopped := range []bool{false, true} {
		err := run(ctx, service.Server, config.Log{Level: "error"}, false, func(ctx context.Context, _ *slog.Logger) error {
			if stopped {
				stop()
				<-ctx.Done()
			}
			return trouble
		})
		if stopped && err != nil || !stopped && !errors.Is(err, trouble) {
			t.Errorf("stopped: %v, %v", stopped, err)
		}
	}
}

// A place for the log that is gone or closed is no reason not to run.
func TestRunWithoutLogFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ran := false
	err := run(t.Context(), service.Server, config.Log{Level: "info", File: filepath.Join(file, "server.log")}, false, func(context.Context, *slog.Logger) error {
		ran = true
		return nil
	})
	if err != nil || !ran {
		t.Errorf("ran: %v, %v", ran, err)
	}
}

// Many computers at home have 8 GB of memory, of which the system shows a bit less.
func TestSizesOfSmallComputers(t *testing.T) {
	var sizes []api.Size
	defaults := config.DefaultSizes()
	for _, name := range slices.Sorted(maps.Keys(defaults)) {
		s := defaults[name]
		sizes = append(sizes, api.Size{Name: name, Platform: s.Platform(), Resources: s.Resources()})
	}
	linux, arm, mac := api.Platform{OS: api.Linux, Arch: api.X64}, api.Platform{OS: api.Linux, Arch: api.ARM64}, api.Platform{OS: api.MacOS, Arch: api.ARM64}
	for name, tt := range map[string]struct {
		memory      int64 // MiB
		guests      []api.Platform
		fit, others string
	}{
		"PC":     {7840, []api.Platform{linux}, "runherd-linux-small", "runherd-linux runherd-linux-large runherd-linux-medium"},
		"Mac":    {8192, []api.Platform{mac, arm}, "runherd-linux-arm64-small runherd-macos-small", "runherd-linux-arm64 runherd-macos"},
		"laptop": {15800, []api.Platform{linux}, "runherd-linux runherd-linux-small", "runherd-linux-large runherd-linux-medium"},
	} {
		most := hostinfo.Room(hostinfo.Info{CPUs: 8, MemoryMiB: tt.memory}, config.Limits{}, hostinfo.Disk{Total: 250 << 30, Free: 150 << 30})
		fit, others := split(api.Facts{Backends: []api.BackendFacts{{Guests: tt.guests}}}, most, sizes, nil)
		names := func(sizes []api.Size) string {
			var out []string
			for _, s := range sizes {
				out = append(out, s.Name)
			}
			return strings.Join(out, " ")
		}
		if names(fit) != tt.fit || names(others) != tt.others || !strings.Contains(others[0].Problem, "of memory for jobs") {
			t.Errorf("%s: %s fit, others: %+v", name, names(fit), others)
		}
	}
	riscV := api.Facts{Backends: []api.BackendFacts{{Guests: []api.Platform{{OS: api.Linux, Arch: "riscv64"}}}}}
	if fit, others := split(riscV, api.Resources{}, sizes, nil); len(fit) > 0 || len(others) != len(sizes) {
		t.Errorf("a machine that suits none of the sizes hears of %d, %d", len(fit), len(others))
	}
}

func TestSplitGPUSizes(t *testing.T) {
	linux := api.Platform{OS: api.Linux, Arch: "amd64"}
	facts := api.Facts{Backends: []api.BackendFacts{{Guests: []api.Platform{linux}}}}
	room := api.Resources{CPU: 4, MemoryMiB: 8192, DiskGiB: 1}
	sizes := []api.Size{
		{Name: "cpu", Platform: linux},
		{Name: "any", Platform: linux, GPU: api.GPURequest{Count: 1}},
		{Name: "rtx", Platform: linux, GPU: api.GPURequest{Class: "rtx", Count: 1}, Resources: api.Resources{DiskGiB: 32}},
	}
	for _, tc := range []struct {
		gpus map[string]int
		want int
	}{{nil, 1}, {map[string]int{"other": 1}, 2}, {map[string]int{"rtx": 1}, 3}} {
		fit, others := split(facts, room, sizes, tc.gpus)
		if len(fit) != tc.want || len(others) != len(sizes)-tc.want {
			t.Fatalf("GPUs %v: got fit %+v, others %+v", tc.gpus, fit, others)
		}
		for _, s := range others {
			if !strings.Contains(s.Problem, "GPU") {
				t.Errorf("missing GPU diagnostic for %+v", s)
			}
		}
	}
}

// Ctrl+C ends a command that waits for a token.
func TestSecretInterrupted(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if text, err := (&cli{in: r}).secret(ctx, "-"); err == nil {
		t.Errorf("got %q", text)
	}
}
