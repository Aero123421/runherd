# Installs or updates Runherd on Windows. Run it in a terminal that was opened with "Run as administrator":
#
#   irm https://raw.githubusercontent.com/Aero123421/runherd/main/install.ps1 | iex
#
# $env:RUNHERD_VERSION = 'v1.2.3' picks a release.

& { # what is set in here does not outlive the script
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue' # the progress bar makes downloads many times slower

    $identity = [Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()
    if (-not $identity.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
        throw 'This needs administrator rights: open the terminal with "Run as administrator".'
    }
    if ($env:PROCESSOR_ARCHITECTURE -ne 'AMD64') {
        throw "There is no Runherd for Windows on $env:PROCESSOR_ARCHITECTURE."
    }

    $file = 'runherd-windows-x64.exe'
    $releases = 'https://github.com/Aero123421/runherd/releases'
    $from = if ($env:RUNHERD_VERSION) { "$releases/download/$env:RUNHERD_VERSION" } else { "$releases/latest/download" }
    $dir = Join-Path $env:ProgramFiles 'Runherd'
    $program = Join-Path $dir 'runherd.exe'
    New-Item -ItemType Directory -Force $dir | Out-Null

    $sums = (Invoke-WebRequest -UseBasicParsing "$from/SHA256SUMS").Content
    if ($sums -is [byte[]]) { $sums = [Text.Encoding]::ASCII.GetString($sums) }
    $want = $sums -split "`n" | Where-Object { $_ -match "^([0-9a-f]{64})\s+$([regex]::Escape($file))\s*$" } | ForEach-Object { $Matches[1] }
    if (-not $want) { throw "This release has no $file." }

    Write-Host "Downloading $file"
    Invoke-WebRequest -UseBasicParsing "$from/$file" -OutFile "$program.new"
    if ((Get-FileHash -Algorithm SHA256 "$program.new").Hash -ne $want) {
        throw "The download is damaged: $program.new does not have the expected checksum."
    }

    # A program that runs cannot be replaced or removed, only renamed.
    $updated = Test-Path $program # who has it knows the first steps
    if ($updated) { Move-Item $program "$program.$([DateTime]::Now.Ticks).old" }
    Move-Item "$program.new" $program

    # .NET would write the machine's path with the present values of %SystemRoot% and others instead of their names.
    $key = Get-Item 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment'
    $path = $key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
    if (($path -split ';') -notcontains $dir) {
        Set-ItemProperty $key.PSPath -Name Path -Value "$path;$dir" -Type ExpandString
        [Environment]::SetEnvironmentVariable('RUNHERD_PATH', $null, 'Machine') # tells other programs to read it again
        $env:Path += ";$dir"
    }

    & $program version
    # Running jobs do not notice the restart.
    foreach ($part in 'server', 'agent') {
        if (Get-Service "runherd-$part" -ErrorAction SilentlyContinue | Where-Object Status -eq Running) {
            & $program service restart $part
            if ($LASTEXITCODE) { throw "The new version is installed, but the $part does not run. The reason is above." }
            $updated = $true
        }
    }
    Remove-Item "$program.*.old" -ErrorAction SilentlyContinue # what still runs stays until the next update
    if (-not $updated) {
        Write-Host @'

Next, in a terminal with administrator rights:
  runherd setup          on the first machine
  runherd join TOKEN     on every other one
'@
    }
}
