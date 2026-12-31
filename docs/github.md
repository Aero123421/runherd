# GitHub

## Connect

```bash
sudo runherd github connect
```

prints an address, and opens it where there is a browser. GitHub then asks you to create a GitHub App and to install it.
For an organization add `--org NAME`; you need to be one of its owners. The App belongs to you: GitHub gives its key to
your server and to nobody else, and the server keeps it encrypted.

If the server has no browser, forward a port as the command explains, or run it
[on your own computer](install.md#the-first-machine).

| | Asked for | Why |
|---|---|---|
| Organization | self-hosted runners (write) | to register runners for its repositories |
| Personal account | administration of the chosen repositories (write) | GitHub has no smaller permission for runners of a repository |
| | actions (read) | to leave out repositories without workflows |
| Both | metadata (read) | GitHub gives it to every App |

One Runherd can serve many accounts. Connect each of them, or install the same App in several places if you made it
public. `runherd target list` shows what is connected.

To disconnect, run `runherd github remove ID`. Jobs that already run go on to their end. Once `runherd github list` no
longer shows the App, which takes a day at most, delete it in its settings at GitHub.

## Use

Write the name of a [size](configuration.md#sizes-images-and-warm-vms) after `runs-on`:

```yaml
jobs:
  test:
    runs-on: runherd-linux
  app:
    runs-on: runherd-macos
  installer:
    runs-on: runherd-windows
```

`runherd size list` shows all of them and how many machines can run each. Service containers, job containers and Docker
work as on GitHub's own machines. If all machines are busy, jobs wait at GitHub, for up to a day.

If your machines may be switched off for longer, let a variable decide. Without it, jobs run on GitHub's machines:

```yaml
    runs-on: ${{ vars.LINUX || 'ubuntu-latest' }}
```

```bash
gh variable set LINUX --body runherd-linux     # --org NAME: for all repositories of an organization
```

```bash
gh variable delete LINUX
```

Jobs start faster with VMs that are booted in advance:

```yaml
# server.yaml
warm:
  runherd-linux: { count: 2, hours: "mon-fri 08:00-20:00" }
```

`runherd pause` starts no more jobs anywhere, and `runherd target pause acme` none of one account. Jobs that run go on
to their end. The others wait at GitHub until `runherd resume` or `runherd target resume acme`, also for up to a day.

## If scale set creation was interrupted

If GitHub created a scale set but its reply was lost, Runherd may find a matching name on the next attempt.
The name and runner group alone cannot establish who created it. Runherd leaves the matching set untouched.
Check the account, runner group and (when present) scale set ID in the error against your GitHub settings and other
runner installations.

If GitHub returned `409 Conflict` when retrying an interrupted creation, the error cannot include a scale set ID. Open
*Settings → Actions → Runners* (and *Settings → Actions → Runner groups* for an organization) for the account and runner
group named in the error, and inspect any scale set with that name against other Runherd or Actions Runner Controller
installations. Delete a leftover set only after confirming it belongs to the interrupted operation and has no active
jobs. If another installation owns the name, give this one a distinct name or runner group.

Older versions of Runherd could leave a pending scale set without a recorded runner group. An administrator can
confirm which group Runherd should check before retrying.

1. Use `runherd target list` or `runherd status` to identify the target and scale set label in the error.
2. In GitHub, check *Settings → Actions → Runners*. For an organization, also check every group under
   *Settings → Actions → Runner groups*. Delete a leftover set only after confirming it belonged to the interrupted
   operation and has no active jobs.
3. Record the verified group with the following command. For a personal repository, omit `--group` to use `default`.

   ```bash
   sudo runherd github resolve-pending TARGET LABEL --group RUNNER_GROUP --confirm
   ```

Runherd records the confirmation in the audit log and wakes the worker for that target and label. The command
only applies to a pending creation and cannot replace a recorded group. It leaves remote scale sets untouched.
If a matching set exists in the confirmed group, reconciliation stops again. Once the name is free, Runherd
retries creation or finishes removing the local record if the target no longer needs the set.

## Public repositories and forks

A pull request from a fork contains code from a stranger. Runherd refuses such jobs before any of their code runs, and
the job's log says so. To allow them for some repositories:

```yaml
# server.yaml
github:
  - name: my-app               # as in `runherd github list`
    only: [someone/public-project]
    allow_forks: true
```

VMs keep such code away from your network and from other jobs, but it can use your CPUs and your internet connection.
To run it on GitHub's machines instead, write in the workflow:

```yaml
    runs-on: ${{ github.event.pull_request.head.repo.fork && 'ubuntu-latest' || 'runherd-linux' }}
```

Also let GitHub ask for approval first: *Settings → Actions → General → Approval for running fork pull request
workflows*.

## Who may use which machines

- At GitHub, *runner groups* decide which repositories of an organization may use the runners. Name one with
  `runner_group`.
- In `server.yaml`, `only` and `except` pick accounts and repositories, `labels` the sizes, `max_jobs` how many jobs run
  at once, and `machines` the machines:

  ```yaml
  # server.yaml
  github:
    - name: acme
      machines: { team: web }
  ```

  Labels of machines are set with `runherd machine label build-01 team=web`.

## GitHub Enterprise Server

```bash
sudo runherd github connect --org NAME --url https://github.example.com
```

Jobs talk to it as well. If its address is private or in the network of your machines, name it in
[`network.allow_private`](configuration.md#jobs-and-network). If its certificate comes from your own CA, name that in
[`ca_file`](configuration.md#basics). Runners with JIT configuration and scale sets need a version of GitHub Enterprise
Server that GitHub still supports.

## An App that you made yourself

Some companies create Apps by hand, or keep the key in an HSM. Give the App the permissions above, no webhook, and add
it to `server.yaml` with `client_id` and `private_key_file` or `sign_command`; see
[configuration.md](configuration.md#github).

## Two installations in one organization

Give the sizes different names, because at GitHub a name belongs to one installation. Runherd notices when another one
has a name already and says so in `runherd status`.
