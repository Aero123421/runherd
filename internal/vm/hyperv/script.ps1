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

# Returns our VMs. This takes a few milliseconds, Get-VM that long for every VM.
function Get-OurVM {
    $query = "SELECT Name, ElementName, EnabledState, ProcessID FROM Msvm_ComputerSystem WHERE ElementName LIKE 'runherd-%'"
    # This machine is in the list as well. Its name is no GUID.
    Get-CimInstance -Namespace $hyperv -Query $query | Where-Object { $_.Name -as [guid] }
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

# Replaces all rules on the port of a VM. Add-VMNetworkAdapterExtendedAcl takes one rule
# per call and some time for each. This is the interface below it, which takes all at once.
function Set-PortRule($id, $rules) {
    $service = Get-WmiObject -Namespace $hyperv -Class Msvm_VirtualSystemManagementService
    $computer = Get-WmiObject -Namespace $hyperv -Class Msvm_ComputerSystem -Filter "Name = '$id'"
    $port = $null
    foreach ($settings in $computer.GetRelated('Msvm_VirtualSystemSettingData', 'Msvm_SettingsDefineState', $null, $null, $null, $null, $false, $null)) {
        foreach ($p in $settings.GetRelated('Msvm_EthernetPortAllocationSettingData', 'Msvm_VirtualSystemSettingDataComponent', $null, $null, $null, $null, $false, $null)) { $port = $p }
    }
    if (-not $port) { throw 'the VM has no network adapter' }

    # The rule with the largest weight decides, so the first of the list needs the largest.
    # New rules get a thousand weights that no old one uses. They all exist before the old
    # ones go, so that the port is never without a complete set.
    $old = @(Get-PortRule $port)
    $used = @($old | ForEach-Object { [int][Math]::Floor($_.Weight / 1000) })
    $weight = 1000 * (1..64 | Where-Object { $used -notcontains $_ } | Select-Object -First 1) + 999
    $class = [wmiclass]"\\.\${hyperv}:Msvm_EthernetSwitchPortExtendedAclSettingData"
    $new = foreach ($rule in $rules) {
        $setting = $class.CreateInstance()
        foreach ($p in $rule.PSObject.Properties) { $setting.($p.Name) = $p.Value }
        $setting.Weight = $weight--
        $setting.GetText([Management.TextFormat]::WmiDtd20)
    }
    $add = $service.GetMethodParameters('AddFeatureSettings')
    $add.AffectedConfiguration = $port.__PATH
    $add.FeatureSettings = [string[]]$new
    Wait-Result ($service.InvokeMethod('AddFeatureSettings', $add, $null))
    if ($old) {
        $remove = $service.GetMethodParameters('RemoveFeatureSettings')
        $remove.FeatureSettings = [string[]]@($old | ForEach-Object { $_.__PATH })
        Wait-Result ($service.InvokeMethod('RemoveFeatureSettings', $remove, $null))
    }
    $count = @(Get-PortRule $port).Count
    if ($count -ne @($rules).Count) { throw "Hyper-V has $count rules for the network instead of $(@($rules).Count)" }
}

# Lets VMs run only while nothing else needs the processors, or like everything else again.
# Windows 11 does not go by the weight of a VM. There, the processors of a VM are threads of a
# process called vmmem, which belongs to the account of the VM.
function Set-Priority($ids, $weight) {
    $priority = if ($weight -lt 100) { 'Idle' } else { 'Normal' }
    foreach ($p in Get-Process -Name vmmem* -IncludeUserName) {
        if (($p.UserName -split '\\')[-1] -notin $ids) { continue }
        try { $p.PriorityClass = $priority } catch { if (-not $p.HasExited) { throw } }
    }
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

    list = {
        @{ vms = @(Get-OurVM | ForEach-Object { @{ name = $_.ElementName; state = $_.EnabledState } }) }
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
        $about = "For $($a.subnet), port $($a.port), adapter $($adapter.InterfaceGuid)"
        $guests = @{
            Name = "$($a.name)-guests"; DisplayName = 'Runherd: guests may reach the agent'
            Protocol = 'TCP'; LocalAddress = $a.address; LocalPort = $a.port; RemoteAddress = $a.subnet
        }
        $builds = @{
            Name = "$($a.name)-builds"; DisplayName = 'Runherd: image builds may ask for an address'
            Protocol = 'UDP'; LocalPort = 67; RemotePort = 68; InterfaceAlias = $adapter.Name
        }
        foreach ($rule in $guests, $builds) {
            $old = Get-NetFirewallRule -Name $rule.Name -ErrorAction SilentlyContinue
            if ($old -and $old.Description -eq $about -and $old.Enabled -eq 'True' -and $old.Action -eq 'Allow') { continue }
            if ($old) { Remove-NetFirewallRule -Name $rule.Name -Confirm:$false }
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
        Get-NetFirewallRule -Name "$($a.name)-guests", "$($a.name)-builds" -ErrorAction SilentlyContinue | Remove-NetFirewallRule -Confirm:$false
        Get-VMSwitch | Where-Object { $_.Name -eq $a.name } | Remove-VMSwitch -Force
        @{}
    }

    # Creates a VM and starts it, see machine in hyperv.go.
    start = {
        param($a)
        if ($a.parent) { $null = New-VHD -Differencing -Path $a.disk -ParentPath $a.parent -SizeBytes $a.diskBytes }
        $vm = New-VM -Name $a.name -Path $a.directory -Generation 2 -MemoryStartupBytes $a.memory -VHDPath $a.disk -BootDevice VHD -SwitchName $a.switch
        Set-VM -VM $vm -ProcessorCount $a.processors -StaticMemory -CheckpointType Disabled -AutomaticCheckpointsEnabled $false -AutomaticStartAction Nothing -AutomaticStopAction TurnOff
        Set-VMProcessor -VM $vm -RelativeWeight $a.weight -ExposeVirtualizationExtensions $a.nested
        Set-VMFirmware -VM $vm -EnableSecureBoot On -SecureBootTemplate $a.template
        Add-VMDvdDrive -VM $vm -Path $a.medium
        if ($a.console) { Set-VMComPort -VM $vm -Number 1 -Path $a.console }

        # With an entry of ours, no other guest can claim this address.
        Get-NetNeighbor -InterfaceIndex $a.interface -IPAddress $a.address -ErrorAction SilentlyContinue | Remove-NetNeighbor -Confirm:$false
        $null = New-NetNeighbor -InterfaceIndex $a.interface -IPAddress $a.address -LinkLayerAddress $a.mac -State Permanent -PolicyStore ActiveStore
        Set-VMNetworkAdapter -VM $vm -StaticMacAddress ($a.mac -replace '-')
        if (-not $a.unprotected) {
            Set-VMNetworkAdapter -VM $vm -MacAddressSpoofing Off -DhcpGuard On -RouterGuard On
            # A guest exchanges frames with this machine only. The most exact address decides.
            Add-VMNetworkAdapterAcl -VM $vm -RemoteMacAddress ANY -Direction Both -Action Deny
            Add-VMNetworkAdapterAcl -VM $vm -RemoteMacAddress $a.hostMac -Direction Both -Action Allow
            Add-VMNetworkAdapterAcl -VM $vm -RemoteMacAddress FF-FF-FF-FF-FF-FF -Direction Outbound -Action Allow
            Set-PortRule $vm.Id $a.rules
        }
        Start-VM -VM $vm
        if ($a.weight -lt 100) {
            try { Set-Priority "$($vm.Id)" $a.weight } catch { } # no reason to end the VM, and yield reports it
        }
        @{}
    }

    # Replaces the rules of a VM, if it exists.
    protect = {
        param($a)
        Get-OurVM | Where-Object { $_.ElementName -eq $a.name } | ForEach-Object { Set-PortRule $_.Name $a.rules }
        @{}
    }

    # Removes a VM, if it exists. Its files stay, apart from those that Hyper-V made.
    destroy = {
        param($a)
        foreach ($found in @(Get-OurVM | Where-Object { $_.ElementName -eq $a.name })) {
            $vm = Get-VM -Id $found.Name
            if ($vm.State -notin 'Off', 'Saved') {
                try {
                    Stop-VM -VM $vm -TurnOff -Force
                } catch {
                    # It hangs or is about to start. Without its process it is off.
                    if (-not $found.ProcessID) { throw }
                    Stop-Process -Id $found.ProcessID -Force
                    for ($n = 0; $n -lt 100 -and (Get-VM -Id $found.Name).State -ne 'Off'; $n++) { Start-Sleep -Milliseconds 100 }
                }
            }
            Remove-VM -VM $vm -Force
        }
        if ($a.address) { Get-NetNeighbor -IPAddress $a.address -State Permanent -ErrorAction SilentlyContinue | Remove-NetNeighbor -Confirm:$false }
        @{}
    }

    # Sets what all VMs get when there are not enough processors for everybody.
    yield = {
        param($a)
        $vms = @(Get-OurVM)
        foreach ($vm in $vms) {
            try {
                Set-VMProcessor -VMName $vm.ElementName -RelativeWeight $a.weight
            } catch {
                if (Get-OurVM | Where-Object { $_.Name -eq $vm.Name }) { throw } # else it was just removed
            }
        }
        Set-Priority $vms.Name $a.weight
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
