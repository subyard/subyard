---
name: subyard-agent-bridge
description: Run a worker of the other vendor (Claude from Codex or Codex from Claude), send messages, handle operator approvals, and resume its session. Use native subagent tools within one vendor.
---

# Cross-vendor workers

Run `python3 <this-skill-directory>/bridge.py`. Python 3 and the selected vendor's
CLI must be installed; `/usr/local/bin/<vendor>` is preferred over PATH, and shell
functions are not used. `--executable /absolute/path` selects another real CLI.
The bridge needs a reachable systemd user manager. Each `start` or `resume`
runs in a new transient scope.
The bridge inherits credentials,
configuration and permissions. Claude uses the native stdio permission host without
overriding its configured permission mode. No SDK package or Orca is required.
A Claude worker inherits user settings, so a `bypassPermissions` default suppresses prompts (`-- --setting-sources project` restores them).

Create a private worker directory **outside the repository** (for example with
`mktemp -d /tmp/subyard-worker.XXXXXX`), mode `0700`, and put the assignment in
`task.md` (or supply `--task FILE`). Choose model/effort explicitly, or use a role:

```sh
python3 <this-skill-directory>/bridge.py start --vendor codex --model MODEL --effort high --cwd /absolute/project --dir /tmp/WORKER
python3 <this-skill-directory>/bridge.py send --dir /tmp/WORKER --message 'Additional instruction'
python3 <this-skill-directory>/bridge.py status --dir /tmp/WORKER
python3 <this-skill-directory>/bridge.py wait --dir /tmp/WORKER --timeout 60
python3 <this-skill-directory>/bridge.py interrupt --dir /tmp/WORKER
python3 <this-skill-directory>/bridge.py stop --dir /tmp/WORKER
```

Use `--vendor claude` for Claude. `send` also reads stdin when `--message` is
omitted. The detached bridge owns the worker's stdio; commands return promptly.
`wait` blocks until terminal state, a pending approval or its timeout. Exit codes:
done `0`, failed `1`, pending approval `2`, interrupted `130`, timeout `124`.
Always check `wait`'s exit code and, on `2`, show the blocked request to the operator without interrupting or stopping the worker (see [Operator approvals](#operator-approvals)).
The `PENDING APPROVAL` summary goes to stderr and stdout stays JSON.
Use one background/event wait call for long waits; no coordinator polling loop is
needed. `--timeout` also bounds lock waits for commands. `stop` waits for
interruption and is idempotent. If waiting for the turn or worker lock times out,
`stop` stops the scope directly and verifies it is empty or gone.
A crashed run reports `failed`. If scope cleanup cannot be verified, `stop` and
`resume` fail with a cleanup diagnostic. If `resume` times out waiting for a
lock, run `stop` to recover the scope before retrying.

`start --role developer|reviewer|observer` supplies model and effort defaults.
Codex selects the newest available Sol for developer, Astra for reviewer, and
Luna for observer. The bridge looks up models on the worker's app-server
connection before starting the thread. If the catalog returns an error, a
malformed page, or no match, Codex uses its configured default model. Claude
uses `opus` for developer and reviewer
and `haiku` for observer. Effort defaults to high for developer and reviewer
and medium for observer. Explicit `--model` and `--effort` override these defaults.
Developer and observer inherit native permissions; observer receives a no-source-edit
instruction. Reviewer uses a native Codex read-only profile with writable `/tmp`
and `$TMPDIR`, or Claude's required Bash sandbox plus an Edit deny rule covering
all repository file tools. The Codex reviewer can read the repository and write
temporary files. Its base profile restricts network access, so a network operation
can prompt even when a developer with full access runs the same command directly.
Reviewer TMPDIR must be outside the repository. Use
`--env TMPDIR=/tmp/SCRATCH` if necessary. Reviewer presets require native sandbox support.

Repeat `--env K=V` to override child environment values; other values, including
PATH/TMPDIR, are inherited. `--cwd` selects the worktree. Add arbitrary vendor
arguments after `--`, e.g. Codex `-- -c key=value --profile NAME` or Claude
`-- --permission-mode manual --max-turns 4 --append-system-prompt 'Extra context'`.
Native flags are retained on resume and must preserve the stdio protocol.
`start --compact-window TOKENS` sets the auto-compact threshold (no default): Claude
`CLAUDE_CODE_AUTO_COMPACT_WINDOW`, Codex `-c model_auto_compact_token_limit`; it is retained
on resume, and an explicit `--env` or `-c` of the same setting conflicts with it.
The bridge always sets Claude's permission host to stdio. For Codex, it
translates `--sandbox` or `-s` to `sandbox_mode` and checks the reported sandbox
before each turn. The Codex reviewer preset pins its permission profile and
requires the server to confirm the profile and writable roots on both start and
resume. An explicit sandbox mode conflicts with the Codex reviewer preset.

