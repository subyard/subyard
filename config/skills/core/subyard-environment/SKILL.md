---
name: subyard-environment
description: Inspect this Subyard yard's runtime version, selected profiles, and capability guidance.
---

Read this yard's offline runtime snapshot from any project:

```sh
python3 /usr/local/share/subyard/skills/subyard-environment/facts.py
```

`last_success.version` is the Subyard version of the last completed guest-helper refresh.
`selected_profiles` is selection, not installed capabilities; readiness remains `unknown`.
For `incomplete` (nonzero exit), use only `last_success`. Missing or invalid facts mean unknown.
These are offline snapshots; owner changes appear after guest refresh.

Read the owner's recent failures and actions for this yard (failed RPC requests, update and setup
attempts, and profile services that a release update kept or, in earlier releases, recreated, with their live work):

```sh
python3 /usr/local/share/subyard/skills/subyard-environment/facts.py host-errors
```

A value-free snapshot as of `generated_at` (codes, statuses, setting names); report it to the
operator, who sees full text with `yard logs --rpc` or `--updates` on the owner. In `services`,
`live_work` lists this yard's interrupted or kept items, such as test-VM leases, and
`other_live_work` counts the rest. Nonzero exit or
`unavailable` means unknown, not "no errors".

Find capability instructions in `/usr/local/share/subyard/skills/*/SKILL.md`.

For owner-managed Git approval prompts, see [configuration](https://github.com/Subyard/Subyard/blob/master/docs/configuration.md#commit-and-push-approval-prompts).
