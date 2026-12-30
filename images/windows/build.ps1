#Requires -Version 5.1
#Requires -RunAsAdministrator
#Requires -Modules Hyper-V

<#
.SYNOPSIS
Makes the image that Runherd starts its Windows VMs from. README.md tells the whole story.

.DESCRIPTION
Installs Windows without questions in a new VM, adds what jobs expect, and leaves one .vhdx file for
"runherd image import". With -Refresh it only puts the newest runners into such a file, which takes minutes.

.PARAMETER Iso
Your installation medium: Windows 11, Windows Server 2022 or Windows Server 2025 for x64.

.PARAMETER Edition
What to install, if the medium has several editions. Without it, the script lists them.

.PARAMETER ProductKey
Your product key. Evaluation media need none.

.PARAMETER Provision
A PowerShell script of yours that installs what your jobs need besides. It runs as the user of the jobs, with all rights.
If it ends with an exit code other than 0, as it does after "throw", the build stops.

.PARAMETER WithoutBuildTools
Leaves out the Visual Studio Build Tools, which take most of the time.

.PARAMETER SwitchName
The virtual switch for the VM. It has to lead to a network with DHCP and internet.

.PARAMETER Refresh
A file that this script has made. It stays as it is.

.PARAMETER Output
The .vhdx file to make.

.EXAMPLE
.\build.ps1 -Iso D:\server2025.iso -Edition 'Windows Server 2025 Standard (Desktop Experience)' -Output D:\windows.vhdx

.EXAMPLE
.\build.ps1 -Refresh D:\windows.vhdx -Output D:\windows-may.vhdx
#>
[CmdletBinding(DefaultParameterSetName = 'Build')]
param(
    [Parameter(Mandatory, ParameterSetName = 'Build')]
    [string]$Iso,

    [Parameter(ParameterSetName = 'Build')]
    [string]$Edition,

    [Parameter(ParameterSetName = 'Build')]
    [ValidatePattern('^([A-Za-z0-9]{5}-){4}[A-Za-z0-9]{5}$')]
    [string]$ProductKey,

    [Parameter(ParameterSetName = 'Build')]
    [string]$Provision,

    [Parameter(ParameterSetName = 'Build')]
    [switch]$WithoutBuildTools,

    [Parameter(ParameterSetName = 'Build')]
    [string]$SwitchName = 'Default Switch',

    [Parameter(Mandatory, ParameterSetName = 'Refresh')]
    [string]$Refresh,

    [Parameter(Mandatory)]
    [string]$Output
)

$ErrorActionPreference = 'Stop'
# The line above does not reach commands that are functions of a module, such as New-Partition.
$PSDefaultParameterValues = @{ '*:ErrorAction' = 'Stop' }
$ProgressPreference = 'SilentlyContinue' # showing it would take longer than the downloads
Add-Type -AssemblyName System.IO.Compression.FileSystem

# --- What runs in the VM, as the user runner ---

# Starts when the user logs on, finds the CD that Runherd gives to a VM and hands over to the helper on it.
$start = @'
@echo off
title runherd
rem The disk of a VM can be larger than the image.
start "" /b diskpart.exe /s C:\runherd\extend.txt >nul
for /l %%n in (1,1,60) do (
    for %%d in (D E F G H) do (
        if exist %%d:\bootstrap.json (
            vol %%d: | %SystemRoot%\System32\find.exe /i "RUNHERD" >nul && (
                %%d:\runherd-guest.exe run --bootstrap %%d:\bootstrap.json
                exit
            )
        )
    )
    %SystemRoot%\System32\timeout.exe /t 1 /nobreak >nul
)
echo There is no CD labelled RUNHERD, so there is nothing to do.
'@

