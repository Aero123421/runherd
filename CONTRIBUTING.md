# Contributing

Bug reports and small fixes are welcome as they are. Please open an issue before a larger change, so that we can agree on
the direction first.

## Building and testing

```bash
make
```

builds `bin/runherd` with the helpers for its guests inside. A plain `go build` leaves them out, so that an agent made that
way cannot start VMs.

```bash
go test ./...
```

`make check` runs what CI checks besides the tests. The tests need no network, no virtual machine and no root. Some do
more when they can:

| Variable | Effect |
|---|---|
| `RUNHERD_TEST_POSTGRES=postgres://…` | also test against PostgreSQL; needs the right to create databases |
| `RUNHERD_TEST_VM=1` | boot real VMs with QEMU (slow without KVM), as root; needs `RUNHERD_TEST_IMAGE`, and for the program inside VMs genisoimage, erofs-utils and node |
| `RUNHERD_TEST_IMAGE=/path/to/image` | the cloud image for that, such as `ubuntu-24.04-minimal-cloudimg-amd64.img`; it is not changed. `internal/disk` also converts it to every format and compares the results with `qemu-img` |
| `RUNHERD_TEST_TOOLKIT=/path/to/folder` | try the cache with GitHub's own client, from a folder where `npm install @actions/cache` was run |
| `RUNHERD_TEST_SLOW=1` | run GitLab's own test for plugins against ours, about 20 seconds |
| `RUNHERD_TEST_ROOT=1` | as root, test the firewall, QEMU and the program inside VMs in namespaces of their own, and the cache on small disks that fill up, fail or lose power; needs nftables, iptables, QEMU, erofs-utils, node, `mkfs.ext4` and `mkfs.xfs` |

`test/e2e` runs a whole installation in one process, with a fake GitHub and VMs that are really processes. Start there
when you change how things fit together.

## Style

- Read [docs/architecture.md](docs/architecture.md) first. Its five rules matter more than anything below.
- Plain Go: standard library first, `log/slog`, `context` as the first parameter, errors wrapped with what was attempted.
- Comments say why, or what a caller may rely on. They do not repeat the code.
- Messages that people see say what is wrong and what to do about it, in simple words.
- No option without someone who needs it. A good default is better.
- Tests check behaviour that matters, with real dependencies where possible. No mocks of our own packages.

## Security

Please report vulnerabilities as described in [SECURITY.md](SECURITY.md), not in a public issue.
