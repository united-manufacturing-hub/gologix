# Security

This repository is a fork of [danomagnum/gologix](https://github.com/danomagnum/gologix), maintained by UMH Systems GmbH. It carries patches that `benthos-umh` needs and that upstream has not taken.

## Reporting a vulnerability

Report privately through this repository's [security advisories](https://github.com/united-manufacturing-hub/gologix/security/advisories/new), or by email to security@umh.app. Please do not open a public issue.

If the vulnerability is in code this fork shares with upstream rather than in a UMH patch, tell us, and we will coordinate with the upstream maintainer rather than disclose it ourselves first.

## What this fork is used in

The code here ships inside the `benthos-umh` container, which ships inside `umh-core`, which runs on customer edge devices and talks to industrial controllers over EtherNet/IP. Treat findings here as reaching production.