$install = {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'
    $setup = 'C:\runherd\setup'

    function Invoke-Program([string]$file, [string]$arguments) {
        Write-Host "$file $arguments"
        $process = Start-Process -FilePath $file -ArgumentList $arguments -PassThru
        $null = $process.Handle # without this, there is no exit code
        $process.WaitForExit()
        # 3010 asks for a restart, which comes after this script.
        if ($process.ExitCode -notin 0, 3010) { throw "$file failed with code $($process.ExitCode)" }
    }

    Write-Host 'Waiting for the internet'
    $clock = [Diagnostics.Stopwatch]::StartNew()
    while (-not (Test-NetConnection -ComputerName aka.ms -Port 443 -InformationLevel Quiet -WarningAction SilentlyContinue)) {
        if ($clock.Elapsed.TotalMinutes -gt 3) {
            throw 'The VM has no internet. The virtual switch (-SwitchName) has to lead to a network with DHCP and a way out without a proxy.'
        }
        Start-Sleep -Seconds 5
    }

    Write-Host 'Switching off what slows jobs down'
    # Windows 11 does not let anyone switch its virus scanner off, but it accepts exceptions. D: is the CD, and 2 means
    # that no files are sent to Microsoft.
    Set-MpPreference -ExclusionPath 'C:\', 'D:\' -SubmitSamplesConsent 2
    Get-Service -Name SysMain, WSearch, DiagTrack, InventorySvc, PcaSvc, edgeupdate, edgeupdatem -ErrorAction Ignore |
        Set-Service -StartupType Disabled
    powercfg.exe /hibernate off
    foreach ($timeout in 'monitor-timeout-ac', 'monitor-timeout-dc', 'standby-timeout-ac', 'standby-timeout-dc') {
        powercfg.exe /change $timeout 0
    }

    Write-Host 'Installing the SSH server'
    $ssh = Get-WindowsCapability -Online | Where-Object { $_.Name -like 'OpenSSH.Server*' }
    if ($ssh.State -ne 'Installed') { $null = Add-WindowsCapability -Online -Name $ssh.Name }
    # The helper starts it for jobs that need it. The first start creates its folder with the right permissions.
    Set-Service -Name sshd -StartupType Manual
    Start-Service -Name sshd
    Stop-Service -Name sshd
    Set-Content -Path C:\ProgramData\ssh\sshd_config -Encoding Ascii -Value @(
        'AuthenticationMethods publickey'
        'PasswordAuthentication no'
        'AuthorizedKeysFile .ssh/authorized_keys __PROGRAMDATA__/ssh/administrators_authorized_keys'
        'Subsystem sftp sftp-server.exe'
    )
    & C:\Windows\System32\OpenSSH\sshd.exe -t
    if ($LASTEXITCODE) { throw 'The SSH server does not accept its configuration.' }
    # Every VM makes its own when it starts the server.
    Remove-Item -Path C:\ProgramData\ssh\ssh_host_*

    Invoke-Program "$setup\git.exe" '/VERYSILENT /NORESTART /NOCANCEL /SP- /CLOSEAPPLICATIONS /RESTARTAPPLICATIONS /o:PathOption=CmdTools /o:BashTerminalOption=ConHost /o:EnableSymlinks=Enabled /COMPONENTS=gitlfs'
    Invoke-Program 'C:\Program Files\Git\cmd\git.exe' 'config --system core.longpaths true'
    Invoke-Program msiexec.exe "/i $setup\node.msi /qn /norestart"
    if (Test-Path -Path $setup\vs_buildtools.exe) {
        Invoke-Program "$setup\vs_buildtools.exe" '--quiet --wait --norestart --nocache --add Microsoft.VisualStudio.Workload.VCTools --add Microsoft.VisualStudio.Workload.ManagedDesktopBuildTools --includeRecommended'
    }

    # Git's bash comes first, because Windows can have one that only starts WSL.
    $path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
    [Environment]::SetEnvironmentVariable('Path', "C:\Program Files\Git\bin;C:\runherd\bin;$path;C:\Program Files\PowerShell\7", 'Machine')
    # Git would open a window to ask for a password, and the job would wait for it.
    [Environment]::SetEnvironmentVariable('GCM_INTERACTIVE', 'Never', 'Machine')
    Set-ExecutionPolicy -ExecutionPolicy Bypass -Scope LocalMachine -Force
    # After 42 days Windows would ask for a new password instead of logging on.
    Set-LocalUser -Name runner -PasswordNeverExpires $true

    $task = @{
        TaskName = 'runherd'
        Action = New-ScheduledTaskAction -Execute cmd.exe -Argument '/d /c C:\runherd\start.cmd' -WorkingDirectory C:\runherd
        Trigger = New-ScheduledTaskTrigger -AtLogOn -User runner
        Principal = New-ScheduledTaskPrincipal -UserId runner -LogonType Interactive -RunLevel Highest
        # By default, tasks have a low priority, end after three days and do not run on batteries, which VMs on a laptop have.
        Settings = New-ScheduledTaskSettingsSet -Priority 4 -ExecutionTimeLimit ([TimeSpan]::Zero) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
    }
    $null = Register-ScheduledTask @task -Force

    # Windows Server can do without the scanner. This comes last, as nothing else can be installed before the restart.
    if (Get-Command -Name Uninstall-WindowsFeature -ErrorAction Ignore) { $null = Uninstall-WindowsFeature -Name Windows-Defender }
}

