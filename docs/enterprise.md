# Runherd in a company

The [threat model](threat-model.md) says what is protected from whom, and what is not. This page is about the settings.

## Web interface

It listens on the server's own `localhost:7480`, so by default only people on that machine reach it, with a link that
works once and that `runherd ui` prints. To open it to others, give it an address and a certificate, and connect your
sign-in service:

```yaml
# server.yaml
ui:
  listen: 10.0.0.5:443
  url: https://runherd.example.com
  cert: /etc/runherd/ui.crt        # read again when it changes
  key: /etc/runherd/ui.key
auth:
  oidc:
    issuer: https://sso.example.com
    client_id: runherd
    client_secret_file: /etc/runherd/oidc-secret
  roles:
    - { role: admin, groups: [platform] }
    - { role: operator, groups: [developers], targets: [acme] }
    - { role: viewer, users: [auditor@example.com] }
```

Register `https://runherd.example.com/auth/callback` as redirect address. Any provider with OpenID Connect works, such
as Entra ID, Okta, Google Workspace, Keycloak or Authentik. There are no passwords in Runherd. What providers tell
differs:

- `users` are e-mail addresses that the provider calls verified (`email_verified`). Entra ID never does, so use groups.
- `groups` are taken from the claim `groups`, or another one with `groups_claim`. Entra ID sends it only after you have
  added a groups claim to the app registration, under *Token configuration*, and then with the object IDs of the groups
  instead of their names. In a large company choose *Groups assigned to the application* there, because the claim is
  missing for people in more than 200 groups. Google Workspace sends no groups, so use addresses.

| Role | May |
|---|---|
| viewer | see jobs, machines, images and the cache; never a secret |
| operator | also stop jobs, pause and resume, drain machines, clear caches |
| admin | everything: machines, credentials, tokens, images, the audit log |

With `targets`, a role only counts for these accounts (`acme`) or repositories (`acme/website`). What concerns everyone,
such as machines and images, needs a role without them. Changed roles apply at the next request, and removing somebody
from a group ends what they may do as soon as their session ends (`auth.session`, 12 hours).

The interface is a listener of its own that has nothing in common with the port for machines. It loads nothing from
elsewhere, has no function that shows a secret or opens a shell, and answers only to its own name.

A proxy with TLS in front works as well: set `ui.url` to the public address and let `ui.listen` be `127.0.0.1:7480`. The
same settings are right for a tunnel that opens no port in your network, such as Cloudflare Tunnel with Access in front.

## Command line and automation

People and programs outside of the server use access tokens:

```bash
sudo runherd token create ci-bot --role operator --target acme --valid 30d
```

`runherd login` stores one for a person. Programs get it in the variable `RUNHERD_ACCESS`. A token also contains the
fingerprint of the server's certificate, so nothing else has to be trusted. Tokens live for a year at most.

## Audit log

Every change is recorded before it happens: who, what, when, and the reason they gave. Entries form a chain of hashes.

```bash
sudo runherd audit list
```

```bash
sudo runherd audit verify    # finds entries that were changed or removed
```

`audit.file` writes a copy of every entry as JSON lines for your log collector. Whoever controls the server and its
database can also rewrite the chain, so the copy is what counts for an investigation. The server itself drops entries
after `audit.retention`, 400 days by default, and too early if its clock is that far ahead.

## Keys

Secrets in the database are encrypted with the master key. By default it is a file in the data directory. To keep it
elsewhere, give a command that prints it at start:

```yaml
# server.yaml
master_key:
  command: [vault, kv, get, -field=key, secret/runherd]
```

