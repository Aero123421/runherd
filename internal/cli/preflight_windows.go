//go:build windows

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

// checkPreflightPrivilege checks elevation without calling service.Allowed(),
// which creates/modifies the settings directory ACL on Windows.
func checkPreflightPrivilege(_ context.Context, mode string) []preflightCheck {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return []preflightCheck{{
			Check:   "permissions",
			Status:  statusWarn,
			Problem: "not running as Administrator (read-only check only)",
			Hint:    hostPrivilegeHint("windows", preflightCommandHint(mode)),
		}}
	}
	return []preflightCheck{{
		Check:  "permissions",
		Status: statusOK,
		Detail: "Administrator",
	}}
}

const windowsProbeScript = `$ErrorActionPreference = 'Stop'
$me = [Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()
$os = Get-CimInstance -ClassName Win32_OperatingSystem
$facts = @{
    administrator = $me.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    server = $os.ProductType -ne 1
    home = $os.OperatingSystemSKU -in 98, 99, 100, 101
    service = "$((Get-Service -Name vmms -ErrorAction Ignore).Status)"
    module = Test-Path -Path "$PSHOME\Modules\Hyper-V"
    hypervisor = [bool](Get-CimInstance -ClassName Win32_ComputerSystem).HypervisorPresent
    firmware = $false
    feature = ''
    nats = @()
    nat_error = ''
}
if (-not ($facts.service -eq 'Running' -and $facts.module -and $facts.hypervisor)) {
    try {
        $facts.firmware = [bool](Get-CimInstance -ClassName Win32_Processor | Select-Object -First 1).VirtualizationFirmwareEnabled
    } catch {}
    try {
        $facts.feature = "$((Get-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V).State)"
    } catch {
        $facts.feature = ''
    }
}
if ($facts.administrator) {
    try {
        $facts.nats = @(Get-NetNat -ErrorAction Stop | ForEach-Object { @{ name = "$($_.Name)"; prefix = "$($_.InternalIPInterfaceAddressPrefix)" } })
    } catch {
        if ($_.Exception.Message -notlike '*No MSFT_NetNat objects found*') {
            $facts.nat_error = "$($_.Exception.Message)"
        }
    }
}
$facts | ConvertTo-Json -Compress -Depth 4`

func windowsPowerShellCmd(ctx context.Context, script string) *exec.Cmd {
	system, err := windows.GetSystemDirectory()
	cmd := exec.CommandContext(ctx, filepath.Join(system, `WindowsPowerShell\v1.0\powershell.exe`),
		"-NoLogo", "-NoProfile", "-NonInteractive", "-InputFormat", "None", "-OutputFormat", "Text", "-ExecutionPolicy", "Bypass", "-Command", script)
	cmd.Err = errors.Join(cmd.Err, err)
	// Strip PSMODULEPATH so launching from PowerShell 7 doesn't break Windows PowerShell 5.1 modules.
	cmd.Env = stripPSModulePath(os.Environ())
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

func windowsSubnetOverlap(subnet string) string {
	if subnet == "" {
		return ""
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	var prefixes []netip.Prefix
	for _, iface := range ifaces {
		if strings.HasPrefix(iface.Name, "vEthernet (runherd)") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			if ip, ok := netip.AddrFromSlice(ipNet.IP.To4()); ok {
				ones, _ := ipNet.Mask.Size()
				prefixes = append(prefixes, netip.PrefixFrom(ip, ones).Masked())
			}
		}
	}
	return checkSubnetOverlap(subnet, prefixes)
}

func checkPreflightVirt(ctx context.Context, cfg config.Agent, env preflightEnv) ([]preflightCheck, []api.Platform) {
	if env.arch != api.X64 {
		return evaluateWindowsFacts(windowsFacts{}, env)
	}
	pCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := windowsPowerShellCmd(pCtx, windowsProbeScript).Output()
	if err != nil {
		return evaluateWindowsFacts(windowsFacts{ProbeErr: err.Error()}, env)
	}
	var f windowsFacts
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &f); err != nil {
		return evaluateWindowsFacts(windowsFacts{ProbeErr: err.Error()}, env)
	}
	f.Subnet = cfg.Network.Subnet
	f.OverlapAddr = windowsSubnetOverlap(cfg.Network.Subnet)
	return evaluateWindowsFacts(f, env)
}
