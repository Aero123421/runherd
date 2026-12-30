package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"runherd/internal/config"
	"runherd/internal/private"
)

// open connects to the service manager and finds the service. The error is
// ErrNotInstalled, with a manager, when there is none.
func open(r Role) (*mgr.Mgr, *mgr.Service, error) {
	m, err := mgr.Connect()
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		err = errElevate
	}
	if err != nil {
		return nil, nil, err
	}
	s, err := m.OpenService(r.name())
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return m, nil, ErrNotInstalled
	}
	if err != nil {
		_ = m.Disconnect()
		return nil, nil, err
	}
	return m, s, nil
}

func with(r Role, fn func(*mgr.Service) error) error {
	m, s, err := open(r)
	if m != nil {
		defer m.Disconnect()
	}
	if err != nil {
		return err
	}
	defer s.Close()
	return fn(s)
}

// Allowed reports whether this person can install services, and what to do if
// not.
func Allowed() error {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return errElevate
	}
	return nil
}

var errElevate = errors.New("this needs administrator rights: open the terminal with \"Run as administrator\"")

func install(ctx context.Context, d Definition) error {
	programs := os.Getenv("ProgramFiles")
	program, err := place(filepath.Join(programs, "Runherd"), "runherd.exe", func(path string) bool {
		return strings.HasPrefix(strings.ToLower(path), strings.ToLower(programs)+`\`)
	})
	if err != nil {
		return err
	}
	m, s, err := open(d.Role)
	if m != nil {
		defer m.Disconnect()
	}
	args := append([]string{string(d.Role)}, d.Args...)
	conf := mgr.Config{
		ServiceType: windows.SERVICE_WIN32_OWN_PROCESS, StartType: mgr.StartAutomatic, ErrorControl: mgr.ErrorNormal,
		DisplayName: "Runherd " + string(d.Role), Description: "Runs CI jobs in virtual machines",
		BinaryPathName: windows.ComposeCommandLine(append([]string{program}, args...)),
	}
	if d.Role == Server {
		// An account that exists only for this service and has no rights.
		conf.ServiceStartName = `NT SERVICE\` + d.Role.name()
	}
	switch {
	case errors.Is(err, ErrNotInstalled):
		if s, err = m.CreateService(d.Role.name(), program, conf, args...); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if err := stop(ctx, s); err != nil {
			return err
		}
		if err := s.UpdateConfig(conf); err != nil {
			return err
		}
	}
	defer s.Close()
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 2 * time.Second}, {Type: mgr.ServiceRestart, Delay: 10 * time.Second}, {Type: mgr.ServiceRestart, Delay: time.Minute},
	}, 24*60*60); err != nil {
		return err
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return err
	}
	if d.Role == Server {
		// Its log is in a directory that the agent may have made for itself. It needs
		// full access, because it closes the one for its data to everybody else.
		for _, dir := range append(d.Writable, filepath.Dir(LogFile(Server))) {
			if err := private.Dir(dir); err != nil {
				return err
			}
			if _, err := output(ctx, "icacls", dir, "/grant", conf.ServiceStartName+":(OI)(CI)F"); err != nil {
				return err
			}
		}
	}
	if err := s.Start(); err != nil {
		return err
	}
	return wait(ctx, s, svc.Running)
}

func wait(ctx context.Context, s *mgr.Service, want svc.State) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		st, err := s.Query()
		if err != nil {
			return err
		}
		if st.State == want || st.State == svc.Stopped {
			return nil // settled notices one that stopped again
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the service %s does not react", s.Name)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func stop(ctx context.Context, s *mgr.Service) error {
	if _, err := s.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return err
	}
	return wait(ctx, s, svc.Stopped)
}

// Remove stops the service and forgets it. Data stays.
func Remove(ctx context.Context, r Role) error {
	return with(r, func(s *mgr.Service) error { return errors.Join(stop(ctx, s), s.Delete()) })
}

func start(ctx context.Context, r Role) error {
	return with(r, func(s *mgr.Service) error {
		if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
			return err
		}
		return wait(ctx, s, svc.Running)
	})
}

// Stop stops the service until the next boot.
func Stop(ctx context.Context, r Role) error {
	return with(r, func(s *mgr.Service) error { return stop(ctx, s) })
}

// Status asks the system about the service.
func Status(_ context.Context, r Role) (st State, err error) {
	err = with(r, func(s *mgr.Service) error {
		q, err := s.Query()
		names := map[svc.State]string{svc.Stopped: "stopped", svc.StartPending: "starting", svc.StopPending: "stopping", svc.Running: "running"}
		st = State{Installed: true, Running: q.State == svc.Running, Detail: names[q.State]}
		return err
	})
	if errors.Is(err, ErrNotInstalled) {
		return State{Detail: "not installed"}, nil
	}
	return st, err
}

// LogFile is where the service writes its log.
func LogFile(r Role) string { return filepath.Join(config.DefaultDir("logs"), string(r)+".log") }

func lastWords(_ context.Context, r Role) string { return lastLine(LogFile(r)) }

// Logs is the command that shows what the service prints.
func Logs(r Role) string { return "Get-Content -Wait -Tail 50 '" + LogFile(r) + "'" }

// Run runs fn, as a Windows service if the service manager started this process.
func Run(r Role, fn func(context.Context) error) error {
	if service, err := svc.IsWindowsService(); err != nil {
		return err
	} else if service {
		h := &handler{fn: fn}
		return errors.Join(svc.Run(r.name(), h), h.err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return fn(ctx)
}

type handler struct {
	fn  func(context.Context) error
	err error
}

// Execute implements svc.Handler.
func (h *handler) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.fn(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case h.err = <-done:
			if h.err != nil {
				return true, 1 // lets the service manager restart it
			}
			return false, 0
		case r := <-requests:
			switch r.Cmd {
			case svc.Interrogate:
				status <- r.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending, WaitHint: 10_000}
				cancel()
			}
		}
	}
}