# This comes after a restart, when everything is as it will be in a VM for jobs.
$finish = {
    $ErrorActionPreference = 'Stop'

    # This is the first logon with the task runherd. 0x41303 is a task that has never run.
    for ($n = 0; (Get-ScheduledTaskInfo -TaskName runherd).LastTaskResult -eq 0x41303; $n++) {
        if ($n -eq 60) { throw 'The task runherd did not start when the user logged on.' }
        Start-Sleep -Seconds 1
    }
    foreach ($tool in 'git', 'bash', 'node', 'pwsh', 'gitlab-runner') {
        $version = @(& $tool --version)[0]
        if ($LASTEXITCODE) { throw "$tool does not work." }
        Write-Host "${tool}: $version"
    }

    Write-Host 'Switching off what starts by itself'
    # Windows makes up for tasks whose time has passed. For an image that is days old, it would do so in every VM.
    $null = Get-ScheduledTask |
        Where-Object { $_.TaskName -eq 'ServerManager' -or ($_.Triggers | Where-Object { $_.StartBoundary }) } |
        Where-Object { $_.TaskName -notlike 'runherd*' } |
        Disable-ScheduledTask -ErrorAction SilentlyContinue
    foreach ($key in 'HKLM:\SOFTWARE', 'HKLM:\SOFTWARE\WOW6432Node', 'HKCU:\Software') {
        $key += '\Microsoft\Windows\CurrentVersion\Run'
        if (Test-Path -Path $key) { Clear-Item -Path $key }
    }
    # The machine that runs the VMs decides who may reach them. In here, a firewall would only open windows to ask about
    # servers that jobs start.
    Set-NetFirewallProfile -All -Enabled False

    Write-Host 'Compiling the parts of .NET that Windows would compile later'
    foreach ($ngen in Get-Item -Path C:\Windows\Microsoft.NET\Framework*\v4*\ngen.exe) { $null = & $ngen executeQueuedItems }
}

# --- What runs here ---

function Write-Step([string]$text) { Write-Host "$(Get-Date -Format HH:mm)  $text" }

function Invoke-Native([string]$program) {
    $null = & $program @args
    if ($LASTEXITCODE) { throw "$program $args failed with code $LASTEXITCODE" }
}

