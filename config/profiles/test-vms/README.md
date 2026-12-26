# Test VM host-sink lifecycle

The test-vms yard preset remains in config/yards/profiles/test-vms.env.
This package contributes only a read-only full-uninstall ownership assessment.
It does not add provisioning, profile enablement or runtime activation.

Its shipped full_cleanup hook recognizes the exact host-sink service, timer,
engine helper and enablement link for the selected installation's data root.
The generic teardown boundary synchronously drains those approved units before
removing their files or data. A sink serving another data root is preserved.
Private retained evidence adds a conditional read-only ownership proof to the
central plan. After consent, the owner checks bounded source metadata, including
host companions tied to approved incidents. Core repeats the check after draining
producers and before resource deletion. Unknown or foreign evidence refuses
dependent cleanup without printing records.

Run its host-free ownership checks with config/profiles/test-vms/tests/run.sh.
Installed-runtime, delayed sink and reboot checks belong to the full-uninstall
disposable-VM acceptance lane. The profile
[`tests/e2e/acceptance.sh`](tests/e2e/acceptance.sh) runs both the supported-upgrade cold-acquire
and full-uninstall lanes by default. Its lane inventory keeps both mandatory for release collection.
The cold lane requires the collector's checksum-verified frozen public candidate.

`tests/run.sh --preflight` selects `TestBaseRecipeInstallerContract` and the required service
checks. The recipe test unpacks the production bundle and runs the real base recipe and installer
for each environment with only physical effects replaced. Missing or skipped required cases fail
the preflight. The core suite owns the separate installer identity regression.

Recipe/archive producer, installer or called library, broker activation and release migration
changes require `tests/e2e/acceptance.sh --slot N --lane broker-cold-upgrade`. It installs the
checksum-pinned published direct-update anchor, initializes a disposable broker owner,
and invokes its supported updater with the frozen candidate. The update changes the registered broker in
place: its yard, settings, a held lease and an open SSH session stay. The lane then removes the bases,
and the candidate's first acquire builds and validates its base, grants a
singleton, proves SSH and a second boot, releases it, and returns available without pending
builders or VMs. The fixture reuses `dev/e2e/staging-reliability.sh --supported-upgrade` and its
marker-owned cleanup on a 50 GiB `android-test` guest: its cold builder needs 34 GiB free
beside the installed baseline, candidate and owner. Host-free checks do not establish real
package, NetworkManager, Incus, systemd or boot behavior.

Lease requests accept `debian-13` (the default), `ubuntu-24.04`, or `ubuntu-26.04` with `--image`.
The broker keeps a current base for each OS and type, and refresh/status identify both.
The optional trailing `image` protocol field follows `vm_count` and `disk_size`;
`-` retains the default disk. Old requests and persisted image-less records retain their
original Debian behavior. Explicit images require the advertised `image-v1` capability.
