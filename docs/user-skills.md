# User skills from Git sources

The `user-skills` profile clones skill repositories into the yard and links their skills for
every coding agent. It also links Claude Code agent definitions from the same sources.
The profile is selected by default in the yard named `default`. Select it in another yard
with `yard -Y NAME config set ENVIRONMENT_PROFILES '... user-skills' --scope yard`, then
`yard -Y NAME init`. The shipped source is [dev-flow](https://github.com/Dmitry-Borodin/dev-flow).

`USER_SKILL_SOURCES` is a space-separated list of Git URLs:

```sh
yard [-Y NAME] config set USER_SKILL_SOURCES 'https://github.com/OWNER/skills git@example.org:team/skills' --scope yard
yard [-Y NAME] init
```

Every `yard init` updates each clone under `~/.local/share/subyard-user-skills/OWNER/REPO`
to its source's default branch, subject to the [refresh rules](#rules). Skills and agent
definitions link directly to the clone. Changes to skill files, including scripts they run,
take effect at once. New sessions discover new skills and agent definitions. Init completes
with a warning if a clone needs a manual update or its source is unreachable. Subyard keeps
clones and recreates a missing or empty clone on the next apply while its source is configured
and reachable.

## Switch one skill off or on

Agents in the yard find the command through the skill `subyard-user-skills`; ask one, or run it in
the yard as its developer:

```sh
command="$HOME/.local/share/subyard-user-skills/subyard.local/user-skills/guest.sh"
bash "$command" list
bash "$command" disable NAME
bash "$command" enable NAME
```

It takes effect at once, without the host, root or network; new agent sessions see the change. The
choice survives `yard init` and updates. An existing yard gets the command with its next `yard init`.

## Rules

`guest.sh` runs as the yard developer in a running yard; a stopped yard is a no-op that
reports converged. Check reports drift, apply converges, and the post-apply check (verify)
accepts skipped sources. Check and verify never contact a source, so readiness does not depend
on the network or on new upstream commits. The profile declares `init_refresh`, so every
`yard init` also runs the best-effort refresh below.

- **Name.** From each URL, the query and fragment are dropped first, then the authority with
  any userinfo, or the SCP host. The name is the last two path segments, without a trailing
  `.git`, and must match `SEG/SEG` with `SEG` = `[A-Za-z0-9][A-Za-z0-9._-]*`. For example,
  `https://github.com/OWNER/skills` and `git@example.org:group/sub/skills` give `OWNER/skills`
  and `sub/skills`; a bracketed SCP host such as `git@[::1]:OWNER/skills` is stripped whole.
  Credentials in URLs are unsupported: use public or SSH-key repositories.
- **Skipped sources.** A source is skipped when its name is invalid, equals an earlier name, or
  its clone fails. Apply prints a warning that names only the source position or the validated
  name, never URL text; check reports drift, so status shows `ready: false`; verify accepts it,
  so init and `yard profile enable user-skills` complete and the next enable or init retries.
- **Clone.** Only when `~/.local/share/subyard-user-skills/<name>` is missing or empty: one
  `git clone` with `GIT_ALLOW_PROTOCOL=https:ssh:file:subyard-github` (`subyard-github` is the
  GitHub profile's broker transport), no terminal prompt and no input, stopped after 60 seconds
  (killed 10 seconds later), into a sibling temporary directory that is then moved into place.
  A non-empty directory is never replaced.
- **Refresh.** For each existing clone, in order: `git fetch` and `git remote set-head origin -a`
  with the clone settings above, so a renamed default branch of the source is followed; then,
  unless `origin/HEAD`'s branch is already contained in `HEAD`, `git merge --ff-only` to it,
  only when `HEAD` is exactly that branch, `git status --porcelain` is empty (untracked files
  count) and the branch has no commits missing from the source. Otherwise, and when a Git step
  fails, it prints a warning with the reason and keeps the clone. Then it unlinks and links as
  apply does. It never clones a missing source; apply does that. Each network step is stopped
  after 60 seconds (killed 10 seconds later), and init stops a whole profile refresh after 5
  minutes. Refresh warnings never change readiness or the init result.
- **Link.** Each `skills/<skill>/SKILL.md`, except `subyard-*` names, is linked as
  `<harness>/<skill>` → `<store>/<name>/skills/<skill>` in `~/.agents/skills`,
  `~/.claude/skills`, `~/.config/opencode/skills`, `~/.pi/agent/skills` and `~/.hermes/skills`,
  only where that path is free. Each `agents/*.md` file is linked under `~/.claude/agents`
  with its original filename and the same occupied-path rule. The dev-flow source supplies
  `developer` and `reviewer` as user-level Claude Code agents.
- **Switched-off skills.** `~/.config/subyard-user-skills/disabled` in the yard holds one skill name
  per line. A skill with that name is linked from no source; its other skills and its agents stay.
  Without the file every skill is on. Lines that name no skill have no effect and are kept. If the file
  cannot be read, apply and refresh warn and link every skill, and the command refuses to run. The
  command knows only the skills of configured sources; `subyard-*` names cannot be switched. Neither a
  disabled skill nor an unreadable file is drift; a link of ours to a disabled skill is.
- **Command.** Apply and refresh install `guest.sh`, its skill and the names of the configured sources
  (no URLs) in the store as `subyard.local/user-skills`, so no source can use that name. A missing or
  outdated copy is drift. Its skill is linked by the rules here; with no sources configured, that link
  and the list of names are removed.
- **Harness directories.** Linking and cleanup skip any harness with a symlink at the
  directory itself or at a parent below the user's home. Links created there by older
  releases stay until removed by hand. A harness directory that cannot be created fails apply.
- **Ours.** A link is ours only when its text is exactly `<store>/<name>/skills/<link name>`
  for a skill or `<store>/<name>/agents/<link name>` for an agent Markdown file, with a valid
  source name. Ownership uses the original link text, so relative or differently spelled
  links are preserved.
- **Order.** Apply first clones every source, then unlinks, then links, so one run converges
  when a freed link path is taken over by another source.
- **Unlink.** Apply unlinks each of our links unless its name is a configured, non-skipped
  source whose target still has `SKILL.md` (skills) or is a Markdown file (agents).
  Disabling the profile, deselecting it and running `yard init`, removing a source, deleting
  a skill folder or deleting an agent file removes the corresponding links and keeps the clones.
  Apply restores a missing link when its source entry survives. It moves a stale link aside
  and checks it again before removing it; anything else found there is moved back, or kept beside the path with a
  warning when it cannot be moved back, such as when the path was re-created.
- After rollback to a release without the command, the next `yard init` links every skill again and
  removes the command's link; the choice stays in its file and applies after the next upgrade and `yard init`.
- After rollback to a release without agent linking, existing agent links keep working, and the
  next upgrade restores cleanup of stale links.
- Every mode and the command take one lock while they read the choice and read or change links; a run
  that cannot get it within 60 seconds fails.
  Other concurrent edits by the same user during a run are not guarded.

Out of scope:

- relative or differently spelled links into the store;
- a hand-made link with our exact spelling, which is treated as ours;
- merging, rebasing, switching or resetting a clone that cannot fast-forward, or deciding
  whether a source is trusted;
- a `.tmp-*` directory or file left in the store or beside the choice file after a run is killed with SIGKILL;
- a file or directory put by hand where the command keeps its own: apply fails until it is removed.