The key of a GitHub App can stay in an HSM or KMS altogether: `sign_command` gets the bytes to sign and returns the
signature. See [configuration.md](configuration.md#github).

## Standby servers

Several servers with the same PostgreSQL database stand by for each other. One leads. When it ends, another takes over
within seconds; when its computer loses power, within half a minute. Running jobs of GitHub go on meanwhile.

```yaml
# server.yaml, the same on all of them
urls:
  - https://runherd-1.example.com:7443
  - https://runherd-2.example.com:7443
database: postgres://runherd@db.example.com/runherd?sslmode=verify-full
database_password_file: /etc/runherd/db-password
master_key:
  command: [vault, kv, get, -field=key, secret/runherd]
```

Set up the first server [as usual](install.md#the-first-machine). On every further one, install the program and put the
same `server.yaml` in place. They all need the same master key. Without `command` it is the file `master.key` in the
data directory of the first one, so copy that:

```bash
sudo mkdir -p /var/lib/runherd/server
sudo cp master.key /var/lib/runherd/server/
```

Then start the server:

```bash
sudo runherd setup --server-only --no-github
```

It says that this server stands by, and so do `runherd status`, `runherd service status` and `runherd doctor` there. All
other commands and the web interface work on the server that leads.

Machines know every address in `urls` and find the one that leads. The database itself has to be highly available in the
way you do this for your other systems.

The server also runs as a container, in Kubernetes for example: `ghcr.io/aero123421/runherd`. Its data is in the volume
`/var/lib/runherd`, for which a pod needs `fsGroup: 65532`, and `/etc/runherd/server.yaml` has to give the address at
which machines reach it as `urls`. Commands run inside of it, such as `docker exec runherd runherd status`. Machines
that run VMs do not work in containers.

## Networks

- **Jobs** reach the internet and nothing private: not your network, not the machine they run on, not other VMs, no
  cloud metadata. Allow exceptions, such as a registry or a test database, with `network.allow_private`. The machine
  that a job runs on stays closed unless exactly its address is in that list, and on Linux even then. If parts of your
  network have public addresses, name them in `network.block`; only the networks that a machine itself is in are known
  to it. With `block: [0.0.0.0/0]`, jobs and image builds reach nothing but the exceptions. Windows machines start no
  VMs if the two lists have more than 200 networks together.
- **GitHub's runner** in the VM has to reach these
  [addresses](https://docs.github.com/en/actions/reference/runners/self-hosted-runners#accessible-domains-by-function).
  `runherd status` says when the VMs of a machine do not get through to GitHub.
- **Machines** need the server, and each other on port 7444 for copies of cached data; see the
  [table of ports](install.md#ports).
- **Proxies**: if only a proxy leads to the internet, name it for the server (`proxy` in `server.yaml`), for jobs and
  image builds (`network.proxy`, also there), and for what each machine downloads (`proxy` in its `agent.yaml`). If its
  address is private or in the network of your machines, it must be in `network.allow_private` too, or no VM reaches
  it. Jobs then get wherever the proxy lets them, so it should not lead back into your network, and they can read a
  password in its address. Docker in a VM pulls images through the proxy. Containers that a job starts by itself need
  [Docker's own setting](https://docs.docker.com/engine/cli/proxy/), and all jobs of GitLab need `environment` in
  `config.toml`, with `cache.runherd.internal` in `no_proxy`. The script for Windows images cannot use a proxy.
- **Own certificates**: the server and the Linux images trust those in `ca_file` in `server.yaml`. Machines need them in
  the system's own list, and images for macOS and Windows in your own script.

## Separate pools

Label the machines and tie Apps or GitLab to them:

```bash
sudo runherd machine label build-01 zone=trusted
```

```yaml
# server.yaml
github:
  - name: acme
    machines: { zone: trusted }
images:
  linux-x64:
    builders: { zone: trusted }     # whoever builds the image decides what is in it
```

Desktops of employees are fine for tests, less so for releases: whoever controls a machine controls the jobs on it.

## Metrics

`metrics.listen` serves Prometheus at `/metrics`. There is no sign-in, and the numbers name your accounts and machines,
so bind it to an address that only your monitoring reaches.

| Metric | |
|---|---|
| `runherd_jobs{state,target,size}` | jobs that wait or run |
| `runherd_job_wait_seconds{size}`, `runherd_vm_boot_seconds{size}` | how long jobs waited, and VMs took to start |
| `runherd_machine_online{machine}` | 1 or 0 |
| `runherd_machine_room_…{machine}`, `runherd_machine_used_…{machine}` | with `cpus`, `memory_bytes` and `disk_bytes`: what VMs may take, and what they have |
| `runherd_cache_entries`, `runherd_cache_bytes` | size of the cache |
| `runherd_cache_hits_total`, `runherd_cache_misses_total` | since midnight UTC |
| `runherd_image_created_timestamp_seconds{image}` | when the image in use was built |
| `runherd_github_requests_total{code}` | answers of GitHub |
| `runherd_database_up` | 1 or 0 |

Worth an alert: `runherd_machine_online == 0`, a `runherd_job_wait_seconds` that grows, an image older than two weeks.
