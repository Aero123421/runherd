//go:build windows

package hyperv

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestScriptPureHelpersPowerShell parses script.ps1 with Windows PowerShell 5.1
// and executes its pure helper functions directly (plus Assert-NoReferencingVMFor
// and Invoke-RollbackPortRules with in-memory stubs, never calling Hyper-V).
func TestScriptPureHelpersPowerShell(t *testing.T) {
	start := strings.Index(script, "function Convert-Guid(")
	end := strings.Index(script, "\n$functions = @{")
	if start < 0 || end <= start {
		t.Fatalf("could not slice helper definitions from script.ps1: start=%d end=%d", start, end)
	}
	helpers := script[start:end]

	const psTest = `
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$reader = [IO.StreamReader]::new([Console]::OpenStandardInput(), [Text.UTF8Encoding]::new($false))
$payload = ConvertFrom-Json ($reader.ReadToEnd())

$tokens = $null
$parseErrors = $null
$null = [Management.Automation.Language.Parser]::ParseInput([string]$payload.script, [ref]$tokens, [ref]$parseErrors)
if ($parseErrors -and $parseErrors.Count -gt 0) {
    $msgs = @($parseErrors | ForEach-Object { "line $($_.Extent.StartLineNumber): $($_.Message)" })
    throw "script.ps1 parse errors: $($msgs -join '; ')"
}

. ([ScriptBlock]::Create([string]$payload.helpers))

$failures = New-Object 'System.Collections.Generic.List[string]'
function Assert-True([bool]$cond, [string]$name) {
    if (-not $cond) { $failures.Add($name) }
}
function Assert-Eq($got, $want, [string]$name) {
    if ($got -ne $want) { $failures.Add("${name}: got '$got', want '$want'") }
}
function Assert-Throws([scriptblock]$fn, [string]$substr, [string]$name) {
    $threw = $false
    $msg = ''
    try {
        & $fn
    } catch {
        $threw = $true
        $msg = $_.Exception.Message
    }
    if (-not $threw) {
        $failures.Add("${name}: expected throw containing '$substr'")
    } elseif ($substr -and ($msg -notlike "*$substr*")) {
        $failures.Add("${name}: unexpected error '$msg' (want '$substr')")
    }
}

$g1 = '11111111-2222-3333-4444-555555555555'
$g2 = '22222222-3333-4444-5555-666666666666'

# GUID normalization
Assert-Eq (Convert-Guid "  $($g1.ToUpperInvariant())  ") $g1 'Convert-Guid normalizes'
Assert-Eq (Convert-Guid '00000000-0000-0000-0000-000000000000') '' 'Convert-Guid rejects nil'
Assert-Eq (Convert-Guid 'not-a-guid') '' 'Convert-Guid rejects invalid'

# Path normalization & containment
Assert-True (Test-PathWithinDir '\\?\C:\Data\hyperv\vms\vm-1\runherd-vm-1\disk.vhdx' 'C:\Data\hyperv\vms\vm-1') 'Test-PathWithinDir nested'
Assert-True (Test-PathWithinDir 'C:\Data\hyperv\vms\vm-1' 'c:/data/hyperv/vms/vm-1/') 'Test-PathWithinDir exact'
Assert-True (-not (Test-PathWithinDir 'C:\Data\hyperv\vms\vm-10\disk.vhdx' 'C:\Data\hyperv\vms\vm-1')) 'Test-PathWithinDir rejects sibling'
Assert-True (Test-OwnedPath 'C:\Data\hyperv\vms\vm-1\runherd-vm-1' 'C:\Data\hyperv\vms\vm-1' 'runherd-vm-1') 'Test-OwnedPath child'
Assert-True (-not (Test-OwnedPath 'C:\Data\hyperv\vms\vm-1\other' 'C:\Data\hyperv\vms\vm-1' 'runherd-vm-1')) 'Test-OwnedPath rejects other'
Assert-True (Test-AnyDiskWithinDir @('C:\other\a.vhdx', '\\?\C:\Data\hyperv\vms\vm-1\disk.vhdx') 'C:\Data\hyperv\vms\vm-1' 'C:\Data\hyperv\vms\vm-1\disk.vhdx') 'Test-AnyDiskWithinDir hit'

# Notes & ownership
$note = 'runherd:v1:id=vm-1:owner=tok-1'
Assert-True (Test-NoteLine "line1$([char]13)$([char]10)$note$([char]13)$([char]10)line3" $note) 'Test-NoteLine CRLF exact'
Assert-True (-not (Test-NoteLine "${note}extra" $note)) 'Test-NoteLine rejects suffix'
Assert-True (Test-HasRunherdNote $note) 'Test-HasRunherdNote true'
Assert-True (Test-NotePrefix $note 'runherd:v1:id=vm-1:') 'Test-NotePrefix true'
Assert-Eq (Get-TargetVMId @{ name = 'runherd-vm-1' }) 'vm-1' 'Get-TargetVMId'
Assert-True (Test-VMOwnership @{ id = $g1; path = 'C:\v\vm-1'; notes = $note; disks = @() } @{ directory = 'C:\v\vm-1'; name = 'runherd-vm-1'; notes = $note; disk = 'C:\v\vm-1\disk.vhdx' }) 'Test-VMOwnership note match'
Assert-True (Test-VMOwnership @{ id = $g1; path = 'C:\v\vm-1'; notes = ''; disks = @('C:\v\vm-1\disk.vhdx') } @{ directory = 'C:\v\vm-1'; name = 'runherd-vm-1'; notes = $note; disk = 'C:\v\vm-1\disk.vhdx' }) 'Test-VMOwnership missing notes disk fallback'
Assert-True (-not (Test-VMOwnership @{ id = $g1; path = 'C:\v\vm-1'; notes = 'runherd:v1:id=other:owner=x'; disks = @('C:\v\vm-1\disk.vhdx') } @{ directory = 'C:\v\vm-1'; name = 'runherd-vm-1'; notes = ''; disk = 'C:\v\vm-1\disk.vhdx' })) 'Test-VMOwnership rejects foreign note'

# MAC normalization & ACL classification across all supported shapes
Assert-Eq (Format-NormMac '00:15:5d-01:02:03') '00155D010203' 'Format-NormMac'
Assert-Eq (Format-HyphenMac '00155D010203') '00-15-5D-01-02-03' 'Format-HyphenMac'
Assert-Eq (Format-HyphenMac 'ANY') 'ANY' 'Format-HyphenMac ANY'
Assert-Eq (Get-ManagedRemoteMac @{ Action = 'Allow'; Direction = 'Both'; RemoteMacAddress = '00-15-5d-01-02-03' }) '00155D010203' 'Get-ManagedRemoteMac cmdlet shape'
Assert-Eq (Get-ManagedRemoteMac @{ Action = 'Deny'; Direction = 'Both'; RemoteAddress = 'ANY'; IsMacAddress = $true; IsRemote = $true; RemoteAddressPrefixLength = 0 }) 'ANY' 'Get-ManagedRemoteMac acl object shape'
Assert-Eq (Get-ManagedRemoteMac @{ Action = 1; Direction = 2; RemoteAddress = 'ff-ff-ff-ff-ff-ff'; AclType = 1; Applicability = 2; RemoteAddressPrefixLength = 48 }) 'FFFFFFFFFFFF' 'Get-ManagedRemoteMac CIM shape'
Assert-Eq (Get-ManagedRemoteMac @{ Action = 'Allow'; Direction = 'Both'; RemoteAddress = '10.0.0.1'; IsMacAddress = $false; IsRemote = $true }) '' 'Get-ManagedRemoteMac rejects IP ACL'
Assert-Eq (Get-ManagedRemoteMac @{ Action = 'Allow'; Direction = 'Both'; RemoteMacAddress = '00-15-5d-01-02-03'; RemoteIPAddress = '10.0.0.1' }) '' 'Get-ManagedRemoteMac rejects IP+MAC'
Assert-Eq (Get-ManagedRemoteMac @{ Action = 'Meter'; Direction = 'Both'; RemoteMacAddress = '00-15-5d-01-02-03' }) '' 'Get-ManagedRemoteMac rejects Meter'
Assert-Eq (Get-ManagedRemoteMac @{ Action = 'Allow'; Direction = 'Both'; RemoteMacAddress = '00-15-5d-01-02-03'; IsTemplate = $true }) '' 'Get-ManagedRemoteMac rejects template'
Assert-Eq (Get-ManagedRemoteMac @{ Action = 'Allow'; Direction = 'Both'; RemoteMacAddress = '00-15-5d-01-02-03'; LocalMacAddress = '00-15-5d-00-00-01' }) '' 'Get-ManagedRemoteMac rejects local MAC'
Assert-Eq (Get-ManagedRemoteMac @{ Action = 'Allow'; Direction = 'Both'; RemoteMacAddress = '00-15-5d-01-02-03'; RemoteAddressPrefixLength = 24 }) '' 'Get-ManagedRemoteMac rejects masked MAC'
Assert-True (Test-MacAclCovers @{ Action = 'Allow'; Direction = 'Both'; RemoteMacAddress = '00:15:5d:01:02:03' } '00-15-5D-01-02-03' 'Inbound' 'Allow') 'Test-MacAclCovers'
Assert-True (Test-MacAclRequired @{ Action = 'Allow'; Direction = 'Both'; RemoteMacAddress = '00-15-5d-01-02-03' } @{ '00155D010203|Inbound|Allow' = $true; '00155D010203|Outbound|Allow' = $true }) 'Test-MacAclRequired both dirs'
Assert-True (-not (Test-MacAclRequired @{ Action = 'Allow'; Direction = 'Both'; RemoteMacAddress = '00-15-5d-01-02-03' } @{ '00155D010203|Inbound|Allow' = $true })) 'Test-MacAclRequired rejects extra dir'

# Deny-all guard rules & weights
$guards = @(
    @{ Weight = 65535; Action = 2; Direction = 1; RemoteIPAddress = '0.0.0.0/0'; Stateful = $false; LocalIPAddress = 'ANY'; LocalPort = ''; RemotePort = $null; Protocol = 'ANY' },
    @{ Weight = 65534; Action = 2; Direction = 2; RemoteIPAddress = '0.0.0.0/0'; Stateful = $false },
    @{ Weight = 65533; Action = 2; Direction = 1; RemoteIPAddress = '::/0'; Stateful = $false },
    @{ Weight = 65532; Action = 2; Direction = 2; RemoteIPAddress = '::/0'; Stateful = $false }
)
Assert-True (Test-GuardCoverage $guards 64999) 'Test-GuardCoverage full'
Assert-True (-not (Test-GuardCoverage $guards 65532)) 'Test-GuardCoverage minWeight enforced'
Assert-True (-not (Test-DenyAllGuardRule @{ Weight = 65535; Action = 2; Direction = 1; RemoteIPAddress = '0.0.0.0/0'; Stateful = $true })) 'Test-DenyAllGuardRule rejects stateful'
$picked = @(Select-GuardWeights @(@{ Weight = 65535 }, @{ Weight = 65533 }) 64999)
Assert-Eq ($picked -join ',') '65534,65532,65531,65530' 'Select-GuardWeights skips used'

# Get-NewPortRules & Invoke-RollbackPortRules (M61)
$oldKeys = @{ 'old-1' = $true }
$afterAdd = @(
    @{ InstanceID = 'old-1'; Weight = 2999 },
    @{ InstanceID = 'new-1'; Weight = 2999 },
    @{ InstanceID = 'new-2'; Weight = 2998 },
    @{ InstanceID = 'out-of-range'; Weight = 1999 },
    @{ __PATH = 'path-only'; Weight = 2997 }
)
$newRules = @(Get-NewPortRules $afterAdd $oldKeys 2997 2999)
Assert-Eq $newRules.Count 3 'Get-NewPortRules count'
Assert-Eq (Get-PortRuleKey $newRules[2]) 'path-only' 'Get-PortRuleKey falls back to __PATH'

$script:removed = @()
function Remove-PortRuleWithRetry($service, $port, $targets, [int]$maxAttempts = 3) {
    $script:removed = @($targets)
    if ($script:failRollback) { throw 'remove denied' }
}
$script:failRollback = $false
Assert-True ($null -eq (Invoke-RollbackPortRules $null $null $newRules)) 'Invoke-RollbackPortRules success'
Assert-Eq $script:removed.Count 3 'Invoke-RollbackPortRules targets'
$script:failRollback = $true
$rbErr = Invoke-RollbackPortRules $null $null $newRules
Assert-True ($null -ne $rbErr -and $rbErr.Exception.Message -eq 'remove denied') 'Invoke-RollbackPortRules returns error'

# Assert-NoReferencingVMFor (H-04) with in-memory stubs
$script:fakeVMs = @()
function Get-AllVMs { return $script:fakeVMs }
function Get-VMInfoIfPresent($cs) { return $cs }
$target = @{ id = $g1; name = 'runherd-vm-1'; directory = 'C:\v\vm-1'; disk = 'C:\v\vm-1\disk.vhdx'; notes = $note }

$script:fakeVMs = @(@{ id = $g2; name = 'other-vm'; path = 'C:\other\vm'; disks = @('C:\other\vm\disk.vhdx'); notes = '' })
Assert-NoReferencingVMFor $target 'update network rules for'

$script:fakeVMs = @(@{ id = $g2; name = 'RUNHERD-VM-1'; path = 'C:\moved\vm'; disks = @('C:\moved\vm\disk.vhdx'); notes = '' })
Assert-Throws { Assert-NoReferencingVMFor $target 'update network rules for' } 'matches VM name' 'Assert-NoReferencingVMFor H-04 name match'

$script:fakeVMs = @(@{ id = $g1; name = 'renamed'; path = 'C:\moved\vm'; disks = @('C:\moved\vm\disk.vhdx'); notes = '' })
Assert-Throws { Assert-NoReferencingVMFor $target 'update network rules for' } 'matches recorded GUID' 'Assert-NoReferencingVMFor GUID match'

$script:fakeVMs = @(@{ id = $g2; name = 'renamed'; path = ''; disks = @(); notes = '' })
Assert-Throws { Assert-NoReferencingVMFor $target 'update network rules for' } 'incomplete ownership metadata' 'Assert-NoReferencingVMFor incomplete path'

if ($failures.Count -gt 0) {
    throw ($failures -join [char]10)
}
'OK'
`

	payload, err := json.Marshal(struct {
		Script  string `json:"script"`
		Helpers string `json:"helpers"`
	}{Script: script, Helpers: helpers})
	if err != nil {
		t.Fatal(err)
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(system, `WindowsPowerShell\v1.0\powershell.exe`),
		"-NoLogo", "-NoProfile", "-NonInteractive", "-InputFormat", "None", "-OutputFormat", "Text", "-ExecutionPolicy", "Bypass", "-Command", psTest)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(strings.ToUpper(v), "PSMODULEPATH=") })
	cmd.Stdin = bytes.NewReader(payload)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Windows PowerShell helper test failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("unexpected PowerShell output: %q", out)
	}
}
