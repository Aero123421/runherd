# Security

## Reporting a vulnerability

Please report it [privately at GitHub](https://github.com/Aero123421/runherd/security/advisories/new), not in a public
issue. Say which version you used, what an attacker needs, and how to see the problem. You get an answer as soon as we
have looked at it, and credit in the advisory if you like.

Fixes appear in a new release of the latest version. There are no separate fixes for older ones.

## What counts

The [threat model](docs/threat-model.md) says what Runherd protects from whom. A way around anything it promises is a
vulnerability, for example:

- a job that reaches your network, its host, or another VM;
- a job that reads or writes the cache of another repository, or gives data to a branch that it may not write to;
- a pull request from a fork that runs without `allow_forks`;
- a machine that acts for another one, or an agent or job that gets credentials of the server;
- anything in the web interface or the API that works without the right role.

Its last section lists what is not protected.
