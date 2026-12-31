package hyperv

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, os.NewSyscallError("CreateJobObject", err)
	}
	// Windows closes the handle when the agent ends (or when the session ends).
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
		LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
	}}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, os.NewSyscallError("SetInformationJobObject", err)
	}
	return job, nil
}

// New returns the backend for this machine.
func New(o Options) (*Backend, error) {
	job, err := newKillOnCloseJob()
	if err != nil {
		return nil, err
	}
	b, err := newBackend(o, &thisMachine{job: job})
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	return b, nil
}

type thisMachine struct {
	mu  sync.Mutex
	job windows.Handle
}

func (m *thisMachine) Close() error {
	m.mu.Lock()
	job := m.job
	m.job = 0
	m.mu.Unlock()
	if job == 0 || job == windows.InvalidHandle {
		return nil
	}
	return os.NewSyscallError("CloseHandle", windows.CloseHandle(job))
}

func (m *thisMachine) bind(p *os.Process) (func() error, error) {
	m.mu.Lock()
	job := m.job
	if job == 0 || job == windows.InvalidHandle {
		m.mu.Unlock()
		return nil, errors.New("Hyper-V backend is closed")
	}
	var err error
	if e := p.WithHandle(func(h uintptr) { err = windows.AssignProcessToJobObject(job, windows.Handle(h)) }); e != nil {
		m.mu.Unlock()
		return nil, e
	}
	m.mu.Unlock()
	if err != nil {
		return nil, os.NewSyscallError("AssignProcessToJobObject", err)
	}
	// Use a nested per-session job so terminating a hung PowerShell worker also
	// terminates any descendants holding its pipes. Fall back to killing the worker
	// directly if nested jobs are unavailable on this host.
	sessionJob, err := newKillOnCloseJob()
	if err != nil {
		return nil, nil
	}
	var assignErr error
	if e := p.WithHandle(func(h uintptr) { assignErr = windows.AssignProcessToJobObject(sessionJob, windows.Handle(h)) }); e != nil || assignErr != nil {
		_ = windows.CloseHandle(sessionJob)
		return nil, nil
	}
	var once sync.Once
	return func() error {
		var termErr error
		once.Do(func() {
			termErr = errors.Join(
				os.NewSyscallError("TerminateJobObject", windows.TerminateJobObject(sessionJob, 1)),
				os.NewSyscallError("CloseHandle", windows.CloseHandle(sessionJob)),
			)
		})
		return termErr
	}, nil
}

// bootstrap is the command that the PowerShell processes start with. The script
// comes in the first line of standard input and not from a file, so that nobody can
// change it on the way and policies about script files do not matter.
const bootstrap = `$in = [IO.StreamReader]::new([Console]::OpenStandardInput(), [Text.UTF8Encoding]::new($false)); ` +
	`. ([ScriptBlock]::Create((ConvertFrom-Json ($in.ReadLine())).script))`

func (*thisMachine) powershell() *exec.Cmd {
	system, err := windows.GetSystemDirectory()
	cmd := exec.Command(filepath.Join(system, `WindowsPowerShell\v1.0\powershell.exe`),
		"-NoLogo", "-NoProfile", "-NonInteractive", "-InputFormat", "None", "-OutputFormat", "Text", "-ExecutionPolicy", "Bypass", "-Command", bootstrap)
	cmd.Err = errors.Join(cmd.Err, err)
	// Started from PowerShell 7, the agent would hand on where that has its modules,
	// which Windows PowerShell cannot use.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(strings.ToUpper(v), "PSMODULEPATH=") })
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

func dnsAddr(sa windows.SocketAddress, ipv6IfIndex uint32) (netip.Addr, bool) {
	if sa.Sockaddr == nil {
		return netip.Addr{}, false
	}
	if uintptr(sa.SockaddrLength) >= unsafe.Sizeof(windows.RawSockaddrInet4{}) && sa.Sockaddr.Addr.Family == windows.AF_INET {
		sa4 := (*windows.RawSockaddrInet4)(unsafe.Pointer(sa.Sockaddr))
		return netip.AddrFrom4(sa4.Addr), true
	}
	if uintptr(sa.SockaddrLength) >= unsafe.Sizeof(windows.RawSockaddrInet6{}) && sa.Sockaddr.Addr.Family == windows.AF_INET6 {
		sa6 := (*windows.RawSockaddrInet6)(unsafe.Pointer(sa.Sockaddr))
		ip := netip.AddrFrom16(sa6.Addr).Unmap()
		if isWindowsAutoDNS(ip) {
			return netip.Addr{}, false
		}
		if ip.Is6() && ip.IsLinkLocalUnicast() {
			scope := sa6.Scope_id
			if scope == 0 {
				scope = ipv6IfIndex
			}
			if scope != 0 {
				ip = ip.WithZone(strconv.FormatUint(uint64(scope), 10))
			}
		}
		return ip, true
	}
	return netip.Addr{}, false
}

func (*thisMachine) adapters() (list []adapter, uplink int, err error) {
	var first *windows.IpAdapterAddresses
	for size := uint32(16 << 10); ; {
		buf := make([]byte, size)
		first = (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, windows.GAA_FLAG_SKIP_ANYCAST|windows.GAA_FLAG_SKIP_MULTICAST, 0, first, &size)
		if err == nil {
			break
		}
		// size says how much is needed.
		if !errors.Is(err, windows.ERROR_BUFFER_OVERFLOW) || size <= uint32(len(buf)) || size > 16<<20 {
			return nil, 0, os.NewSyscallError("GetAdaptersAddresses", err)
		}
	}
	for a := first; a != nil; a = a.Next {
		if a.OperStatus != windows.IfOperStatusUp {
			continue
		}
		out := adapter{Index: int(a.IfIndex), Name: windows.UTF16PtrToString(a.FriendlyName), MTU: int(min(a.Mtu, 1<<16))}
		out.MAC = net.HardwareAddr(slices.Clone(a.PhysicalAddress[:min(a.PhysicalAddressLength, uint32(len(a.PhysicalAddress)))]))
		for u := a.FirstUnicastAddress; u != nil; u = u.Next {
			if ip, ok := netip.AddrFromSlice(u.Address.IP()); ok && u.DadState == windows.IpDadStatePreferred {
				ip = ip.Unmap()
				if ip.Is4() {
					out.Addresses = append(out.Addresses, netip.PrefixFrom(ip, int(u.OnLinkPrefixLength)))
				}
			}
		}
		for d := a.FirstDnsServerAddress; d != nil; d = d.Next {
			if ip, ok := dnsAddr(d.Address, a.Ipv6IfIndex); ok {
				out.DNS = append(out.DNS, ip)
			}
		}
		list = append(list, out)
	}
	// This only looks at the routes. Without one to the internet there is no uplink.
	var index uint32
	if windows.GetBestInterfaceEx(&windows.SockaddrInet4{Addr: [4]byte{1, 1, 1, 1}}, &index) != nil {
		index = 0
	}
	return list, int(index), nil
}

func (*thisMachine) share(path string) error {
	// S-1-5-83-0 are all virtual machines. The list replaces the previous one, to
	// which Hyper-V may have added an entry for every VM.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;OW)(A;;GR;;;S-1-5-83-0)")
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err == nil {
		err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
			windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
	}
	if err != nil {
		return &os.PathError{Op: "set the permissions of", Path: path, Err: err}
	}
	return nil
}

func (*thisMachine) pipe(path string) (io.ReadCloser, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	// Anybody can create a pipe with this name. SECURITY_ANONYMOUS keeps its owner
	// from acting in our name.
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_ANONYMOUS, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}
