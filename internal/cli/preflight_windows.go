//go:build windows

package cli

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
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
$facts | ConvertTo-Json -Compress`

func checkPreflightVirt(ctx context.Context, _ config.Agent, _ preflightEnv) ([]preflightCheck, []api.Platform) {
	pCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pCtx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", windowsProbeScript)
	out, err := cmd.Output()
	if err != nil {
		return evaluateWindowsFacts(windowsFacts{ProbeErr: err.Error()})
	}
	var f windowsFacts
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &f); err != nil {
		return evaluateWindowsFacts(windowsFacts{ProbeErr: err.Error()})
	}
	return evaluateWindowsFacts(f)
}
