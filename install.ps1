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
    if (-not [Environment]::Is64BitProcess) {
        throw 'Run this installer from 64-bit PowerShell.'
    }

    # Require TLS 1.2+ and restrict downloads and all redirects to HTTPS.
    $tlsProto = [System.Net.SecurityProtocolType]::Tls12
    try {
        $tls13 = [System.Enum]::Parse([System.Net.SecurityProtocolType], 'Tls13')
        $tlsProto = $tlsProto -bor $tls13
    } catch { }
    [System.Net.ServicePointManager]::SecurityProtocol = $tlsProto

    function Get-HttpsResponse {
        param([Parameter(Mandatory = $true)][string]$Url)
        $current = [Uri]$Url
        for ($hops = 0; $hops -le 10; $hops++) {
            if (-not $current.IsAbsoluteUri -or $current.Scheme -ne 'https') {
                throw "Refusing non-HTTPS URL: $current"
            }
            $req = [System.Net.HttpWebRequest]::Create($current)
            $req.Method = 'GET'
            $req.AllowAutoRedirect = $false
            $req.Timeout = 30000
            $req.ReadWriteTimeout = 120000
            $req.UserAgent = 'runherd-installer'
            $resp = $req.GetResponse()
            $code = [int]$resp.StatusCode
            if ($code -in 301, 302, 303, 307, 308) {
                $location = $resp.Headers['Location']
                $resp.Close()
                if (-not $location) {
                    throw "Redirect from $current did not include a Location header."
                }
                $current = [Uri]::new($current, $location)
                continue
            }
            if ($code -lt 200 -or $code -ge 300) {
                $resp.Close()
                throw "Download from $current failed with HTTP $code."
            }
            return $resp
        }
        throw "Too many redirects while downloading $Url."
    }

    function Get-HttpsText {
        param([Parameter(Mandatory = $true)][string]$Url)
        $resp = Get-HttpsResponse -Url $Url
        try {
            $stream = $resp.GetResponseStream()
            $ms = New-Object System.IO.MemoryStream
            try {
                $buffer = New-Object byte[] 8192
                $total = 0
                while (($read = $stream.Read($buffer, 0, $buffer.Length)) -gt 0) {
                    $total += $read
                    if ($total -gt 1048576) {
                        throw "SHA256SUMS from $Url is unexpectedly large."
                    }
                    $ms.Write($buffer, 0, $read)
                }
                return [System.Text.Encoding]::ASCII.GetString($ms.ToArray())
            } finally {
                $ms.Dispose()
                $stream.Dispose()
            }
        } finally {
            $resp.Close()
        }
    }

    function Save-HttpsToStream {
        param(
            [Parameter(Mandatory = $true)][string]$Url,
            [Parameter(Mandatory = $true)][System.IO.Stream]$Target
        )
        $resp = Get-HttpsResponse -Url $Url
        try {
            $stream = $resp.GetResponseStream()
            try {
                $buffer = New-Object byte[] 65536
                while (($read = $stream.Read($buffer, 0, $buffer.Length)) -gt 0) {
                    $Target.Write($buffer, 0, $read)
                }
            } finally {
                $stream.Dispose()
            }
        } finally {
            $resp.Close()
        }
    }

    function New-SecureDirectory {
        param(
            [Parameter(Mandatory = $true)][string]$Path,
            [Parameter(Mandatory = $true)][System.Security.AccessControl.DirectorySecurity]$Security
        )
        # CreateDirectory(string, DirectorySecurity) was removed in .NET Core / PS 7+.
        # Callers only invoke this inside an already-verified trusted parent directory.
        $dirInfo = [System.IO.Directory]::CreateDirectory($Path)
        Set-Acl -LiteralPath $dirInfo.FullName -AclObject $Security
    }

    function New-TrustedDirectorySecurity {
        param([switch]$AllowExec)
        $sec = New-Object System.Security.AccessControl.DirectorySecurity
        $sec.SetOwner([System.Security.Principal.SecurityIdentifier]'S-1-5-32-544')
        $sec.SetAccessRuleProtection($true, $false)
        $inherit = [System.Security.AccessControl.InheritanceFlags]::ContainerInherit -bor [System.Security.AccessControl.InheritanceFlags]::ObjectInherit
        $none = [System.Security.AccessControl.PropagationFlags]::None
        $allow = [System.Security.AccessControl.AccessControlType]::Allow
        $full = [System.Security.AccessControl.FileSystemRights]::FullControl
        $rx = [System.Security.AccessControl.FileSystemRights]::ReadAndExecute
        foreach ($sidText in 'S-1-5-18', 'S-1-5-32-544') {
            $sid = New-Object System.Security.Principal.SecurityIdentifier($sidText)
            $sec.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($sid, $full, $inherit, $none, $allow)))
        }
        if ($AllowExec) {
            foreach ($sidText in 'S-1-5-32-545', 'S-1-5-6', 'S-1-5-80-0') {
                $sid = New-Object System.Security.Principal.SecurityIdentifier($sidText)
                $sec.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($sid, $rx, $inherit, $none, $allow)))
            }
        }
        return $sec
    }

    function New-ExecutableFileSecurity {
        $sec = New-Object System.Security.AccessControl.FileSecurity
        $sec.SetOwner([System.Security.Principal.SecurityIdentifier]'S-1-5-32-544')
        $sec.SetAccessRuleProtection($true, $false)
        $allow = [System.Security.AccessControl.AccessControlType]::Allow
        $full = [System.Security.AccessControl.FileSystemRights]::FullControl
        $rx = [System.Security.AccessControl.FileSystemRights]::ReadAndExecute
        foreach ($sidText in 'S-1-5-18', 'S-1-5-32-544') {
            $sid = New-Object System.Security.Principal.SecurityIdentifier($sidText)
            $sec.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($sid, $full, $allow)))
        }
        foreach ($sidText in 'S-1-5-32-545', 'S-1-5-6', 'S-1-5-80-0') {
            $sid = New-Object System.Security.Principal.SecurityIdentifier($sidText)
            $sec.AddAccessRule((New-Object System.Security.AccessControl.FileSystemAccessRule($sid, $rx, $allow)))
        }
        return $sec
    }

    function Assert-TrustedDirectory {
        param([Parameter(Mandatory = $true)][string]$Path)
        $item = Get-Item -LiteralPath $Path -Force
        if (-not $item.PSIsContainer) {
            throw "$Path is not a directory."
        }
        if ($item.Attributes -band [System.IO.FileAttributes]::ReparsePoint) {
            throw "$Path is a reparse point; refusing to install there."
        }
        $trustedSids = @(
            'S-1-5-18',                                                    # SYSTEM
            'S-1-5-32-544',                                                # Administrators
            'S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464' # TrustedInstaller
        )
        $acl = Get-Acl -LiteralPath $Path
        $ownerSid = $acl.GetOwner([System.Security.Principal.SecurityIdentifier]).Value
        if ($trustedSids -notcontains $ownerSid) {
            throw "$Path has an untrusted owner ($ownerSid); refusing to install there."
        }
        $rsd = [System.Security.AccessControl.RawSecurityDescriptor]::new($acl.GetSecurityDescriptorBinaryForm(), 0)
        if (-not ($rsd.ControlFlags -band [System.Security.AccessControl.ControlFlags]::DiscretionaryAclPresent) -or $null -eq $rsd.DiscretionaryAcl -or $rsd.DiscretionaryAcl.Count -eq 0) {
            throw "$Path has a null or empty DACL; refusing to install there."
        }
        $rules = $acl.GetAccessRules($true, $true, [System.Security.Principal.SecurityIdentifier])
        if ($null -eq $rules -or $rules.Count -eq 0) {
            throw "$Path has no readable access rules; refusing to install there."
        }
        $dangerousMask = [int](
            [System.Security.AccessControl.FileSystemRights]::Write -bor
            [System.Security.AccessControl.FileSystemRights]::Delete -bor
            [System.Security.AccessControl.FileSystemRights]::DeleteSubdirectoriesAndFiles -bor
            [System.Security.AccessControl.FileSystemRights]::ChangePermissions -bor
            [System.Security.AccessControl.FileSystemRights]::TakeOwnership
        ) -bor 0x40000000 -bor 0x10000000 -bor 0x00010000 -bor 0x00040000 -bor 0x00080000
        foreach ($rule in $rules) {
            if ($rule.AccessControlType -ne [System.Security.AccessControl.AccessControlType]::Allow) {
                continue
            }
            $sid = $rule.IdentityReference.Value
            if ($trustedSids -contains $sid) {
                continue
            }
            # Default Program Files ACL grants CREATOR OWNER inherit-only control;
            # files created by elevated SYSTEM/Administrators/TrustedInstaller remain trusted.
            if ($sid -eq 'S-1-3-0' -and ($rule.PropagationFlags -band [System.Security.AccessControl.PropagationFlags]::InheritOnly)) {
                continue
            }
            if (([int]$rule.FileSystemRights -band $dangerousMask) -ne 0) {
                throw "$Path grants write or administrative rights to an untrusted account ($sid); refusing to install there."
            }
        }
    }

    function Get-Sha256FromStream {
        param([Parameter(Mandatory = $true)][System.IO.Stream]$Stream)
        $sha = [System.Security.Cryptography.SHA256]::Create()
        try {
            $hash = $sha.ComputeHash($Stream)
            return ([BitConverter]::ToString($hash) -replace '-', '').ToLowerInvariant()
        } finally {
            $sha.Dispose()
        }
    }

    if ($env:RUNHERD_VERSION) {
        if ($env:RUNHERD_VERSION -notmatch '^[0-9A-Za-z][0-9A-Za-z._-]*$' -or $env:RUNHERD_VERSION -match '\.\.') {
            throw 'RUNHERD_VERSION must be a valid release tag such as v1.2.3.'
        }
    }

    $file = 'runherd-windows-x64.exe'
    $releases = 'https://github.com/Aero123421/runherd/releases'
    $from = if ($env:RUNHERD_VERSION) { "$releases/download/$($env:RUNHERD_VERSION)" } else { "$releases/latest/download" }

    # Use the Windows Known Folder API instead of the spoofable $env:ProgramFiles variable.
    $programFiles = [Environment]::GetFolderPath([Environment+SpecialFolder]::ProgramFiles)
    if (-not $programFiles -or -not [System.IO.Path]::IsPathRooted($programFiles)) {
        throw 'Could not resolve the Program Files known folder.'
    }
    Assert-TrustedDirectory -Path $programFiles

    $dir = Join-Path $programFiles 'Runherd'
    $program = Join-Path $dir 'runherd.exe'
    if (-not (Test-Path -LiteralPath $dir)) {
        New-SecureDirectory -Path $dir -Security (New-TrustedDirectorySecurity -AllowExec)
    }
    Assert-TrustedDirectory -Path $dir

    $existingItem = Get-Item -LiteralPath $program -Force -ErrorAction SilentlyContinue
    if ($existingItem) {
        if ($existingItem.PSIsContainer) {
            throw "$program exists and is a directory."
        }
        if ($existingItem.Attributes -band [System.IO.FileAttributes]::ReparsePoint) {
            throw "$program is a reparse point; refusing to replace it."
        }
    }

    $sums = Get-HttpsText -Url "$from/SHA256SUMS"
    $matchesList = @(
        $sums -split "`n" | Where-Object {
            $_ -cmatch "^([0-9a-f]{64})\s+$([regex]::Escape($file))\r?$"
        } | ForEach-Object { $Matches[1] }
    )
    if ($matchesList.Count -eq 0) { throw "This release has no $file." }
    if ($matchesList.Count -gt 1) { throw "This release lists $file more than once in SHA256SUMS." }
    $want = $matchesList[0]

    $nonce = [Guid]::NewGuid().ToString('N')
    $stagedDir = Join-Path $dir ".runherd-stage-$nonce"
    $staged = Join-Path $stagedDir $file
    $fs = $null
    $backup = $null
    $replaced = $false
    $updated = [bool]$existingItem

    try {
        # Private admin-only staging directory and exclusive handle prevent swap/TOCTOU
        # between downloading, verifying SHA-256, setting the final ACL, and moving into place.
        New-SecureDirectory -Path $stagedDir -Security (New-TrustedDirectorySecurity)
        Assert-TrustedDirectory -Path $stagedDir
        $fs = [System.IO.File]::Open(
            $staged,
            [System.IO.FileMode]::CreateNew,
            [System.IO.FileAccess]::ReadWrite,
            [System.IO.FileShare]::None
        )

        Write-Host "Downloading $file"
        Save-HttpsToStream -Url "$from/$file" -Target $fs
        if ($fs.Length -le 0) {
            throw "The download is empty."
        }
        $fs.Flush($true)
        $fs.Position = 0

        $have = Get-Sha256FromStream -Stream $fs
        if ($have -cne $want) {
            throw "The download is damaged: it does not have the expected checksum."
        }
        $fs.Dispose()
        $fs = $null

        Set-Acl -LiteralPath $staged -AclObject (New-ExecutableFileSecurity)

        # A program that runs cannot be replaced or removed, only renamed.
        # Keep a backup so any move or version-check failure restores the previous binary.
        if ($updated) {
            $backup = "$program.$([DateTime]::Now.Ticks).$nonce.old"
            Move-Item -LiteralPath $program -Destination $backup -ErrorAction Stop
        }
        try {
            Move-Item -LiteralPath $staged -Destination $program -ErrorAction Stop
            $replaced = $true
        } catch {
            if ($backup -and (Test-Path -LiteralPath $backup)) {
                Move-Item -LiteralPath $backup -Destination $program -ErrorAction Stop
            }
            throw
        }

        $versionError = $null
        try {
            $global:LASTEXITCODE = 0
            & $program version
            if ($global:LASTEXITCODE -ne 0) {
                $versionError = "exit code $global:LASTEXITCODE"
            }
        } catch {
            $versionError = $_.Exception.Message
        }
        if ($versionError) {
            $replaced = $false
            if ($backup -and (Test-Path -LiteralPath $backup)) {
                if (Test-Path -LiteralPath $program) {
                    $failedPath = Join-Path $stagedDir 'runherd.failed.exe'
                    Move-Item -LiteralPath $program -Destination $failedPath -ErrorAction Stop
                }
                Move-Item -LiteralPath $backup -Destination $program -ErrorAction Stop
                throw "The downloaded binary failed to run ($versionError); the previous version was kept."
            }
            Remove-Item -LiteralPath $program -Force -ErrorAction SilentlyContinue
            throw "The downloaded binary failed to run ($versionError); it was removed."
        }
    } finally {
        if ($fs) { $fs.Dispose() }
        if ($stagedDir -and (Test-Path -LiteralPath $stagedDir)) {
            Remove-Item -LiteralPath $stagedDir -Recurse -Force -ErrorAction SilentlyContinue
        }
    }

    if ($replaced) {
        # .NET would write the machine's path with the present values of %SystemRoot% and others instead of their names.
        $envKey = [Microsoft.Win32.Registry]::LocalMachine.OpenSubKey('SYSTEM\CurrentControlSet\Control\Session Manager\Environment', $true)
        if (-not $envKey) {
            throw 'Could not open the machine Environment registry key.'
        }
        try {
            $rawPath = [string]$envKey.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            $normDir = $dir.TrimEnd('\')
            $alreadyInPath = $false
            foreach ($entry in ($rawPath -split ';')) {
                if (-not $entry) { continue }
                $expanded = [Environment]::ExpandEnvironmentVariables($entry).TrimEnd('\')
                if ([string]::Equals($expanded, $normDir, [StringComparison]::OrdinalIgnoreCase)) {
                    $alreadyInPath = $true
                    break
                }
            }
            if (-not $alreadyInPath) {
                $newPath = if ($rawPath) { "$rawPath;$dir" } else { $dir }
                $envKey.SetValue('Path', $newPath, [Microsoft.Win32.RegistryValueKind]::ExpandString)
                [Environment]::SetEnvironmentVariable('RUNHERD_PATH', $null, 'Machine') # tells other programs to read it again
                $env:Path = if ($env:Path) { "$($env:Path);$dir" } else { $dir }
            }
        } finally {
            $envKey.Dispose()
        }
    }

    # Running jobs do not notice the restart.
    foreach ($part in 'server', 'agent') {
        if (Get-Service "runherd-$part" -ErrorAction SilentlyContinue | Where-Object Status -eq Running) {
            & $program service restart $part
            if ($LASTEXITCODE) { throw "The new version is installed, but the $part does not run. The reason is above." }
            $updated = $true
        }
    }
    Get-ChildItem -LiteralPath $dir -Filter 'runherd.exe.*.old' -File -Force -ErrorAction SilentlyContinue |
        Where-Object { -not ($_.Attributes -band [System.IO.FileAttributes]::ReparsePoint) } |
        Remove-Item -Force -ErrorAction SilentlyContinue # what still runs stays until the next update
    if (-not $updated) {
        Write-Host @'

Next, in a terminal with administrator rights:
  runherd setup          on the first machine
  runherd join -         on every other one, then paste the join token
'@
    }
}
