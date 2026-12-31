# Windows images

Nobody but Microsoft may pass on Windows, so Runherd cannot offer an image to download. `build.ps1` makes one from your
own installation medium. You do this once, on any machine with Hyper-V. All machines that run Windows jobs then get the
image from your server.

## What you need

- **A licence for Windows**, as for any other machine. To try things out, there are free evaluation media, but they
  expire: [Windows Server 2025](https://www.microsoft.com/evalcenter/evaluate-windows-server-2025) after 180 days,
  [Windows 11 Enterprise](https://www.microsoft.com/evalcenter/evaluate-windows-11-enterprise) after 90 days. The days
  count from when you make the image. The Visual Studio Build Tools have licence terms of their own.
- The medium as an ISO file, for x64: Windows 11, Windows Server 2022 or Windows Server 2025. Take a current one, because
  the script does not install updates.
- A machine with Windows 11 Pro, Enterprise or Education, or Windows Server 2022 or newer, with 60 GB of free space, the
  internet and Hyper-V. To add Hyper-V: `Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All` on
  Windows 11, `Install-WindowsFeature Hyper-V -IncludeManagementTools -Restart` on Windows Server.

## Make an image

Open PowerShell as an administrator in this folder:

```powershell
powershell -ExecutionPolicy Bypass -File build.ps1 -Iso D:\server2025.iso -Output D:\windows.vhdx
```

If the medium has several editions, the script lists them and stops. Add the one that you want, for example
`-Edition "Windows Server 2025 Standard (Desktop Experience)"`.

The VM needs a virtual switch with DHCP and the internet. Windows 11 has one from the start. On Windows Server you make it
once, with `New-VMSwitch -Name external -NetAdapterName Ethernet` and the name of your network adapter, and then add
`-SwitchName external`.

Expect it to take an hour or more, most of it for the Visual Studio Build Tools. Nobody has to watch.

Then give the image to Runherd, in the same PowerShell. If the image was made elsewhere, copy the file to a machine that
has joined your server first:

```powershell
runherd image import windows-x64 D:\windows.vhdx
```

New VMs use it after an administrator has agreed. On the server:

```bash
sudo runherd image list
```

```bash
sudo runherd image activate ID
```

| Option | Effect |
|---|---|
| `-IsoSha256 <hex>` | checks the SHA-256 hash of the ISO before mounting it |
| `-BuildToolsThumbprint <hex>` | additionally pins the expected SHA-1 Authenticode signer thumbprint of `vs_buildtools.exe` |
| `-ProductKey XXXXX-…` | installs with your product key. If your machines run Windows Server Datacenter, [special keys](https://learn.microsoft.com/windows-server/get-started/automatic-vm-activation) activate VMs with Windows Server on them. |
| `-Provision my.ps1` | runs your own script at the end, in Windows PowerShell and with all rights, to add what your jobs need |
| `-WithoutBuildTools` | leaves out the Visual Studio Build Tools |

## Refresh it every month

GitHub gives no jobs to a runner that is too old: [63 days after a newer version on github.com, 30 days with GitHub
Enterprise Server](https://docs.github.com/actions/reference/runners/self-hosted-runners#runner-software-updates-on-self-hosted-runners).
Nothing updates the runner inside an image, so do this every month, and import and activate the result:

```powershell
powershell -ExecutionPolicy Bypass -File build.ps1 -Refresh D:\windows.vhdx -Output D:\windows-may.vhdx
```

This copies the old file and puts the newest versions of GitHub's and GitLab's runners into the copy. It takes minutes,
because Windows does not even start. Keep the last file for the next month.

Everything else in the image stays as old as it is. Make a new one with a current medium now and then, and in any case
before evaluation media expire.

## What is in it

- The user `runner`, an administrator who is logged on automatically, so that jobs can open windows. Right after that, a
  task looks for the CD that Runherd gives to every VM and starts the helper from it. Nothing else of Runherd is there.
- GitHub's runner and `gitlab-runner`, Git with LFS, the current LTS version of Node.js, PowerShell 7, and the Visual
  Studio Build Tools for C++ and .NET.
- An SSH server that does not run and only accepts keys. Runherd starts it for jobs that need it.
- Long paths work, and Windows PowerShell runs all scripts.

What would slow jobs down or wait for a person is off: updates, the virus scanner, the firewall, User Account Control,
the search index, sleep and automatic maintenance. Windows 11 does not let go of its virus scanner, so all files are an
exception there. This is right for a VM that lives for one job and that only its host can reach. **Do not use the image
for anything else.**

## If it fails

The script stops at the first error. If it has already made a VM, it tells you how to look at its screen (without printing
the password). When you run it again for the same `-Output`, it verifies the ownership marker in `<output>.work`, removes
only what the previous run recorded, and starts from the beginning without downloading everything again. An unrelated
`<output>.work` directory without a matching marker is left untouched. If you mounted the ISO before running the script,
it stays mounted when the script finishes.