`state` is JSON with `status` (`launching`, `running`, `done`, `failed`, `interrupted`),
launcher or bridge PID, session/turn IDs, scope, generation and pending approval IDs.
`status` lists queued message filenames. `status` and `wait` include full pending
requests in `approval_requests`. For a finished or stopped worker,
`status`, `wait`, and `list` report cleanup as `verified` once its scope is empty or
gone, or `unverified` otherwise. `events.jsonl` contains messages, tool summaries,
approval requests and decisions, and terminal outcomes. Terminal state
publishes `result_file`, the path to the run's
`result.json` with state, exit code, session ID, model, duration and token usage.
If Codex falls back to its default model, state and results include a
`model_fallback` reason of `no_match` or `error`.
Claude token usage sums top-level integer counters across all results in the run.
Immediately after a crash, `status` and `wait` can report `failed` before recovery
publishes `result_file`.
Only `done` publishes `final_file`, the path to `final.md` with the full report.
Use the paths from the current state. `events.jsonl`, `tail` output, and
`final.md` are private and may contain secrets. The bridge applies best-effort
redaction when writing events. `tail` displays the stored summaries.
Keep native stderr in `bridge.log` and protocol bodies private as well.
Terminal events and `result.json` carry a `cause` (native turn status and thread, interrupt file, signal, closed
stream with exit code, stop). Only the worker's own Codex thread and turn, or Claude events without
`parent_tool_use_id`, end the turn or reach `final.md`; Codex sub-agent turn ends and errors are `subagent` events in `events.jsonl`.
A Claude turn ends with the first result after Claude reports the bridge's message as started; a result while it is
only queued, such as one for a background task left by the previous run, is logged as `ignore_stale_turn_end`. Claude background tasks still running
when a turn ends or is interrupted are listed as `background_tasks` in `result.json` and `events.jsonl`; the next
`resume` or `stop` ends them, so a worker must wait for tasks its report needs.
`activity.log` (path in `status` as `activity_log`; previous part `activity.log.1`, together at most 256 KiB)
logs bridge decisions and protocol summaries without message or error text; read it directly, e.g. `tail -n 50 PATH`.

Use `tail --dir /tmp/WORKER -n 20` for recent messages, tool summaries, approvals,
and errors. Approval events remain visible after the request is answered or canceled.
New events have a UTC timestamp and include the vendor's stage on tool events when available.
`start --name NAME` names a worker. `list --root /tmp/PRIVATE-WORKER-ROOT` prints a
table of workers under that root. Add `--json` for the full records and `--mine` for only
the workers this session started or resumed.

## Parent session

`start` and `resume` record the calling Claude Code or Codex session as `parent` in `state`
(vendor, session or thread ID, PID and its start time). When that process exits, crashes or is
killed, the bridge interrupts the turn and stops the worker within about a second with cause
`parent_exit`; `resume` continues the session. Ctrl+C or Esc that ends only the parent's turn
leaves workers running (Ctrl+C in an idle Codex exits it, which stops them); run `stop`, or
`interrupt` to end only the worker's turn. Workers without a parent PID are never stopped this
way, including those started from a Codex app or exec server, which serves many threads.

A Claude parent runs `wait` as a background command and is notified when it ends. A Codex
parent receives `[subyard-bridge] worker NAME (DIR, generation G) STATUS` through
`codex queue` when the worker ends or an approval waits; an idle parent starts a turn, a busy one
reads it after its current turn. The run retries a failed notice; `status`, `wait` and `resume`
retry unsent ones. Each notice is sent at least once per generation and event, and is shown in
`parent_notified`. After repeated refusals, for example from a Codex sub-agent thread, it is
`refused` with a reason; then use `wait` or `list --mine`.

`send` requires an active worker. It steers the current Codex turn and carries
rejected messages into the next turn. For Claude, `send` queues the message
for the next user turn of the same session. The bridge starts that turn
automatically after the current turn succeeds and keeps the message queued until
its result arrives. A `send` receipt confirms the inbox write. `status` shows the queue.

To continue a finished or stopped worker, run `resume --dir /tmp/WORKER --task FILE`,
or replace `task.md` and omit `--task`. A worker needs a session ID to resume
with its existing model, effort and cwd. On resume, Codex continues the thread
with its existing model. The bridge records the model Codex reports.

## Operator approvals

1. When `wait` returns 2, read `approval_requests` in its output. You can also use
   `status --dir /tmp/WORKER` or `approvals --dir /tmp/WORKER` while the worker is
   waiting.
2. Use the coordinator's interactive question tool, when available, to ask the
   operator to approve or deny. Show the worker and request ID, the action and
   reason, and all relevant details such as the command and working directory,
   network host and protocol, or paths and proposed changes. Find Codex-specific
   details in `request.params` and the associated `item`. If an interactive
   question tool is unavailable, ask in chat. Wait for an explicit decision.
3. Run `approve NNNNNN --dir /tmp/WORKER` or `deny NNNNNN --dir /tmp/WORKER`.
   Each ID can be answered only once. A request with `can_approve: false` can only be denied.
   Then run `wait` again.

Integrations can read `turns/GENERATION/approvals/NNNNNN.json` using the ID in
`state.pending_approvals`. It contains the vendor, method, tool, command, working
directory, reason, native request, and available Codex item. For Codex, the working
directory defaults to the configured `--cwd` when absent from the native request and item.
The bridge applies best-effort credential redaction to the displayed and stored
request. Keep approval details private. Publish a sibling `.reply` containing exactly
`allow` or `deny` by atomic rename.

The bridge answers the native request and removes both files. Codex command and
file approvals use the single-operation decision. Codex permission grants can
apply to subsequent commands in the current turn. Show that scope to the
operator before requesting approval. Denying a grant returns an empty permission
set. Interruption or failure cancels pending requests and removes their files.
Old approval IDs are not reused on resume.

Supported requests are Codex command execution (including managed network
access), file changes, permission grants, legacy `execCommandApproval` and
`applyPatchApproval`, and Claude `can_use_tool`. The bridge never sends a session
approval or rule amendment. Unsupported requests and invalid, unsolicited, or
duplicate replies fail closed.
