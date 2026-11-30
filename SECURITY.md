# Security policy

## Supported versions

Only the latest release receives security fixes. Update with `yard update` before reporting
a problem found in an older release.

## Reporting a vulnerability

Report vulnerabilities privately through
[GitHub private vulnerability reporting](https://github.com/subyard/subyard/security/advisories/new).
Do not open a public issue, pull request or discussion for a suspected vulnerability.

Include the affected release (`yard version`), the yard type, the steps to reproduce and the
impact you observed. Follow-up, fixes and disclosure are coordinated in the advisory thread.

## Scope

In scope are the boundaries described in the [security boundary](docs/security.md): the owner
host and its personal data against a yard, host mounts and control sockets, credential delivery
to the selected yard, nested test-VM leases, and the release installer and update path.

Out of scope is anything that the [threat model](docs/security.md#threat-model) excludes,
such as an agent that turns hostile inside its own yard and uses what that yard was given,
and vulnerabilities in Incus, the Linux kernel or the coding tools themselves; report those
to their own projects.
