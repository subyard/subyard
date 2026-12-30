---
name: subyard-github
description: Request temporary GitHub App authorization for commands. Use for every GitHub CLI (gh) command, because gh without subyard-github run is not authorized.
---

<!-- subyard-managed-v1 -->
Run GitHub CLI commands as `subyard-github run -- gh ...`, rather than `gh auth login`.
Open and edit pull requests, issues and comments the same way, not with a GitHub connector or app of the
agent: it uses another account and can stop to ask for every write.
For an arbitrary command or ambiguous repository, use
`subyard-github run --repo owner/repo -- <command> [args...]`; the child receives `GH_REPO`.
App repository/permission grants apply; tokens cannot combine installations.
Direct Git commands do not mint an initial CLI token; use `--repo` when a Git hook needs `GH_TOKEN`.

`subyard-github status --git` reports the owner-selected Git mode: `off` preserves
original authentication; `broker-first` tries App access first; `broker-last` tries
original access first. These modes support ordinary GitHub HTTPS/SSH Git commands,
but do not authorize `gh`. Explicit `run` keeps HTTPS broker-only and SSH original.
App pushes need Contents write and, for workflow changes, Workflows write.
Never automatically retry a failed/partial push under another identity.

`subyard-github status --runtime` reports the access mode. In `proxy` mode the same commands
work, but `GH_TOKEN` in the child is not a credential: only `gh` and Git over HTTPS can use it,
not curl, SDKs or other tools, and Git LFS is not proxied. A line that starts with
`subyard-github:` is the broker's own answer and says what to do next.

See [Git modes, owner configuration and compatibility limits](https://github.com/Subyard/Subyard/blob/master/docs/github.md#ordinary-git-with-original-authentication-fallback).