# Downloads a file, unless it is there from an earlier run, and returns its path.
function Get-File([string]$url, [string]$name, [string]$checksum) {
    $file = Join-Path $downloads $name
    if (-not (Test-Path -LiteralPath $file) -or (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash -ne $checksum) {
        Write-Step "Downloading $url"
        Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $file
        if ((Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash -ne $checksum) {
            throw "$url does not match the checksum that is published for it. Try again, and do not trust it if this stays."
        }
    }
    $file
}

# Downloads a file of the latest release of a project on GitHub, which publishes a checksum for each.
# In its name, {0} is the version.
function Get-Release([string]$repository, [string]$name) {
    $release = Invoke-RestMethod -UseBasicParsing -Uri "https://api.github.com/repos/$repository/releases/latest"
    $name = $name -f $release.tag_name.TrimStart('v')
    $asset = @($release.assets | Where-Object { $_.name -like $name })
    if ($asset.Count -ne 1 -or $asset[0].digest -notlike 'sha256:*') {
        throw "The latest release of https://github.com/$repository has no file $name with a checksum."
    }
    Get-File $asset[0].browser_download_url $asset[0].name $asset[0].digest.Substring(7)
}

# Returns the checksum of a file from a published list.
function Get-Checksum([string]$url, [string]$name) {
    $list = Join-Path $downloads 'checksums.txt'
    Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $list
    foreach ($line in Get-Content -LiteralPath $list) {
        $checksum, $file = $line -split '\s+', 2
        if ($file -eq $name) { return $checksum }
    }
    throw "$url has no checksum for $name."
}

# Runs a script block while the disk is mounted, with the number that Windows gave to it.
function Use-Disk([scriptblock]$script, [switch]$ReadOnly) {
    $disk = Mount-VHD -Path $vhd -NoDriveLetter -ReadOnly:$ReadOnly -Passthru
    try { & $script $disk.DiskNumber } finally { Dismount-VHD -Path $vhd }
}

# Returns a drive, such as W:, for the partition with a type. Windows does not always assign one at once.
function Get-Drive([int]$disk, [string]$type) {
    $partition = Get-Partition -DiskNumber $disk | Where-Object { $_.GptType -eq $type }
    if (-not $partition) { throw 'There is no Windows on this disk that this script has installed.' }
    for ($n = 0; $n -lt 30; $n++) {
        $partition | Add-PartitionAccessPath -AssignDriveLetter -ErrorAction SilentlyContinue
        $letter = ($partition | Get-Partition).DriveLetter
        if ($letter -match '[A-Z]') { return "${letter}:" }
        Start-Sleep -Seconds 1
    }
    throw 'Windows gives no drive letter to the disk of the image. Free one and try again.'
}

# Windows and bcdboot can choose a boot manager with a signature of 2023, if the machine that they run on knows it. Where
# Hyper-V does not know it, a VM would not start from it. This takes the one with the old signature, which all know.
function Set-BootManager([string]$boot, [string]$drive) {
    foreach ($file in 'Boot\bootx64.efi', 'Microsoft\Boot\bootmgfw.efi') {
        Copy-Item -Path $drive\Windows\Boot\EFI\bootmgfw.efi -Destination $boot\EFI\$file -Force
    }
}

# Changes the registry of the Windows on the disk: values by name, by key. Numbers become DWORDs.
function Set-Registry([string]$hive, [hashtable]$keys) {
    Invoke-Native reg.exe load $root $hive
    try {
        foreach ($key in $keys.Keys) {
            Invoke-Native reg.exe add "$root\$key" /f
            foreach ($name in $keys[$key].Keys) {
                $value = $keys[$key][$name]
                $type = if ($value -is [int]) { 'REG_DWORD' } else { 'REG_SZ' }
                Invoke-Native reg.exe add "$root\$key" /v $name /t $type /d $value /f
            }
        }
    } finally {
        Invoke-Native reg.exe unload $root
    }
}

# Puts the newest runners on the disk, in place of older ones.
function Install-Runners([string]$drive) {
    $runner = "$drive\runherd\runner"
    if (Test-Path -Path $runner) { Remove-Item -Path $runner -Recurse -Force }
    [IO.Compression.ZipFile]::ExtractToDirectory($githubRunner, $runner)
    $version = [IO.Path]::GetFileNameWithoutExtension($githubRunner).Split('-')[-1]
    Set-Content -Path $runner\runherd-version -Value $version -Encoding Ascii
    $null = New-Item -Path $drive\runherd\bin -ItemType Directory -Force
    Copy-Item -LiteralPath $gitlabRunner -Destination $drive\runherd\bin\gitlab-runner.exe -Force
}

# Returns a session in the VM as soon as Windows is installed and the user runner has a desktop. This needs no network.
function Connect-Guest {
    $clock = [Diagnostics.Stopwatch]::StartNew()
    while ($true) {
        $session = $null
        $answer = 'the user is not logged on yet'
        try {
            $session = New-PSSession -VMId $vm.Id -Credential $credential
            $ready = Invoke-Command -Session $session {
                $state = (Get-ItemProperty -Path HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Setup\State).ImageState
                $desktops = @(Get-Process -Name explorer -IncludeUserName -ErrorAction Ignore)
                $state -eq 'IMAGE_STATE_COMPLETE' -and $desktops.UserName -like '*\runner'
            }
            if ($ready) { return $session }
        } catch {
            $answer = $_.Exception.Message
        }
        if ($session) { Remove-PSSession -Session $session }
        if ($clock.Elapsed.TotalMinutes -gt 45) {
            throw "Windows in the VM is not ready after 45 minutes. Its screen shows why; often the product key does not fit the edition. The last answer was: $answer"
        }
        Start-Sleep -Seconds 5
    }
}

# Runs a script of the folder setup in the VM and shows what it prints. It runs like jobs do: as a task with all rights
# and with the desktop of the user.
function Invoke-Step([string]$name, [int]$minutes) {
    $session = Connect-Guest
    Write-Step "Running $name.ps1 in the VM"
    try {
        Invoke-Command -Session $session -ArgumentList $name, $minutes -ScriptBlock {
            param($name, $minutes)
            $ErrorActionPreference = 'Stop'
            $script = "C:\runherd\setup\$name.ps1"
            $log = "C:\runherd\setup\$name.log"
            $null = New-Item -Path $log -ItemType File -Force
            $encoding = [Text.Encoding]::GetEncoding([Globalization.CultureInfo]::CurrentCulture.TextInfo.OEMCodePage)
            $reader = [IO.StreamReader]::new([IO.File]::Open($log, 'Open', 'Read', 'ReadWrite'), $encoding)

            $task = @{
                TaskName = "runherd-$name"
                Action = New-ScheduledTaskAction -Execute cmd.exe -Argument "/d /c powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $script > $log 2>&1" -WorkingDirectory C:\runherd\setup
                Principal = New-ScheduledTaskPrincipal -UserId runner -LogonType Interactive -RunLevel Highest
                Settings = New-ScheduledTaskSettingsSet -Priority 4 -ExecutionTimeLimit (New-TimeSpan -Minutes $minutes) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
            }
            $null = Register-ScheduledTask @task -Force
            Start-ScheduledTask -TaskName $task.TaskName
            $clock = [Diagnostics.Stopwatch]::StartNew()
            do {
                Start-Sleep -Seconds 2
                $result = (Get-ScheduledTaskInfo -TaskName $task.TaskName).LastTaskResult
                $reader.ReadToEnd()
                # 0x41301 is a running task, 0x41303 one that has not run yet, and 0x41306 one that was stopped.
            } while ($result -in 0x41301, 0x41303 -and $clock.Elapsed.TotalMinutes -lt $minutes + 1)
            $reader.Close()
            Unregister-ScheduledTask -TaskName $task.TaskName -Confirm:$false
            if ($result -in 0x41301, 0x41303, 0x41306) { throw "$name.ps1 did not end within $minutes minutes." }
            if ($result) { throw "$name.ps1 failed with code $result. Its last lines are above." }
        } | ForEach-Object { Write-Host $_ -NoNewline }
    } finally {
        Remove-PSSession -Session $session
    }
}

# Shuts Windows down and waits until it is off. With new parts to set up, it takes its time.
function Stop-Guest {
    $session = Connect-Guest
    Invoke-Command -Session $session { shutdown.exe /s /t 5 }
    Remove-PSSession -Session $session
    $clock = [Diagnostics.Stopwatch]::StartNew()
    while ((Get-VM -Id $vm.Id).State -ne 'Off') {
        if ($clock.Elapsed.TotalMinutes -gt 30) { throw 'Windows in the VM has not shut down within 30 minutes.' }
        Start-Sleep -Seconds 2
    }
}

# --- Checks ---

$paths = $ExecutionContext.SessionState.Path # it knows the current folder, which .NET does not
$Output = $paths.GetUnresolvedProviderPathFromPSPath($Output)
if ($Output -notmatch '^[A-Za-z]:\\.+\.vhdx$') { throw "-Output has to be a .vhdx file on a disk of this machine, not $Output." }
if (Test-Path -LiteralPath $Output) { throw "$Output exists already. Choose another name." }
if ($Refresh) {
    $old = Get-Item -LiteralPath $Refresh
    $space = $old.Length + 5GB
} else {
    $Iso = (Get-Item -LiteralPath $Iso).FullName
    if ($Provision) { $Provision = (Get-Item -LiteralPath $Provision).FullName }
    $switches = @(Get-VMSwitch | ForEach-Object { $_.Name })
    if ($switches -notcontains $SwitchName) {
        throw "There is no virtual switch '$SwitchName', only [$($switches -join '], [')]. Choose one with -SwitchName, or make one: New-VMSwitch -Name external -NetAdapterName <a network adapter of this machine>"
    }
    $space = 60GB
}

# The types of the partitions that Windows is on and that a machine starts from.
$ordinary = '{ebd0a0a2-b9e5-4433-87c0-68b6b72699c7}'
$system = '{c12a7328-f81f-11d2-ba4b-00a0c93ec93b}'
$root = 'HKLM\runherd-image'
$work = "$Output.work"
$downloads = "$work\downloads"
$vhd = "$work\disk.vhdx"
$vm = $null
try {
    # --- What an earlier run has left behind ---

    foreach ($leftover in @(Get-VM | Where-Object { "$($_.Path)".StartsWith("$work\", 'OrdinalIgnoreCase') })) {
        if ($leftover.State -ne 'Off') { Stop-VM -VM $leftover -TurnOff -Force }
        Remove-VM -VM $leftover -Force
    }
    if ([Microsoft.Win32.Registry]::LocalMachine.GetSubKeyNames() -contains 'runherd-image') { Invoke-Native reg.exe unload $root }
    if (Test-Path -LiteralPath $vhd) {
        try { Dismount-VHD -Path $vhd } catch { } # it is mounted only if that run was killed
        Remove-Item -LiteralPath $vhd -Force
    }
    $null = New-Item -Path $downloads -ItemType Directory -Force
    $free = [IO.DriveInfo]::new($Output.Substring(0, 2)).AvailableFreeSpace
    if ($free -lt $space) {
        throw ('This needs {0:n0} GB on drive {1}, but only {2:n0} GB are free.' -f ($space / 1GB), $Output.Substring(0, 2), ($free / 1GB))
    }

    # --- The medium ---

    if (-not $Refresh) {
        Write-Step "Reading $Iso"
        if (-not (Get-DiskImage -ImagePath $Iso).Attached) { $null = Mount-DiskImage -ImagePath $Iso }
        $sources = "$((Get-DiskImage -ImagePath $Iso | Get-Volume).DriveLetter):\sources"
        $wim = Get-Item -Path $sources\install.wim, $sources\install.esd -ErrorAction SilentlyContinue | Select-Object -First 1
        if (-not $wim) { throw "$Iso is not a medium for installing Windows, because it has no install.wim." }
        # 9 is x64. Without a desktop, jobs cannot open windows.
        $editions = @(Get-WindowsImage -ImagePath $wim.FullName |
            ForEach-Object { Get-WindowsImage -ImagePath $wim.FullName -Index $_.ImageIndex } |
            Where-Object { $_.Architecture -eq 9 -and $_.InstallationType -ne 'Server Core' })
        if (-not $editions) { throw "$Iso has no Windows for x64 with a desktop." }
        $image = @($editions | Where-Object { -not $Edition -or $_.ImageName -eq $Edition })
        if ($image.Count -ne 1) { throw "Choose what to install with -Edition: '$($editions.ImageName -join "', '")'" }
        $image = $image[0]
    }

    # --- Downloads ---

    $githubRunner = Get-Release actions/runner 'actions-runner-win-x64-{0}.zip'
    $gitlab = 'https://s3.dualstack.us-east-1.amazonaws.com/gitlab-runner-downloads/latest'
    $file = 'binaries/gitlab-runner-windows-amd64.exe'
    $gitlabRunner = Get-File $gitlab/$file gitlab-runner.exe (Get-Checksum $gitlab/release.sha256 $file)

    if ($Refresh) {
        Write-Step "Copying $($old.FullName)"
        Copy-Item -LiteralPath $old.FullName -Destination $vhd
        (Get-Item -LiteralPath $vhd).IsReadOnly = $false
        Use-Disk {
            param($disk)
            $drive = Get-Drive $disk $ordinary
            if (-not (Test-Path -Path $drive\runherd\runner)) { throw "$($old.FullName) was not made by this script, because it has no folder \runherd\runner." }
            Install-Runners $drive
        }
    } else {
        $powershell = Get-Release PowerShell/PowerShell 'PowerShell-{0}-win-x64.zip'
        $installers = @{ 'git.exe' = Get-Release git-for-windows/git 'Git-*-64-bit.exe' }
        $releases = Invoke-RestMethod -UseBasicParsing -Uri https://nodejs.org/dist/index.json
        $node = @($releases | Where-Object { $_.lts })[0].version
        $file = "node-$node-x64.msi"
        $installers['node.msi'] = Get-File https://nodejs.org/dist/$node/$file $file (
            Get-Checksum https://nodejs.org/dist/$node/SHASUMS256.txt $file)
        if (-not $WithoutBuildTools) {
            # Microsoft publishes no checksum for this small program, which loads the rest, but signs it.
            $tools = "$downloads\vs_buildtools.exe"
            Invoke-WebRequest -UseBasicParsing -Uri https://aka.ms/vs/stable/vs_buildtools.exe -OutFile $tools
            $signature = Get-AuthenticodeSignature -LiteralPath $tools
            if ($signature.Status -ne 'Valid' -or $signature.SignerCertificate.Subject -notlike '*O=Microsoft Corporation*') {
                throw "$tools has no valid signature of Microsoft."
            }
            $installers['vs_buildtools.exe'] = $tools
        }

        # --- A disk with Windows, ready for its first start ---

        Write-Step "Copying $($image.ImageName) to a new disk"
        $password = 'Rh-' + [guid]::NewGuid().ToString('N')
        $null = New-VHD -Path $vhd -Dynamic -SizeBytes 64GB -BlockSizeBytes 1MB
        Use-Disk {
            param($disk)
            Initialize-Disk -Number $disk -PartitionStyle GPT
            # Only ordinary partitions can be formatted, so the one to start from gets its type afterwards.
            $partition = New-Partition -DiskNumber $disk -Size 260MB -GptType $ordinary
            $null = Format-Volume -Partition $partition -FileSystem FAT32 -Force -Confirm:$false
            $partition | Set-Partition -GptType $system
            $partition = New-Partition -DiskNumber $disk -UseMaximumSize -GptType $ordinary
            $null = Format-Volume -Partition $partition -FileSystem NTFS -Force -Confirm:$false
            $boot = Get-Drive $disk $system
            $drive = Get-Drive $disk $ordinary
            $null = Expand-WindowsImage -ImagePath $wim.FullName -Index $image.ImageIndex -ApplyPath "$drive\"
            # The last option says that the disk is for another machine. Versions before 2026 do not know it.
            $null = & bcdboot.exe $drive\Windows /s $boot /f UEFI /offline
            if ($LASTEXITCODE -or -not (Test-Path -Path $boot\EFI\Microsoft\Boot\BCD)) {
                Invoke-Native bcdboot.exe $drive\Windows /s $boot /f UEFI
            }
            Set-BootManager $boot $drive

            Set-Registry $drive\Windows\System32\config\SOFTWARE @{
                # Every job is an administrator, so nobody has to be asked.
                'Microsoft\Windows\CurrentVersion\Policies\System' = @{ EnableLUA = 0; EnableFirstLogonAnimation = 0 }
                'Policies\Microsoft\Windows\OOBE' = @{ DisablePrivacyExperience = 1 }
                'Policies\Microsoft\Windows\DataCollection' = @{ AllowTelemetry = 0 }
                'Policies\Microsoft\Windows\WindowsUpdate\AU' = @{ NoAutoUpdate = 1 }
                'Policies\Microsoft\WindowsStore' = @{ AutoDownload = 2 }
                'Policies\Microsoft\Windows Defender Security Center\Notifications' = @{ DisableNotifications = 1 }
                'Microsoft\Windows NT\CurrentVersion\Schedule\Maintenance' = @{ MaintenanceDisabled = 1 }
                # A program that crashes must not wait for someone who closes the message.
                'Microsoft\Windows\Windows Error Reporting' = @{ DontShowUI = 1 }
                # Without it, Invoke-WebRequest of Windows PowerShell waits for the first start of Internet Explorer.
                'Policies\Microsoft\Internet Explorer\Main' = @{ DisableFirstRunCustomize = 1 }
            }
            Set-Registry $drive\Windows\System32\config\SYSTEM @{
                'ControlSet001\Control\FileSystem' = @{ LongPathsEnabled = 1 }
                'ControlSet001\Control\Network\NewNetworkWindowOff' = @{}
            }
            # Every new user starts with these.
            Set-Registry $drive\Users\Default\NTUSER.DAT @{
                # A click into a console window would stop the program in it.
                'Console' = @{ QuickEdit = 0 }
                # This is the plain console of Windows. Windows Terminal takes longer to start.
                'Console\%%Startup' = @{
                    DelegationConsole = '{B23D10C0-E52E-411E-9D5B-C09FDF709C7D}'
                    DelegationTerminal = '{B23D10C0-E52E-411E-9D5B-C09FDF709C7D}'
                }
                # Windows Server 2025 asks about diagnostic data, and Windows 11 wants to finish setting up the device.
                'Software\Microsoft\Windows\CurrentVersion\Privacy' = @{
                    PrivacyConsentPresentationVersion = 3; PrivacyConsentSettingsValidMask = 4; PrivacyConsentSettingsVersion = 5
                }
                'Software\Microsoft\Windows\CurrentVersion\UserProfileEngagement' = @{ ScoobeSystemSettingEnabled = 0 }
            }

            Install-Runners $drive
            [IO.Compression.ZipFile]::ExtractToDirectory($powershell, "$drive\Program Files\PowerShell\7")
            Set-Content -Path $drive\runherd\start.cmd -Value ($start -split '\r?\n') -Encoding Ascii
            Set-Content -Path $drive\runherd\extend.txt -Value 'select volume=C', 'extend noerr' -Encoding Ascii
            $setup = "$drive\runherd\setup"
            $null = New-Item -Path $setup -ItemType Directory
            foreach ($name in $installers.Keys) { Copy-Item -LiteralPath $installers[$name] -Destination $setup\$name }
            Set-Content -Path $setup\install.ps1 -Value $install -Encoding Ascii
            Set-Content -Path $setup\finish.ps1 -Value $finish -Encoding Ascii
            if ($Provision) { Copy-Item -LiteralPath $Provision -Destination $setup\provision.ps1 }

            $language = "$(@($image.Languages)[0])".Split(' ')[0]
            $answers = [IO.File]::ReadAllText("$PSScriptRoot\autounattend.xml").Replace('{language}', $language).Replace('{password}', $password)
            $answers = if ($ProductKey) { $answers.Replace('{key}', $ProductKey) } else { $answers.Replace('<ProductKey>{key}</ProductKey>', '') }
            [IO.File]::WriteAllText("$drive\unattend.xml", $answers)
        }

        # --- The installation ---

        Write-Step 'Installing Windows in a VM'
        $credential = [pscredential]::new('runner', (ConvertTo-SecureString -String $password -AsPlainText -Force))
        $machine = @{
            Name = "Runherd image $([IO.Path]::GetFileNameWithoutExtension($Output))"
            Path = $work
            Generation = 2
            MemoryStartupBytes = 4GB
            VHDPath = $vhd
            BootDevice = 'VHD'
            SwitchName = $SwitchName
        }
        $vm = New-VM @machine
        $processors = [Math]::Min(8, [Environment]::ProcessorCount)
        Set-VM -VM $vm -ProcessorCount $processors -StaticMemory -CheckpointType Disabled -AutomaticCheckpointsEnabled $false
        Start-VM -VM $vm
        Invoke-Step install 240
        Stop-Guest
        Start-VM -VM $vm
        Invoke-Step finish 60
        if ($Provision) { Invoke-Step provision 240 }
        Stop-Guest
        # What Windows does once after such changes, it does now and not in every VM.
        Write-Step 'Starting it once more'
        Start-VM -VM $vm
        Remove-PSSession -Session (Connect-Guest)
        Start-Sleep -Seconds 120
        Stop-Guest
        Remove-VM -VM $vm -Force
        $vm = $null

        Use-Disk {
            param($disk)
            $drive = Get-Drive $disk $ordinary
            foreach ($rubbish in 'runherd\setup', 'unattend.xml', 'Windows\Panther\unattend.xml', 'pagefile.sys', 'swapfile.sys',
                'Windows\Temp\*', 'Windows\SoftwareDistribution\Download\*', 'Users\runner\AppData\Local\Temp\*') {
                Remove-Item -Path $drive\$rubbish -Recurse -Force -ErrorAction SilentlyContinue
            }
            Set-BootManager (Get-Drive $disk $system) $drive
        }
    }

    # --- The image ---

    Write-Step 'Compacting the image'
    Use-Disk { Optimize-VHD -Path $vhd -Mode Full } -ReadOnly
    Move-Item -LiteralPath $vhd -Destination $Output
    Remove-Item -LiteralPath $work -Recurse -Force
    Write-Step ('Done: {0} ({1:n1} GB)' -f $Output, ((Get-Item -LiteralPath $Output).Length / 1GB))
    Write-Host "`nNext, on a machine of your Runherd server:`n  runherd image import windows-x64 `"$Output`""
    Write-Host "Then, on the server itself:`n  runherd image list`n  runherd image activate ID"
} catch {
    if ($vm) { Write-Warning "The VM stays as it is until the next run, so that you can have a look: vmconnect.exe localhost `"$($vm.Name)`" (user runner, password $password)" }
    throw
} finally {
    if ($Iso) { $null = Dismount-DiskImage -ImagePath $Iso -ErrorAction SilentlyContinue }
}
