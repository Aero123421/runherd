# The functions that the agent calls, see shell.go. This runs in Windows PowerShell 5.1.
# Each function gets the argument of a request and returns one hashtable.

$ErrorActionPreference = 'Stop'
$ConfirmPreference = 'None'
$ProgressPreference = 'SilentlyContinue'
$WarningPreference = 'SilentlyContinue'
$InformationPreference = 'SilentlyContinue'

# Answers have a stream of their own. Whatever else prints something prints it to nowhere.
$out = [IO.StreamWriter]::new([Console]::OpenStandardOutput(), [Text.UTF8Encoding]::new($false))
[Console]::SetOut([IO.TextWriter]::Null)

# Without this, Windows PowerShell can write arrays as objects with the fields value and Count.
Remove-TypeData -TypeName System.Array -ErrorAction Ignore

$hyperv = 'root\virtualization\v2'

function Convert-Guid([string]$value) {
    $g = [guid]::Empty
    if ($value -and [guid]::TryParse($value.Trim(), [ref]$g) -and $g -ne [guid]::Empty) {
        return $g.ToString('D')
    }
    return ''
}

function Format-NormPath([string]$p) {
    if (-not $p) { return '' }
    $p = $p.Trim()
    if ($p.StartsWith('\\?\UNC\', [StringComparison]::OrdinalIgnoreCase)) {
        $p = '\\' + $p.Substring(8)
    } elseif ($p.StartsWith('\\?\', [StringComparison]::OrdinalIgnoreCase)) {
        $p = $p.Substring(4)
    }
    try { $p = [IO.Path]::GetFullPath($p) } catch { }
    return ($p -replace '/', '\').TrimEnd('\').ToLowerInvariant()
}

function Test-OwnedPath([string]$vmPath, [string]$dir, [string]$name) {
    $p = Format-NormPath $vmPath
    $d = Format-NormPath $dir
    if (-not $p -or -not $d) { return $false }
    if ($p -eq $d) { return $true }
    if ($name) { return $p -eq ($d + '\' + $name.ToLowerInvariant()) }
    return $false
}

function Test-PathWithinDir([string]$path, [string]$dir) {
    $p = Format-NormPath $path
    $d = Format-NormPath $dir
    if (-not $p -or -not $d) { return $false }
    return ($p -eq $d) -or $p.StartsWith($d + '\', [StringComparison]::Ordinal)
}

function Test-OwnedDisk($disks, [string]$diskPath) {
    $want = Format-NormPath $diskPath
    if (-not $want -or -not $disks) { return $false }
    foreach ($d in @($disks)) {
        if ((Format-NormPath ([string]$d)) -eq $want) { return $true }
    }
    return $false
}

function Test-AnyDiskWithinDir($disks, [string]$dir, [string]$diskPath) {
    if (Test-OwnedDisk $disks $diskPath) { return $true }
    if (-not $disks) { return $false }
    foreach ($d in @($disks)) {
        if (Test-PathWithinDir ([string]$d) $dir) { return $true }
    }
    return $false
}

function Test-NoteLine([string]$notes, [string]$expected) {
    if (-not $notes -or -not $expected) { return $false }
    foreach ($line in ($notes -split "`r?`n")) {
        if ($line -eq $expected) { return $true }
    }
    return $false
}

function Test-HasRunherdNote([string]$notes) {
    if (-not $notes) { return $false }
    foreach ($line in ($notes -split "`r?`n")) {
        if ($line.StartsWith('runherd:v1:')) { return $true }
    }
    return $false
}

function Test-NotePrefix([string]$notes, [string]$prefix) {
    if (-not $notes -or -not $prefix) { return $false }
    foreach ($line in ($notes -split "`r?`n")) {
        if ($line.StartsWith($prefix, [StringComparison]::Ordinal)) { return $true }
    }
    return $false
}

function Get-TargetVMId($a) {
    if ($a -and $a.name -and ([string]$a.name).StartsWith('runherd-', [StringComparison]::Ordinal)) {
        return ([string]$a.name).Substring(8)
    }
    return ''
}

function Get-VMById([string]$id) {
    $guid = Convert-Guid $id
    if (-not $guid) { throw "invalid VM id '$id'" }
    Get-CimInstance -Namespace $hyperv -ClassName Msvm_ComputerSystem -Filter "Name = '$guid'" -ErrorAction Stop |
        Where-Object { (Convert-Guid ([string]$_.Name)) -eq $guid }
}

function Get-VMByName([string]$name) {
    if (-not $name) { return @() }
    $escaped = ($name -replace '\\', '\\') -replace "'", "\'"
    Get-CimInstance -Namespace $hyperv -ClassName Msvm_ComputerSystem -Filter "ElementName = '$escaped'" -ErrorAction Stop |
        Where-Object { (Convert-Guid ([string]$_.Name)) -ne '' }
}

function Get-AllVMs {
    Get-CimInstance -Namespace $hyperv -ClassName Msvm_ComputerSystem -ErrorAction Stop |
        Where-Object { (Convert-Guid ([string]$_.Name)) -ne '' }
}

# Collects authoritative identity and ownership metadata for one VM without calling Get-VM.
# CIM failures propagate instead of silently dropping ownership metadata.
function Get-VMInfo($cs) {
    $id = Convert-Guid ([string]$cs.Name)
    $path = ''
    $notes = ''
    $disks = @()
    try {
        $settings = Get-CimAssociatedInstance -InputObject $cs -Association Msvm_SettingsDefineState -ResultClassName Msvm_VirtualSystemSettingData -ErrorAction Stop | Select-Object -First 1
    } catch {
        throw "cannot read settings for VM '$($cs.ElementName)' ($id): $($_.Exception.Message)"
    }
    if (-not $settings) {
        throw "VM '$($cs.ElementName)' ($id) returned no settings"
    }
    if ($settings.ConfigurationDataRoot) { $path = [string]$settings.ConfigurationDataRoot }
    if ($settings.Notes) { $notes = (@($settings.Notes) -join "`n") }
    try {
        $disks = @(Get-CimAssociatedInstance -InputObject $settings -Association Msvm_VirtualSystemSettingDataComponent -ResultClassName Msvm_StorageAllocationSettingData -ErrorAction Stop |
            Where-Object { $_.ResourceType -eq 31 -and $_.ResourceSubType -eq 'Microsoft:Hyper-V:Virtual Hard Disk' -and $_.HostResource } |
            ForEach-Object { @($_.HostResource) })
    } catch {
        throw "cannot read disks for VM '$($cs.ElementName)' ($id): $($_.Exception.Message)"
    }
    @{
        id = $id
        name = [string]$cs.ElementName
        state = [int]$cs.EnabledState
        processId = [int]$cs.ProcessID
        path = $path
        notes = $notes
        disks = @($disks)
    }
}

# Returns VM metadata, skipping only when an authoritative Get-VMById confirms
# the VM vanished between enumeration and metadata lookup.
function Get-VMInfoIfPresent($cs) {
    $id = Convert-Guid ([string]$cs.Name)
    if (-not $id) { return $null }
    try {
        return Get-VMInfo $cs
    } catch {
        $origErr = $_
        $stillThere = $true
        try {
            $stillThere = (@(Get-VMById $id).Count -gt 0)
        } catch {
            throw $origErr
        }
        if ($stillThere) { throw $origErr }
        return $null
    }
}

# Throws unless Hyper-V affirmatively confirms that no registered VM references
# the target directory, disk, ownership note, recorded GUID, or exact VM name
# (and no VM has incomplete path metadata).
function Assert-NoReferencingVMFor($a, [string]$verb) {
    $targetId = Get-TargetVMId $a
    $wantGuid = if ($a -and $a.id) { Convert-Guid ([string]$a.id) } else { '' }
    foreach ($cs in @(Get-AllVMs)) {
        $info = Get-VMInfoIfPresent $cs
        if (-not $info) { continue }
        if (-not $info.path) {
            throw "refusing to $verb '$($a.name)': VM $($info.id) ('$($info.name)') has incomplete ownership metadata"
        }
        if ($wantGuid -and $info.id -eq $wantGuid) {
            throw "refusing to $verb '$($a.name)': VM $($info.id) ('$($info.name)') matches recorded GUID"
        }
        if (Test-PathWithinDir $info.path $a.directory) {
            throw "refusing to $verb '$($a.name)': unverified VM $($info.id) ('$($info.name)') references directory '$($a.directory)'"
        }
        if (Test-AnyDiskWithinDir $info.disks $a.directory $a.disk) {
            throw "refusing to $verb '$($a.name)': unverified VM $($info.id) ('$($info.name)') references disk in '$($a.directory)'"
        }
        if ($a.notes -and (Test-NoteLine $info.notes $a.notes)) {
            throw "refusing to $verb '$($a.name)': unverified VM $($info.id) ('$($info.name)') carries ownership note"
        }
        if ($targetId -and (Test-NotePrefix $info.notes "runherd:v1:id=$($targetId):")) {
            throw "refusing to $verb '$($a.name)': unverified VM $($info.id) ('$($info.name)') carries ownership note for '$targetId'"
        }
        if ($a -and $a.name -and $info.name -ieq [string]$a.name) {
            throw "refusing to $verb '$($a.name)': unverified VM $($info.id) ('$($info.name)') matches VM name"
        }
    }
}

function Assert-NoReferencingVM($a) {
    Assert-NoReferencingVMFor $a 'remove'
}

function Test-VMOwnership($info, $a) {
    if (-not $info -or -not $info.id) { return $false }
    if (-not (Test-OwnedPath $info.path $a.directory $a.name)) { return $false }
    if ($a.notes) {
        if (Test-NoteLine $info.notes $a.notes) { return $true }
        # Narrow fallback if the worker exited between New-VM and Set-VM -Notes.
        return (-not $info.notes) -and (Test-OwnedDisk $info.disks $a.disk)
    }
    # Legacy record or leftover directory without notes: require exact disk path and no Runherd v1 note.
    return (Test-OwnedDisk $info.disks $a.disk) -and (-not (Test-HasRunherdNote $info.notes))
}

# Resolves at most one Hyper-V VM verified to belong to the caller's target record.
# Never deletes or modifies an unrelated VM based on name prefix alone.
function Select-OwnedVM($a) {
    if ($a.id) {
        $guid = Convert-Guid ([string]$a.id)
        if (-not $guid) { throw "invalid VM id '$($a.id)'" }
        $found = @(Get-VMById $guid)
        if ($found.Count -eq 0) { return $null }
        $info = Get-VMInfo $found[0]
        if (-not (Test-VMOwnership $info $a)) {
            throw "refusing to modify VM $($info.id) ('$($info.name)'): ownership verification failed"
        }
        return $info
    }
    $candidates = @(Get-VMByName ([string]$a.name) | ForEach-Object {
        $info = Get-VMInfoIfPresent $_
        if ($info) { $info }
    })
    if ($candidates.Count -eq 0) { return $null }
    $verified = @($candidates | Where-Object { Test-VMOwnership $_ $a })
    if ($verified.Count -gt 1) {
        $ids = ($verified | ForEach-Object { $_.id }) -join ', '
        throw "refusing to modify '$($a.name)': multiple VMs match ownership ($ids)"
    }
    if ($verified.Count -eq 1) { return $verified[0] }
    if ($a.legacy) {
        $ids = ($candidates | ForEach-Object { $_.id }) -join ', '
        throw "refusing to modify unverified legacy VM '$($a.name)' ($ids): ownership verification failed"
    }
    $targetId = Get-TargetVMId $a
    $ambiguous = @($candidates | Where-Object {
        (-not $_.path) -or
        (Test-PathWithinDir $_.path $a.directory) -or
        (Test-AnyDiskWithinDir $_.disks $a.directory $a.disk) -or
        ($a.notes -and (Test-NoteLine $_.notes $a.notes)) -or
        ($targetId -and (Test-NotePrefix $_.notes "runherd:v1:id=$($targetId):"))
    })
    if ($ambiguous.Count -gt 0) {
        $ids = ($ambiguous | ForEach-Object { $_.id }) -join ', '
        throw "refusing to modify unverified VM '$($a.name)' ($ids): ownership verification failed or metadata is incomplete"
    }
    return $null
}

function Get-Nat {
    Get-NetNat | ForEach-Object { @{ name = $_.Name; prefix = $_.InternalIPInterfaceAddressPrefix } }
}

# Waits until Hyper-V has done what a method started.
function Wait-Result($result) {
    if ($result.ReturnValue -eq 0) { return }
    if ($result.ReturnValue -ne 4096) { throw "Hyper-V refused the rules for the network (error $($result.ReturnValue))" }
    $job = [wmi]$result.Job
    while ($job.JobState -lt 7) { # new, starting, running, suspended or shutting down
        Start-Sleep -Milliseconds 20
        $job.Get()
    }
    if ($job.JobState -notin 7, 32768) { # completed, completed with warnings
        throw "Hyper-V refused the rules for the network: $($job.ErrorDescription)"
    }
}

function Get-PortRule($port) {
    $port.GetRelated('Msvm_EthernetSwitchPortExtendedAclSettingData', 'Msvm_EthernetPortSettingDataComponent', $null, $null, $null, $null, $false, $null)
}

function Get-PortRuleKey($rule) {
    if ($rule -and $rule.InstanceID) { return [string]$rule.InstanceID }
    if ($rule -and $rule.__PATH) { return [string]$rule.__PATH }
    return ''
}

function Test-EmptyAclFilter($value) {
    return (-not $value) -or ([string]$value -ieq 'ANY')
}

function Test-DenyAllGuardRule($rule) {
    if (-not $rule) { return $false }
    if ([int]$rule.Weight -lt 65000) { return $false }
    if ([int]$rule.Action -ne 2) { return $false }
    if ([int]$rule.Direction -notin 1, 2) { return $false }
    if (([string]$rule.RemoteIPAddress) -notin '0.0.0.0/0', '::/0') { return $false }
    if ([bool]$rule.Stateful) { return $false }
    return (Test-EmptyAclFilter $rule.LocalIPAddress) -and
        (Test-EmptyAclFilter $rule.LocalPort) -and
        (Test-EmptyAclFilter $rule.RemotePort) -and
        (Test-EmptyAclFilter $rule.Protocol)
}

function Test-GuardCoverage($guards, [int]$minWeight) {
    $seen = @{}
    foreach ($g in @($guards)) {
        if (-not (Test-DenyAllGuardRule $g)) { continue }
        if ([int]$g.Weight -le $minWeight) { continue }
        $key = "$([int]$g.Direction)|$([string]$g.RemoteIPAddress)"
        $seen[$key] = $true
    }
    foreach ($needed in '1|0.0.0.0/0', '2|0.0.0.0/0', '1|::/0', '2|::/0') {
        if (-not $seen.ContainsKey($needed)) { return $false }
    }
    return $true
}

function Select-GuardWeights($existingRules, [int]$minWeight) {
    $usedWeights = @{}
    foreach ($r in @($existingRules)) {
        if ($null -ne $r) { $usedWeights[[int]$r.Weight] = $true }
    }
    $floor = [Math]::Max(65000, $minWeight + 1)
    $picked = @()
    for ($w = 65535; $w -ge $floor -and $picked.Count -lt 4; $w--) {
        if (-not $usedWeights.ContainsKey($w)) { $picked += $w }
    }
    if ($picked.Count -lt 4) {
        throw "cannot safely replace Hyper-V port rules: fewer than 4 unused guard weights above $minWeight"
    }
    return $picked
}

function New-GuardRuleInstances($class, $weights) {
    $specs = @(
        @{ Direction = 1; Action = 2; RemoteIPAddress = '0.0.0.0/0'; Weight = $weights[0] },
        @{ Direction = 2; Action = 2; RemoteIPAddress = '0.0.0.0/0'; Weight = $weights[1] },
        @{ Direction = 1; Action = 2; RemoteIPAddress = '::/0'; Weight = $weights[2] },
        @{ Direction = 2; Action = 2; RemoteIPAddress = '::/0'; Weight = $weights[3] }
    )
    @(foreach ($spec in $specs) {
        $setting = $class.CreateInstance()
        $setting.Direction = $spec.Direction
        $setting.Action = $spec.Action
        $setting.RemoteIPAddress = $spec.RemoteIPAddress
        $setting.Weight = $spec.Weight
        $setting.GetText([Management.TextFormat]::WmiDtd20)
    })
}

function New-PortRuleInstances($class, $ruleList, [int]$startWeight) {
    $weight = $startWeight
    @(foreach ($rule in $ruleList) {
        $setting = $class.CreateInstance()
        foreach ($p in $rule.PSObject.Properties) { $setting.($p.Name) = $p.Value }
        $setting.Weight = $weight--
        $setting.GetText([Management.TextFormat]::WmiDtd20)
    })
}

function Remove-PortRuleWithRetry($service, $port, $targets, [int]$maxAttempts = 3) {
    $targetList = @($targets | Where-Object { $null -ne $_ })
    if ($targetList.Count -eq 0) { return }
    $remainingKeys = @{}
    foreach ($t in $targetList) {
        $k = Get-PortRuleKey $t
        if ($k) { $remainingKeys[$k] = $true }
    }
    if ($remainingKeys.Count -eq 0) {
        $lastErr = $null
        for ($attempt = 1; $attempt -le $maxAttempts; $attempt++) {
            try {
                $remove = $service.GetMethodParameters('RemoveFeatureSettings')
                $remove.FeatureSettings = [string[]]@($targetList | ForEach-Object { $_.__PATH })
                Wait-Result ($service.InvokeMethod('RemoveFeatureSettings', $remove, $null))
                return
            } catch {
                $lastErr = $_
                if ($attempt -lt $maxAttempts) { Start-Sleep -Milliseconds 50 }
            }
        }
        throw "failed to remove $($targetList.Count) Hyper-V port rule(s) after $maxAttempts attempts: $($lastErr.Exception.Message)"
    }
    $lastErr = $null
    $stillThere = $targetList
    for ($attempt = 1; $attempt -le $maxAttempts; $attempt++) {
        $current = @(Get-PortRule $port | Where-Object { $null -ne $_ })
        $remaining = @($current | Where-Object { $remainingKeys.ContainsKey((Get-PortRuleKey $_)) })
        if ($remaining.Count -eq 0) { return }
        try {
            $remove = $service.GetMethodParameters('RemoveFeatureSettings')
            $remove.FeatureSettings = [string[]]@($remaining | ForEach-Object { $_.__PATH })
            Wait-Result ($service.InvokeMethod('RemoveFeatureSettings', $remove, $null))
            $lastErr = $null
        } catch {
            $lastErr = $_
        }
        $after = @(Get-PortRule $port | Where-Object { $null -ne $_ })
        $stillThere = @($after | Where-Object { $remainingKeys.ContainsKey((Get-PortRuleKey $_)) })
        if ($stillThere.Count -eq 0) { return }
        if ($attempt -lt $maxAttempts) { Start-Sleep -Milliseconds 50 }
    }
    $msg = "failed to remove $($stillThere.Count) Hyper-V port rule(s) after $maxAttempts attempts"
    if ($lastErr) { $msg = "$msg`: $($lastErr.Exception.Message)" }
    throw $msg
}

function Get-NewPortRules($rules, $oldKeys, [int]$minWeight, [int]$maxWeight) {
    @(foreach ($r in @($rules)) {
        if ($null -eq $r) { continue }
        $w = [int]$r.Weight
        if ($w -lt $minWeight -or $w -gt $maxWeight) { continue }
        $k = Get-PortRuleKey $r
        if ($k -and $oldKeys -and $oldKeys.ContainsKey($k)) { continue }
        $r
    })
}

function Invoke-RollbackPortRules($service, $port, $addedRules) {
    $targets = @($addedRules | Where-Object { $null -ne $_ })
    if ($targets.Count -eq 0) { return $null }
    try {
        $null = Remove-PortRuleWithRetry $service $port $targets
        return $null
    } catch {
        return $_
    }
}

# Replaces all rules on the port of a VM. Add-VMNetworkAdapterExtendedAcl takes one rule
# per call and some time for each. This is the interface below it, which takes all at once.
function Set-PortRule($id, $rules) {
    $guid = Convert-Guid ([string]$id)
    if (-not $guid) { throw "invalid VM id '$id'" }
    $service = Get-WmiObject -Namespace $hyperv -Class Msvm_VirtualSystemManagementService
    $computer = Get-WmiObject -Namespace $hyperv -Class Msvm_ComputerSystem -Filter "Name = '$guid'"
    if (-not $computer) { throw "VM $guid was not found" }
    $port = $null
    foreach ($settings in $computer.GetRelated('Msvm_VirtualSystemSettingData', 'Msvm_SettingsDefineState', $null, $null, $null, $null, $false, $null)) {
        foreach ($p in $settings.GetRelated('Msvm_EthernetPortAllocationSettingData', 'Msvm_VirtualSystemSettingDataComponent', $null, $null, $null, $null, $false, $null)) { $port = $p }
    }
    if (-not $port) { throw 'the VM has no network adapter' }

    # The rule with the largest weight decides, so the first of the list needs the largest.
    # Always place new rules in a slot strictly higher than the highest currently used slot
    # so revoked rules never outrank new ones while old rules are removed. When slot 64 is
    # reached (or rules exist at weights >= 65000), install top-priority deny-all guard
    # rules first, remove old rules, add the new set at slot 1, verify, then remove guards.
    $ruleList = @($rules | Where-Object { $null -ne $_ })
    if ($ruleList.Count -gt 1000) {
        throw "Hyper-V supports at most 1000 port rules per batch (got $($ruleList.Count))"
    }
    $old = @(Get-PortRule $port | Where-Object { $null -ne $_ })
    if ($old.Count -eq 0 -and $ruleList.Count -eq 0) { return }

    $class = [wmiclass]"\\.\${hyperv}:Msvm_EthernetSwitchPortExtendedAclSettingData"
    $hasHigh = @($old | Where-Object { [int]$_.Weight -ge 65000 }).Count -gt 0
    $usedSlots = @($old | Where-Object { [int]$_.Weight -lt 65000 } | ForEach-Object { [int][Math]::Floor([double]$_.Weight / 1000) } | Sort-Object -Unique)
    $maxUsed = if ($usedSlots.Count -gt 0) { [int]$usedSlots[-1] } else { 0 }

    if ((-not $hasHigh) -and ($maxUsed -lt 64)) {
        $slot = $maxUsed + 1
        if (-not $slot) {
            throw 'no unused Hyper-V port rule weight slot is available'
        }
        $slotBase = 1000 * [int]$slot
        $weight = $slotBase + 999
        if ($weight -gt 65535 -or ($ruleList.Count -gt 0 -and ($weight - $ruleList.Count + 1) -lt $slotBase)) {
            throw "Hyper-V port rule weight range out of bounds (start=$weight, count=$($ruleList.Count))"
        }
        if ($ruleList.Count -gt 0) {
            $oldKeys = @{}
            foreach ($o in $old) {
                $k = Get-PortRuleKey $o
                if ($k) { $oldKeys[$k] = $true }
            }
            $minNewWeight = $weight - $ruleList.Count + 1
            $new = New-PortRuleInstances $class $ruleList $weight
            $add = $service.GetMethodParameters('AddFeatureSettings')
            $add.AffectedConfiguration = $port.__PATH
            $add.FeatureSettings = [string[]]$new
            $addErr = $null
            try {
                Wait-Result ($service.InvokeMethod('AddFeatureSettings', $add, $null))
            } catch {
                $addErr = $_
            }
            if ($addErr) {
                $rollbackErr = $null
                $partialCount = 0
                try {
                    $afterAdd = @(Get-PortRule $port | Where-Object { $null -ne $_ })
                    $partialRules = @(Get-NewPortRules $afterAdd $oldKeys $minNewWeight $weight)
                    $partialCount = $partialRules.Count
                    $rollbackErr = Invoke-RollbackPortRules $service $port $partialRules
                } catch {
                    $rollbackErr = $_
                }
                if ($rollbackErr) {
                    throw "$($addErr.Exception.Message); failed to roll back $partialCount partial rule(s): $($rollbackErr.Exception.Message)"
                }
                throw $addErr
            }

            $afterAdd = @(Get-PortRule $port | Where-Object { $null -ne $_ })
            $addedRules = @(Get-NewPortRules $afterAdd $oldKeys $minNewWeight $weight)
            if ($addedRules.Count -ne $ruleList.Count) {
                $rollbackErr = Invoke-RollbackPortRules $service $port $addedRules
                if ($rollbackErr) {
                    throw "Hyper-V has $($addedRules.Count) new rules for the network instead of $($ruleList.Count); failed to roll back partial rules: $($rollbackErr.Exception.Message)"
                }
                throw "Hyper-V has $($addedRules.Count) new rules for the network instead of $($ruleList.Count); keeping previous rules"
            }
        }
        if ($old.Count -gt 0) {
            Remove-PortRuleWithRetry $service $port $old
        }
        $count = @(Get-PortRule $port | Where-Object { $null -ne $_ }).Count
        if ($count -ne $ruleList.Count) { throw "Hyper-V has $count rules for the network instead of $($ruleList.Count)" }
        return
    }

    # Capacity or high-weight rule path: fail-closed deny-all guard swap.
    $oldGuards = @($old | Where-Object { Test-DenyAllGuardRule $_ })
    $oldNonGuard = @($old | Where-Object { -not (Test-DenyAllGuardRule $_) })
    $maxNonGuard = 0
    foreach ($r in $oldNonGuard) {
        if ([int]$r.Weight -gt $maxNonGuard) { $maxNonGuard = [int]$r.Weight }
    }
    $activeGuards = @()
    if (Test-GuardCoverage $oldGuards $maxNonGuard) {
        $activeGuards = $oldGuards
    } else {
        $guardWeights = Select-GuardWeights $old $maxNonGuard
        $guardText = New-GuardRuleInstances $class $guardWeights
        $addGuard = $service.GetMethodParameters('AddFeatureSettings')
        $addGuard.AffectedConfiguration = $port.__PATH
        $addGuard.FeatureSettings = [string[]]$guardText
        Wait-Result ($service.InvokeMethod('AddFeatureSettings', $addGuard, $null))

        $afterGuard = @(Get-PortRule $port | Where-Object { $null -ne $_ })
        $activeGuards = @($afterGuard | Where-Object { Test-DenyAllGuardRule $_ })
        if (-not (Test-GuardCoverage $activeGuards $maxNonGuard)) {
            throw 'Hyper-V did not install all temporary deny-all guard rules'
        }
    }
    if ($oldNonGuard.Count -gt 0) {
        Remove-PortRuleWithRetry $service $port $oldNonGuard
    }
    if ($ruleList.Count -gt 0) {
        $slot = 1
        $slotBase = 1000 * [int]$slot
        $weight = $slotBase + 999
        if ($weight -gt 65535 -or ($weight - $ruleList.Count + 1) -lt $slotBase) {
            throw "Hyper-V port rule weight range out of bounds (start=$weight, count=$($ruleList.Count))"
        }
        $new = New-PortRuleInstances $class $ruleList $weight
        $add = $service.GetMethodParameters('AddFeatureSettings')
        $add.AffectedConfiguration = $port.__PATH
        $add.FeatureSettings = [string[]]$new
        Wait-Result ($service.InvokeMethod('AddFeatureSettings', $add, $null))

        $afterNew = @(Get-PortRule $port | Where-Object { $null -ne $_ })
        $newCount = @($afterNew | Where-Object { -not (Test-DenyAllGuardRule $_) }).Count
        if ($newCount -ne $ruleList.Count) {
            throw "Hyper-V has $newCount rules for the network instead of $($ruleList.Count); keeping deny-all guard rules"
        }
    }
    Remove-PortRuleWithRetry $service $port $activeGuards
    $count = @(Get-PortRule $port | Where-Object { $null -ne $_ }).Count
    if ($count -ne $ruleList.Count) { throw "Hyper-V has $count rules for the network instead of $($ruleList.Count)" }
}

function Format-NormMac([string]$mac) {
    if (-not $mac) { return '' }
    return ($mac.Trim() -replace '[-:]', '').ToUpperInvariant()
}

function Format-HyphenMac([string]$normMac) {
    if ($normMac -eq 'ANY') { return 'ANY' }
    if ($normMac -notmatch '^[0-9A-F]{12}$') { return $normMac }
    return ($normMac -replace '(..)(?!$)', '$1-')
}

function Test-ObjProp($obj, [string]$name) {
    if ($null -eq $obj) { return $false }
    if ($obj -is [System.Collections.IDictionary]) { return $obj.Contains($name) }
    return ($null -ne $obj.PSObject.Properties[$name])
}

function Get-ObjProp($obj, [string]$name) {
    if ($null -eq $obj) { return $null }
    if ($obj -is [System.Collections.IDictionary]) {
        if ($obj.Contains($name)) { return $obj[$name] }
        return $null
    }
    $p = $obj.PSObject.Properties[$name]
    if ($null -eq $p) { return $null }
    return $p.Value
}

function Test-IsTrue($val) {
    if ($val -is [bool]) { return $val }
    if ($null -eq $val) { return $false }
    return (([string]$val).Trim() -ieq 'True')
}

function Get-AclAction($entry) {
    $raw = Get-ObjProp $entry 'Action'
    if ($null -eq $raw) { return '' }
    switch (([string]$raw).Trim().ToUpperInvariant()) {
        'ALLOW' { return 'Allow' }
        '1'     { return 'Allow' }
        'DENY'  { return 'Deny' }
        '2'     { return 'Deny' }
        'METER' { return 'Meter' }
        '3'     { return 'Meter' }
        default { return '' }
    }
}

function Get-AclDirections($entry) {
    $raw = Get-ObjProp $entry 'Direction'
    if ($null -eq $raw) { return @() }
    switch (([string]$raw).Trim().ToUpperInvariant()) {
        'INBOUND'  { return @('Inbound') }
        '1'        { return @('Inbound') }
        'OUTBOUND' { return @('Outbound') }
        '2'        { return @('Outbound') }
        'BOTH'     { return @('Inbound', 'Outbound') }
        '3'        { return @('Inbound', 'Outbound') }
        default    { return @() }
    }
}

function Test-AclPrefixLen($val, [int[]]$allowed) {
    if ($null -eq $val) { return $true }
    $s = ([string]$val).Trim()
    if (-not $s) { return $true }
    $n = 0
    if (-not [int]::TryParse($s, [ref]$n)) { return $false }
    return ($allowed -contains $n)
}

function Test-AclWildcardMac([string]$norm, $prefixLen) {
    if ($norm -notin 'ANY', '*', '000000000000') { return $false }
    return (Test-AclPrefixLen $prefixLen @(0))
}

# Returns the normalized remote MAC ('ANY' or 12 uppercase hex chars) when entry is
# a managed remote-MAC Allow/Deny ACL, or '' for unrelated rules (IP, Meter, local,
# template, masked, or ambiguous entries). Supports VMNetworkAdapterAclSetting
# (RemoteAddress/LocalAddress/IsMacAddress/IsRemote), cmdlet-parameter-shaped objects
# (RemoteMacAddress/LocalMacAddress/RemoteIPAddress/LocalIPAddress), and CIM
# Msvm_EthernetSwitchPortAclSettingData (AclType/Applicability).
function Get-ManagedRemoteMac($entry) {
    if (-not $entry) { return '' }
    if (Test-IsTrue (Get-ObjProp $entry 'IsTemplate')) { return '' }

    $action = Get-AclAction $entry
    if ($action -notin 'Allow', 'Deny') { return '' }
    if (@(Get-AclDirections $entry).Count -eq 0) { return '' }

    $remIp = Get-ObjProp $entry 'RemoteIPAddress'
    if ($null -ne $remIp -and ([string]$remIp).Trim() -ne '') { return '' }
    $locIp = Get-ObjProp $entry 'LocalIPAddress'
    if ($null -ne $locIp -and ([string]$locIp).Trim() -ne '') { return '' }

    $hasIsMac = Test-ObjProp $entry 'IsMacAddress'
    $isMacVal = Get-ObjProp $entry 'IsMacAddress'
    if ($hasIsMac -and -not (Test-IsTrue $isMacVal)) { return '' }

    $hasAclType = Test-ObjProp $entry 'AclType'
    $aclTypeVal = Get-ObjProp $entry 'AclType'
    $aclTypeStr = if ($null -ne $aclTypeVal) { ([string]$aclTypeVal).Trim().ToUpperInvariant() } else { '' }
    if ($hasAclType -and $aclTypeStr -notin '1', 'MAC') { return '' }

    $hasIsRemote = Test-ObjProp $entry 'IsRemote'
    $isRemoteVal = Get-ObjProp $entry 'IsRemote'
    if ($hasIsRemote -and -not (Test-IsTrue $isRemoteVal)) { return '' }

    $hasApp = Test-ObjProp $entry 'Applicability'
    $appVal = Get-ObjProp $entry 'Applicability'
    $appStr = if ($null -ne $appVal) { ([string]$appVal).Trim().ToUpperInvariant() } else { '' }
    if ($hasApp -and $appStr -notin '2', 'REMOTE') { return '' }

    $locPrefix = Get-ObjProp $entry 'LocalAddressPrefixLength'
    $locMacRaw = Get-ObjProp $entry 'LocalMacAddress'
    if ($null -ne $locMacRaw -and ([string]$locMacRaw).Trim() -ne '') {
        if (-not (Test-AclWildcardMac (Format-NormMac ([string]$locMacRaw)) $locPrefix)) { return '' }
    }
    $locAddrRaw = Get-ObjProp $entry 'LocalAddress'
    if ($null -ne $locAddrRaw -and ([string]$locAddrRaw).Trim() -ne '') {
        if (-not (Test-AclWildcardMac (Format-NormMac ([string]$locAddrRaw)) $locPrefix)) { return '' }
    }

    $remMacRaw = Get-ObjProp $entry 'RemoteMacAddress'
    $remAddrRaw = Get-ObjProp $entry 'RemoteAddress'
    $remMacStr = if ($null -ne $remMacRaw) { ([string]$remMacRaw).Trim() } else { '' }
    $remAddrStr = if ($null -ne $remAddrRaw) { ([string]$remAddrRaw).Trim() } else { '' }
    if ($remMacStr -and $remAddrStr) {
        if ((Format-NormMac $remMacStr) -ne (Format-NormMac $remAddrStr)) { return '' }
    }
    $raw = if ($remMacStr) { $remMacStr } else { $remAddrStr }
    if (-not $raw) { return '' }

    $norm = Format-NormMac $raw
    $remPrefix = Get-ObjProp $entry 'RemoteAddressPrefixLength'
    $confirmedMac = ($hasIsMac -and (Test-IsTrue $isMacVal)) -or ($hasAclType -and $aclTypeStr -in '1', 'MAC')
    if (Test-AclWildcardMac $norm $remPrefix) {
        if (-not ($confirmedMac -or $remMacStr -or $norm -eq '000000000000')) { return '' }
        return 'ANY'
    }
    if ($norm -match '^[0-9A-F]{12}$') {
        if (-not (Test-AclPrefixLen $remPrefix @(48))) { return '' }
        return $norm
    }
    return ''
}

function Test-MacAclEntry($entry) {
    return [bool](Get-ManagedRemoteMac $entry)
}

function Test-MacAclCovers($entry, [string]$wantMac, [string]$wantDir, [string]$wantAction) {
    $gotMac = Get-ManagedRemoteMac $entry
    if (-not $gotMac) { return $false }
    if ((Get-AclAction $entry) -ne $wantAction) { return $false }
    if ((Get-AclDirections $entry) -notcontains $wantDir) { return $false }
    $normWant = if ($wantMac -eq 'ANY') { 'ANY' } else { Format-NormMac $wantMac }
    return $gotMac -eq $normWant
}

function Test-MacAclRequired($entry, $required) {
    $gotMac = Get-ManagedRemoteMac $entry
    if (-not $gotMac) { return $false }
    $gotAction = Get-AclAction $entry
    $dirs = @(Get-AclDirections $entry)
    if ($dirs.Count -eq 0) { return $false }
    foreach ($d in $dirs) {
        if (-not $required.ContainsKey("$gotMac|$d|$gotAction")) { return $false }
    }
    return $true
}

function Add-MissingMacAcls($vm, $entries, $specs) {
    $added = $false
    foreach ($spec in $specs) {
        $missingDirs = @($spec.Directions | Where-Object {
            $dir = $_
            @($entries | Where-Object { Test-MacAclCovers $_ $spec.NormMac $dir $spec.Action }).Count -eq 0
        })
        if ($missingDirs.Count -eq 0) { continue }
        if ($missingDirs.Count -eq 2) {
            $null = Add-VMNetworkAdapterAcl -VM $vm -RemoteMacAddress $spec.RemoteMacAddress -Direction 'Both' -Action $spec.Action -ErrorAction Stop
        } else {
            foreach ($dir in $missingDirs) {
                $null = Add-VMNetworkAdapterAcl -VM $vm -RemoteMacAddress $spec.RemoteMacAddress -Direction $dir -Action $spec.Action -ErrorAction Stop
            }
        }
        $added = $true
    }
    return $added
}

function Assert-RequiredMacAcls($entries, $specs, [string]$guid) {
    foreach ($spec in $specs) {
        foreach ($dir in $spec.Directions) {
            if (@($entries | Where-Object { Test-MacAclCovers $_ $spec.NormMac $dir $spec.Action }).Count -eq 0) {
                throw "Hyper-V did not apply required MAC ACL for VM $guid"
            }
        }
    }
}

# Applies L2 adapter guards, MAC ACLs, and extended port ACLs idempotently to a VM.
# Missing required MAC ACLs are added and verified before any stale MAC ACLs are removed.
function Set-VMNetworkProtection([string]$vmId, [string]$hostMac, $rules) {
    $guid = Convert-Guid $vmId
    if (-not $guid) { throw "invalid VM id '$vmId'" }
    $normHostMac = Format-NormMac $hostMac
    if ($normHostMac -notmatch '^[0-9A-F]{12}$' -or $normHostMac -eq '000000000000' -or $normHostMac -eq 'FFFFFFFFFFFF') {
        throw "invalid host MAC address '$hostMac'"
    }
    $fmtHostMac = Format-HyphenMac $normHostMac
    $vm = Get-VM -Id $guid -ErrorAction Stop
    Set-VMNetworkAdapter -VM $vm -MacAddressSpoofing Off -DhcpGuard On -RouterGuard On -ErrorAction Stop

    # A guest exchanges frames with this machine only. The most exact address decides.
    $specs = @(
        @{ RemoteMacAddress = 'ANY'; NormMac = 'ANY'; Directions = @('Inbound', 'Outbound'); Action = 'Deny' },
        @{ RemoteMacAddress = $fmtHostMac; NormMac = $normHostMac; Directions = @('Inbound', 'Outbound'); Action = 'Allow' },
        @{ RemoteMacAddress = 'FF-FF-FF-FF-FF-FF'; NormMac = 'FFFFFFFFFFFF'; Directions = @('Outbound'); Action = 'Allow' }
    )
    $required = @{}
    foreach ($spec in $specs) {
        foreach ($dir in $spec.Directions) {
            $required["$($spec.NormMac)|$dir|$($spec.Action)"] = $true
        }
    }

    $existing = @(Get-VMNetworkAdapterAcl -VM $vm -ErrorAction Stop | Where-Object { Test-MacAclEntry $_ })
    $added = Add-MissingMacAcls $vm $existing $specs
    $afterAdd = if ($added) { @(Get-VMNetworkAdapterAcl -VM $vm -ErrorAction Stop | Where-Object { Test-MacAclEntry $_ }) } else { $existing }
    Assert-RequiredMacAcls $afterAdd $specs $guid

    $stale = @($afterAdd | Where-Object { -not (Test-MacAclRequired $_ $required) })
    foreach ($entry in $stale) {
        $null = Remove-VMNetworkAdapterAcl -InputObject $entry -Confirm:$false -ErrorAction Stop
    }

    if ($stale.Count -gt 0) {
        $afterRemove = @(Get-VMNetworkAdapterAcl -VM $vm -ErrorAction Stop | Where-Object { Test-MacAclEntry $_ })
        $readded = Add-MissingMacAcls $vm $afterRemove $specs
        $final = if ($readded) { @(Get-VMNetworkAdapterAcl -VM $vm -ErrorAction Stop | Where-Object { Test-MacAclEntry $_ }) } else { $afterRemove }
        Assert-RequiredMacAcls $final $specs $guid
        $remainingStale = @($final | Where-Object { -not (Test-MacAclRequired $_ $required) })
        if ($remainingStale.Count -gt 0) {
            throw "Hyper-V still has $($remainingStale.Count) unexpected MAC ACL(s) for VM $guid"
        }
    }

    Set-PortRule $guid $rules
}

# Lets VMs run only while nothing else needs the processors, or like everything else again.
# Windows 11 does not go by the weight of a VM. There, the processors of a VM are threads of a
# process called vmmem, which belongs to the account of the VM.
function Set-Priority($ids, $weight, $yielding) {
    $idList = @($ids | Where-Object { $_ })
    if ($idList.Count -eq 0) { return }
    $isYield = if ($null -ne $yielding) { [bool]$yielding } else { $weight -lt 100 }
    $priority = if ($isYield) { 'Idle' } else { 'Normal' }
    foreach ($p in Get-Process -Name vmmem* -IncludeUserName) {
        if (($p.UserName -split '\\')[-1] -notin $idList) { continue }
        try { $p.PriorityClass = $priority } catch { if (-not $p.HasExited) { throw } }
    }
}

# Terminates a Hyper-V worker process only after verifying its executable name,
# command line VM GUID, and process identity against the PID currently reported by CIM.
function Stop-VMWorkerProcess([string]$vmId, [int]$workerPid) {
    if ($workerPid -le 0) { return $false }
    $guid = Convert-Guid $vmId
    if (-not $guid) { return $false }
    $wmiProc = Get-CimInstance -ClassName Win32_Process -Filter "ProcessId = $workerPid" -ErrorAction Stop
    if (-not $wmiProc) { return $false }
    if ($wmiProc.Name -ine 'vmwp.exe') {
        throw "refusing to terminate PID $workerPid for VM ${guid}: process is '$($wmiProc.Name)', not vmwp.exe"
    }
    $cmdLine = [string]$wmiProc.CommandLine
    $guidPattern = '(?i)(^|[^0-9a-f])' + [regex]::Escape($guid) + '([^0-9a-f]|$)'
    if (-not $cmdLine -or $cmdLine -notmatch $guidPattern) {
        throw "refusing to terminate PID $workerPid for VM ${guid}: process does not belong to VM"
    }
    $proc = Get-Process -Id $workerPid -ErrorAction Stop
    if ($wmiProc.CreationDate -and $proc.StartTime) {
        if ([Math]::Abs(($proc.StartTime.ToUniversalTime() - $wmiProc.CreationDate.ToUniversalTime()).TotalSeconds) -gt 1) {
            throw "refusing to terminate PID $workerPid for VM ${guid}: process identity changed"
        }
    }
    Stop-Process -InputObject $proc -Force -ErrorAction Stop
    return $true
}

$functions = @{
    # What is there for running VMs, see facts in probe.go. This works without Hyper-V.
    probe = {
        $me = [Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()
        $os = Get-CimInstance -ClassName Win32_OperatingSystem
        $facts = @{
            administrator = $me.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
            server = $os.ProductType -ne 1
            home = $os.OperatingSystemSKU -in 98, 99, 100, 101
            service = "$((Get-Service -Name vmms -ErrorAction Ignore).Status)"
            module = Test-Path -Path "$PSHOME\Modules\Hyper-V"
            hypervisor = [bool](Get-CimInstance -ClassName Win32_ComputerSystem).HypervisorPresent
        }
        if ($facts.administrator -and $facts.service -and $facts.module -and $facts.hypervisor) {
            $facts.nats = @(Get-Nat)
        } else {
            $facts.firmware = [bool](Get-CimInstance -ClassName Win32_Processor | Select-Object -First 1).VirtualizationFirmwareEnabled
            try {
                $facts.feature = "$((Get-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V).State)"
            } catch {
                $facts.feature = '' # it needs administrator rights, and some editions do not know the name
            }
        }
        $facts
    }

    # Returns candidate VMs with GUID, path, notes, and attached VHDX paths.
    # The agent verifies ownership before adopting any VM.
    list = {
        param($a)
        $seen = @{}
        $found = @()
        $query = "SELECT * FROM Msvm_ComputerSystem WHERE ElementName LIKE 'runherd-%'"
        foreach ($cs in @(Get-CimInstance -Namespace $hyperv -Query $query -ErrorAction Stop)) {
            $id = Convert-Guid ([string]$cs.Name)
            if ($id -and -not $seen.ContainsKey($id)) {
                $seen[$id] = $true
                $found += $cs
            }
        }
        if ($a -and $a.ids) {
            foreach ($wantId in @($a.ids)) {
                $guid = Convert-Guid ([string]$wantId)
                if (-not $guid -or $seen.ContainsKey($guid)) { continue }
                foreach ($cs in @(Get-VMById $guid)) {
                    $id = Convert-Guid ([string]$cs.Name)
                    if ($id -and -not $seen.ContainsKey($id)) {
                        $seen[$id] = $true
                        $found += $cs
                    }
                }
            }
        }
        if ($a -and $a.names) {
            foreach ($wantName in @($a.names)) {
                if (-not $wantName) { continue }
                foreach ($cs in @(Get-VMByName ([string]$wantName))) {
                    $id = Convert-Guid ([string]$cs.Name)
                    if ($id -and -not $seen.ContainsKey($id)) {
                        $seen[$id] = $true
                        $found += $cs
                    }
                }
            }
        }
        $infos = @($found | ForEach-Object {
            $info = Get-VMInfoIfPresent $_
            if ($info) { $info }
        })
        if ($a -and ($a.dirs -or $a.notes -or $a.notePrefixes)) {
            $unmatchedDirs = @()
            if ($a.dirs) {
                $unmatchedDirs = @($a.dirs | Where-Object { $_ } | Where-Object {
                    $dir = [string]$_
                    -not ($infos | Where-Object { (Test-PathWithinDir $_.path $dir) -or (Test-AnyDiskWithinDir $_.disks $dir '') })
                })
            }
            $unmatchedNotes = @()
            if ($a.notes) {
                $unmatchedNotes = @($a.notes | Where-Object { $_ } | Where-Object {
                    $note = [string]$_
                    -not ($infos | Where-Object { Test-NoteLine $_.notes $note })
                })
            }
            $unmatchedNotePrefixes = @()
            if ($a.notePrefixes) {
                $unmatchedNotePrefixes = @($a.notePrefixes | Where-Object { $_ } | Where-Object {
                    $pfx = [string]$_
                    -not ($infos | Where-Object { Test-NotePrefix $_.notes $pfx })
                })
            }
            if ($unmatchedDirs.Count -gt 0 -or $unmatchedNotes.Count -gt 0 -or $unmatchedNotePrefixes.Count -gt 0) {
                foreach ($cs in @(Get-AllVMs)) {
                    $id = Convert-Guid ([string]$cs.Name)
                    if (-not $id -or $seen.ContainsKey($id)) { continue }
                    $info = Get-VMInfoIfPresent $cs
                    if (-not $info) { continue }
                    $match = (-not $info.path)
                    if (-not $match) {
                        foreach ($dir in $unmatchedDirs) {
                            if ((Test-PathWithinDir $info.path $dir) -or (Test-AnyDiskWithinDir $info.disks $dir '')) {
                                $match = $true
                                break
                            }
                        }
                    }
                    if (-not $match) {
                        foreach ($note in $unmatchedNotes) {
                            if (Test-NoteLine $info.notes $note) {
                                $match = $true
                                break
                            }
                        }
                    }
                    if (-not $match) {
                        foreach ($pfx in $unmatchedNotePrefixes) {
                            if (Test-NotePrefix $info.notes $pfx) {
                                $match = $true
                                break
                            }
                        }
                    }
                    if ($match) {
                        $seen[$id] = $true
                        $infos += $info
                    }
                }
            }
        }
        @{
            vms = @($infos)
        }
    }

    # Creates what is missing of the switch, our address on it and the openings in the
    # firewall of this machine. Returns the NAT networks.
    network = {
        param($a)
        $ours = Get-VMSwitch | Where-Object { $_.Name -eq $a.name }
        if (-not $ours) {
            $null = New-VMSwitch -Name $a.name -SwitchType Internal
        } elseif ($ours.SwitchType -ne 'Internal') {
            throw "there is a virtual switch '$($a.name)' that is not internal: rename or remove it"
        }
        # A new switch gets its adapter on this machine a moment later.
        $adapter = $null
        for ($n = 0; -not $adapter; $n++) {
            if ($n -eq 100) { throw "Windows shows no adapter for the virtual switch '$($a.name)': remove the switch or restart this machine" }
            if ($n) { Start-Sleep -Milliseconds 100 }
            $nic = Get-VMNetworkAdapter -ManagementOS -SwitchName $a.name | Select-Object -First 1
            if ($nic) { $adapter = Get-NetAdapter | Where-Object { ($_.MacAddress -replace '-') -eq $nic.MacAddress } | Select-Object -First 1 }
        }

        $addresses = @(Get-NetIPAddress -InterfaceIndex $adapter.ifIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue)
        if (-not ($addresses | Where-Object { $_.IPAddress -eq $a.address -and $_.PrefixLength -eq $a.bits })) {
            $addresses | Where-Object { $_.PrefixOrigin -eq 'Manual' } | Remove-NetIPAddress -Confirm:$false
            $null = New-NetIPAddress -InterfaceIndex $adapter.ifIndex -IPAddress $a.address -PrefixLength $a.bits
            # In a domain, others would find this address under the name of the machine.
            Set-DnsClient -InterfaceIndex $adapter.ifIndex -RegisterThisConnectionsAddress $false
        }

        # A rule is only as good as what it was made for, so that is its description.
        $about = "For $($a.subnet), port $($a.port), adapter $($adapter.InterfaceGuid) ($($adapter.Name))"
        $guests = @{
            Name = "$($a.name)-guests"; DisplayName = 'Runherd: guests may reach the agent'
            Protocol = 'TCP'; LocalAddress = $a.address; LocalPort = $a.port; RemoteAddress = $a.subnet; InterfaceAlias = $adapter.Name
        }
        $builds = @{
            Name = "$($a.name)-builds"; DisplayName = 'Runherd: image builds may ask for an address'
            Protocol = 'UDP'; LocalPort = 67; RemotePort = 68; InterfaceAlias = $adapter.Name
        }
        $dnsUDP = @{
            Name = "$($a.name)-dns-udp"; DisplayName = 'Runherd: guests may resolve DNS (UDP)'
            Protocol = 'UDP'; LocalAddress = $a.address; LocalPort = 53; RemoteAddress = $a.subnet; InterfaceAlias = $adapter.Name
        }
        $dnsTCP = @{
            Name = "$($a.name)-dns-tcp"; DisplayName = 'Runherd: guests may resolve DNS (TCP)'
            Protocol = 'TCP'; LocalAddress = $a.address; LocalPort = 53; RemoteAddress = $a.subnet; InterfaceAlias = $adapter.Name
        }
        foreach ($rule in $guests, $builds, $dnsUDP, $dnsTCP) {
            $old = Get-NetFirewallRule -Name $rule.Name -ErrorAction SilentlyContinue
            if ($old -and $old.Description -eq $about -and $old.Enabled -eq 'True' -and $old.Action -eq 'Allow') { continue }
            if ($old.Count -gt 0) { Remove-NetFirewallRule -Name $rule.Name -Confirm:$false }
            $null = New-NetFirewallRule @rule -Description $about -Direction Inbound -Action Allow -Profile Any
        }
        @{ nats = @(Get-Nat) }
    }

    # Creates our NAT, also when there is one for another subnet.
    nat = {
        param($a)
        Get-NetNat | Where-Object { $_.Name -eq $a.name } | Remove-NetNat -Confirm:$false
        $null = New-NetNat -Name $a.name -InternalIPInterfaceAddressPrefix $a.subnet
        @{}
    }

    # Takes back what network and nat have made.
    leave = {
        param($a)
        Get-NetNat | Where-Object { $_.Name -eq $a.name } | Remove-NetNat -Confirm:$false
        Get-NetFirewallRule -Name "$($a.name)-guests", "$($a.name)-builds", "$($a.name)-dns-udp", "$($a.name)-dns-tcp" -ErrorAction SilentlyContinue | Remove-NetFirewallRule -Confirm:$false
        Get-VMSwitch | Where-Object { $_.Name -eq $a.name } | Remove-VMSwitch -Force
        @{}
    }

    # Creates a VM and starts it, see machine in hyperv.go. Returns its GUID.
    start = {
        param($a)
        $createdDisk = $false
        $createdNeighbor = $false
        $newVMAttempted = $false
        $vm = $null
        try {
            if ($a.parent) {
                # New-VHD -Differencing does not accept -SizeBytes on Windows PowerShell Hyper-V;
                # create the differencing disk first, then grow it only when larger than the parent.
                $vhd = New-VHD -Differencing -Path $a.disk -ParentPath $a.parent
                $createdDisk = $true
                if ($a.diskBytes) {
                    $currentSize = if ($null -ne $vhd -and $null -ne $vhd.Size) { [uint64]$vhd.Size } else { [uint64](Get-VHD -Path $a.disk).Size }
                    $targetSize = [uint64]$a.diskBytes
                    if ($targetSize -gt $currentSize) {
                        $null = Resize-VHD -Path $a.disk -SizeBytes $targetSize
                    }
                }
            }
            $newVMAttempted = $true
            $vm = New-VM -Name $a.name -Path $a.directory -Generation 2 -MemoryStartupBytes $a.memory -VHDPath $a.disk -BootDevice VHD -SwitchName $a.switch
            $vmId = Convert-Guid ([string]$vm.Id)
            if (-not $vmId) { throw 'New-VM did not return a valid VM ID' }
            $setArgs = @{
                VM = $vm
                ProcessorCount = $a.processors
                StaticMemory = $true
                CheckpointType = 'Disabled'
                AutomaticCheckpointsEnabled = $false
                AutomaticStartAction = 'Nothing'
                AutomaticStopAction = 'TurnOff'
            }
            if ($a.notes) { $setArgs.Notes = $a.notes }
            Set-VM @setArgs
            Set-VMProcessor -VM $vm -RelativeWeight $a.weight -ExposeVirtualizationExtensions $a.nested
            Set-VMFirmware -VM $vm -EnableSecureBoot On -SecureBootTemplate $a.template
            Add-VMDvdDrive -VM $vm -Path $a.medium
            if ($a.console) { Set-VMComPort -VM $vm -Number 1 -Path $a.console }

            # With an entry of ours, no other guest can claim this address.
            Get-NetNeighbor -InterfaceIndex $a.interface -IPAddress $a.address -ErrorAction SilentlyContinue | Remove-NetNeighbor -Confirm:$false
            $null = New-NetNeighbor -InterfaceIndex $a.interface -IPAddress $a.address -LinkLayerAddress $a.mac -State Permanent -PolicyStore ActiveStore
            $createdNeighbor = $true
            Set-VMNetworkAdapter -VM $vm -StaticMacAddress ($a.mac -replace '-')
            if (-not $a.unprotected) {
                Set-VMNetworkProtection $vmId $a.hostMac $a.rules
            }
            Start-VM -VM $vm
            $isYield = if ($a.PSObject.Properties['yielding']) { [bool]$a.yielding } else { $a.weight -lt 100 }
            if ($isYield) {
                try { Set-Priority @($vmId) $a.weight $true } catch { } # no reason to end the VM, and yield reports it
            }
            @{ id = $vmId }
        } catch {
            $origErr = $_
            $vmRemoved = $false
            if ($vm) {
                $vmId = Convert-Guid ([string]$vm.Id)
                try {
                    if (-not $vmId) { throw 'New-VM did not return a valid VM ID' }
                    $cur = Get-VM -Id $vmId -ErrorAction Stop
                    if ($cur.State -notin 'Off', 'Saved') {
                        Stop-VM -VM $cur -TurnOff -Force -ErrorAction Stop
                    }
                    Remove-VM -VM $cur -Force -ErrorAction Stop
                    if (@(Get-VMById $vmId).Count -eq 0) {
                        Assert-NoReferencingVM $a
                        $vmRemoved = $true
                    }
                } catch {
                    # Only confirm absence when authoritative CIM queries succeed with no matching
                    # VM and no VM referencing the target directory, disk, or ownership note.
                    try {
                        if ((-not $vmId) -or @(Get-VMById $vmId).Count -eq 0) {
                            Assert-NoReferencingVM $a
                            $vmRemoved = $true
                        }
                    } catch { }
                }
            } elseif ($newVMAttempted) {
                # New-VM may have registered a VM before throwing. Confirm absence before deleting disk/neighbor.
                try {
                    Assert-NoReferencingVM $a
                    $vmRemoved = $true
                } catch { }
            } else {
                # New-VM was never called, so nothing from this call was registered.
                $vmRemoved = $true
            }
            if ($createdNeighbor -and $vmRemoved) {
                $wantMac = ($a.mac -replace '-').ToUpperInvariant()
                Get-NetNeighbor -InterfaceIndex $a.interface -IPAddress $a.address -State Permanent -ErrorAction SilentlyContinue |
                    Where-Object { ($_.LinkLayerAddress -replace '-').ToUpperInvariant() -eq $wantMac } |
                    Remove-NetNeighbor -Confirm:$false -ErrorAction SilentlyContinue
            }
            if ($createdDisk -and $vmRemoved) {
                Remove-Item -LiteralPath $a.disk -Force -ErrorAction SilentlyContinue
            }
            throw $origErr
        }
    }

    # Replaces the L2 protection and port rules of a verified VM. If no matching
    # owned VM is found, confirms no Hyper-V VM references the target before succeeding.
    protect = {
        param($a)
        $found = Select-OwnedVM $a
        if (-not $found) {
            Assert-NoReferencingVMFor $a 'update network rules for'
        } else {
            Set-VMNetworkProtection $found.id $a.hostMac $a.rules
        }
        @{}
    }

    # Removes a verified VM, if it exists. Its files stay, apart from those that Hyper-V made.
    # Returns status='removed' when removed, or status='absent' only after Hyper-V
    # affirmatively confirms no VM references the target directory, disk, or ownership note.
    destroy = {
        param($a)
        $found = Select-OwnedVM $a
        $status = 'absent'
        if ($found) {
            $vm = $null
            try {
                $vm = Get-VM -Id $found.id -ErrorAction Stop
            } catch {
                $origErr = $_
                if (@(Get-VMById $found.id).Count -gt 0) { throw $origErr }
            }
            if ($vm -and $vm.State -notin 'Off', 'Saved') {
                try {
                    Stop-VM -VM $vm -TurnOff -Force -ErrorAction Stop
                } catch {
                    $stopErr = $_
                    $cur = @(Get-VMById $found.id)
                    if ($cur.Count -eq 0 -or [int]$cur[0].EnabledState -in 3, 6) {
                        # Already stopped or removed while Stop-VM ran.
                    } else {
                        # It hangs or is about to start. Re-read and verify the current worker PID before terminating.
                        $workerPid = [int]$cur[0].ProcessID
                        if ($workerPid -le 0) { throw $stopErr }
                        $off = $false
                        try {
                            $killed = Stop-VMWorkerProcess $found.id $workerPid
                            if (-not $killed) { throw $stopErr }
                        } catch {
                            $check = @(Get-VMById $found.id)
                            if ($check.Count -gt 0 -and [int]$check[0].EnabledState -notin 3, 6) { throw }
                            $off = $true
                        }
                        if (-not $off) {
                            $lastErr = $null
                            for ($n = 0; $n -lt 100; $n++) {
                                try {
                                    $cur = @(Get-VMById $found.id)
                                    if ($cur.Count -eq 0 -or [int]$cur[0].EnabledState -in 3, 6) {
                                        $off = $true
                                        break
                                    }
                                    $lastErr = $null
                                } catch {
                                    $lastErr = $_
                                }
                                Start-Sleep -Milliseconds 100
                            }
                            if (-not $off) {
                                if ($lastErr) { throw $lastErr }
                                throw "VM $($found.id) did not stop within 10s after terminating worker process"
                            }
                        }
                    }
                }
            }
            $vm = $null
            try {
                $vm = Get-VM -Id $found.id -ErrorAction Stop
            } catch {
                $origErr = $_
                if (@(Get-VMById $found.id).Count -gt 0) { throw $origErr }
            }
            if ($vm) {
                Remove-VM -VM $vm -Force -ErrorAction Stop
                if (@(Get-VMById $found.id).Count -gt 0) {
                    throw "VM $($found.id) is still registered after Remove-VM"
                }
                $status = 'removed'
            }
        }
        Assert-NoReferencingVM $a
        if ($a.address) {
            $ifIndex = 0
            if ($a.interface) {
                $ifIndex = [int]$a.interface
            } elseif ($a.switch) {
                $nic = Get-VMNetworkAdapter -ManagementOS -SwitchName $a.switch -ErrorAction SilentlyContinue | Select-Object -First 1
                if ($nic) {
                    $adapter = Get-NetAdapter -ErrorAction SilentlyContinue | Where-Object { ($_.MacAddress -replace '-') -eq $nic.MacAddress } | Select-Object -First 1
                    if ($adapter) { $ifIndex = [int]$adapter.ifIndex }
                }
            }
            if ($ifIndex -gt 0) {
                $wantMac = if ($a.mac) { ($a.mac -replace '-').ToUpperInvariant() } else { '' }
                Get-NetNeighbor -InterfaceIndex $ifIndex -IPAddress $a.address -State Permanent -ErrorAction SilentlyContinue |
                    Where-Object { -not $wantMac -or (($_.LinkLayerAddress -replace '-').ToUpperInvariant() -eq $wantMac) } |
                    Remove-NetNeighbor -Confirm:$false -ErrorAction SilentlyContinue
            }
        }
        @{ status = $status }
    }

    # Sets what verified VMs get when there are not enough processors for everybody.
    yield = {
        param($a)
        $isYield = if ($a.PSObject.Properties['yielding']) { [bool]$a.yielding } else { [int]$a.weight -lt 100 }
        $vmIds = @()
        $errs = @()
        foreach ($target in @($a.targets)) {
            if (-not $target) { continue }
            try {
                $found = Select-OwnedVM $target
                if (-not $found) { continue }
                $tw = if ($null -ne $target.weight) { [int]$target.weight } else { [int]$a.weight }
                try {
                    Get-VM -Id $found.id | Set-VMProcessor -RelativeWeight $tw
                    $vmIds += $found.id
                } catch {
                    if (Get-VMById $found.id) { throw } # else it was just removed
                }
            } catch {
                $errs += $_.Exception.Message
            }
        }
        Set-Priority $vmIds $a.weight $isYield
        if ($errs.Count -gt 0) { throw ($errs -join '; ') }
        @{}
    }
}

while ($null -ne ($line = $in.ReadLine())) {
    $answer = @{ id = 0 }
    try {
        $request = ConvertFrom-Json $line
        $answer.id = $request.id
        if ($request.function -ne 'probe' -and -not (Get-Module -Name Hyper-V)) { Import-Module -Name Hyper-V }
        # The last output is what the function returns, whatever a cmdlet printed before.
        $answer.result = @(& $functions[$request.function] $request.argument)[-1]
    } catch {
        $answer.error = ($_.Exception.Message -replace '\s+', ' ').Trim()
        if ($_.InvocationInfo.MyCommand.Name) { $answer.error = "$($_.InvocationInfo.MyCommand.Name): $($answer.error)" }
    }
    $out.Write("`n" + (ConvertTo-Json $answer -Compress -Depth 8) + "`n")
    $out.Flush()
}
