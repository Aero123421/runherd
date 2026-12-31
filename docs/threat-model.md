# Threat model

CI runs code that somebody else wrote, on machines inside your network. This page says who is trusted with what, how
that is enforced, and what is *not* protected.

## Who is trusted

| Who | Trusted with |
|---|---|
| Administrators | everything |
| Operators | stopping, pausing and resuming work |
| The server | all credentials: GitHub App keys, the CA, the cache policy |
| An agent | its own VMs and the bytes of the cache it holds; nothing about other machines |
| `gitlab-runner` (with `fleeting-plugin-runherd`) | managing VMs in its assigned group and, with the shared S3 key, reading and writing all GitLab caches on this Runherd server |
| People with write access to a repository | whatever its jobs can do, inside a VM, for that repository |
| A job's code | nothing outside its VM and its repository's cache |
| Pull requests from forks | nothing; they do not run unless `allow_forks` is set |

## What a job could try

| Attempt | What stops it |
|---|---|
| Reach machines in the LAN, the host, or other VMs | Each VM has a point-to-point link to its host. The host's firewall drops private, link-local and CGNAT ranges, the networks that the host is in, IPv6, and forged addresses. Guests reach the internet and three ports of the host: DNS and the agent's guest port. On Windows, all guests are on one internal switch, and rules on each port do the same. Use `network.allow_private` for networks or `network.allow_proxy` for TCP to a single configured proxy IPv4 address and port. Other networks of yours with public addresses have to be named in `network.block`. |
| Leave something for the next job | VMs are destroyed, never reused. |
| Break out of the VM | Hardware virtualization; QEMU runs unprivileged with few devices. A hypervisor escape is not covered further. |
| Get a second assignment or another VM's | Assignments are bound to a per-VM token and end with the first job report. |
| Lie about its repository | The hook reports before any code of the repository runs, and only the first report counts. Cache access also needs GitHub's signed token. |
| Run although it is refused | An error of the hook would not stop steps with the condition `always()`. So the hook stops GitHub's runner altogether. If stopping it fails, the hook notifies the agent so the VM ends immediately; if the agent cannot be reached, the agent destroys the VM after a minute whatever happens in it. |
| Poison the cache of a trusted branch | Pull requests write to a scope that no branch reads. Writes to a branch's scope need an allowlisted event. `pull_request_target`, `issue_comment` and `workflow_run` are not on the list. |
| Read another repository's cache | Entries are looked up by the repository's ID in GitHub's signed token. Sharing is off unless configured, and never extends to forks. |
| Fill the disk | Entry, repository and tier limits; the disk of a VM is bounded. VMs may be promised more than there is, so when the host runs short of space all the same, its agent ends the VM that has written the most. |
| Attack the host through a cache volume | The host never mounts or parses volumes; it only moves bytes. |
| Mine coins forever | `jobs.max_duration`, enforced by the server, and for jobs of GitHub by the agent as well, even when it cannot reach the server. |

## What someone in the LAN could try

- **Pose as the server or an agent.** Server, agent, peer, command-line and GitLab plugin connections use TLS 1.3
  with a private CA. The web interface listener allows TLS 1.2 or newer when configured with `ui.cert` and `ui.key`.
  The join token carries the CA's fingerprint, lives for an hour and serves one machine by default. Agent certificates
  live for 48 hours. The server continues to accept them (including for renewal) for up to 90 days longer, so that a
  computer that was switched off finds its way back. During rotation the previous serial also works until the machine
  starts using its new certificate.
- **Fetch cached data from an agent.** For each new read the serving agent asks the leader to confirm the
  requesting machine's enrollment and certificate serial. Removal blocks subsequent requests. A transfer that
  already passed this check can finish. [Recovery](ha.md#recover-with-live-agents) needs an external record of
  machines removed since the backup.
- **Attack the web interface.** It listens on localhost unless told otherwise, is separate from the machines' port, uses
  no passwords (single sign-on, or a one-time link from the command line), and has no function that shows a secret or
  opens a shell. State-changing requests need a same-origin check (requests missing both `Origin` and `Sec-Fetch-Site`
  are rejected), responses set `X-Frame-Options: DENY` and `Permissions-Policy`, and pages load no scripts from
  elsewhere. `X-Forwarded-For` is ignored unless `auth.trusted_proxies` is set. OpenID Connect sessions are rechecked
  against the provider's UserInfo endpoint when supported, and back-channel logout revokes matching sessions at
  `/auth/backchannel-logout`.

## A compromised agent

It can see and change the jobs that run on it, including their secrets, and read or corrupt cache data it holds. Other
agents check every copied blob against its digest, and only data that the server's index refers to is ever used. It
cannot act as another machine, add machines, or read credentials. Remove it with `runherd machine remove`; its
certificate stops working immediately. Consider everything built on it since suspect.

One machine can do more: the one that builds the Linux images decides what is in them. When the pool contains machines
you trust less, such as desktops, name the builders with `images.<name>.builders`. Imported images need an
administrator's approval.

## A stolen database

Secrets in it are sealed with the master key, which is kept in a separate file or a KMS. Tokens are stored as hashes.
The audit log is a hash chain whose ends are sealed with the master key, so changing entries or removing some shows.
Putting back an older copy of the whole database does not, nor does what somebody does who controls the server itself.
Against both, send the entries elsewhere with `audit.file`.

## Not protected

- Secrets that a workflow hands to its own job. Whoever controls the code of the job has them.
- Data that jobs send to the internet.
- What a proxy in `network.proxy` can reach. Jobs can read credentials in the URL. With
  [`network.allow_proxy`](configuration.md#jobs-and-network), use a literal IPv4 address and restrict destinations
  at the proxy. A broader `network.allow_private` rule still allows other ports.
- Your router, at its public address. Many show their settings there to everybody inside, so give yours a good password,
  or name that address in `network.block`.
- Data in questions to DNS servers. Jobs can ask for any name, even if `network.block` closes everything else.
- Machines on which `network.unprotected` is set, where guests share the host's network.
- On macOS and Windows, isolation depends on Tart's Softnet and on Hyper-V's port ACLs. The agent refuses to start VMs
  without them unless `network.unprotected` is set.
- On a Mac, VMs that run while the agent restarts keep the rules of that time until their job ends. If
  `network.allow_private` covers the addresses that macOS gives to VMs, jobs also reach programs on the Mac that listen
  on all addresses.
