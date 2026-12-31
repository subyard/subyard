---
name: subyard-cleanup
description: Inspect disk usage and clean explicitly disposable caches, recreate a selected yard while preserving registered projects, or end processes that agents left running. Also use before deleting a file or directory whose path is computed.
---

`yard status --space` measures storage; use `yard cleanup --help` for options.
Select the yard explicitly when several yards exist.
Soft cleanup removes only profile-declared `CLEANUP_CACHES`, preserving roots,
permissions and nested mounts without following symlinks. Installed toolchains, SDKs
and browser runtimes (e.g. `~/.cache/ms-playwright`) are not disposable caches.

Before manual deletion, identify the directory's owner and purpose; path checks do not prove disposability.
Delete by literal absolute path: no globs, relative paths, variables or `$(...)` in `rm` targets.
For a computed path, resolve it, check that it names exactly one existing entry, then delete it
with a separate command that spells the path out. To empty a directory, use soft cleanup or delete
its entries one by one. Never infer safety from name/age/size or delete `/tmp` wholesale.

`python3 /usr/local/share/subyard/skills/subyard-cleanup/agent-processes.py status` lists running
agents, the processes that agents left and recent sessions that ran out of memory. End one with `kill PID`, only when you know it is
yours or the operator asks. `kill $!` ends one process of a pipeline, not the whole job.

Review the hard-cleanup operation plan before confirming.
Hard cleanup stops and recreates the selected yard. It backs up its native data volume
independently and restores only complete registered project wrappers and registration data.
External bind sources stay on the host; other guest data, including agent authorizations
and histories, is discarded. The guest must be bootable enough to inspect its backup.
Unregistered workspaces, nested project mounts and external Git dependencies can refuse cleanup.
It can recover selected-yard migration failures but does not reset shared migration history.

After interruption, keep the same configuration/runtime and rerun hard cleanup for the
same yard. Do not delete its backup or recovery checkpoint; cleanup retires them after verification.

[Hard-cleanup plans and recovery limits](https://github.com/Subyard/Subyard/blob/master/docs/control-plane.md#selected-yard-cleanup).

Report measured space changes as observations: active builds, hardlinks, open files and shared storage affect them.
