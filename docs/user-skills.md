# User skills from Git sources

The `user-skills` profile clones skill repositories into the yard and links their skills for
every coding agent. It is selected by default in the yard named `default`; select it in another
yard with `yard -Y NAME config set ENVIRONMENT_PROFILES '... user-skills' --scope yard`, then
`yard -Y NAME init`. The shipped source is the [dev-flow](https://github.com/Dmitry-Borodin/dev-flow) skill.

`USER_SKILL_SOURCES` is a space-separated list of Git URLs:

```sh
yard [-Y NAME] config set USER_SKILL_SOURCES 'https://github.com/OWNER/skills git@example.org:team/skills' --scope yard
yard [-Y NAME] init
```

Subyard provides the skills but does not own them. Every `yard init` updates each clone under
`~/.local/share/subyard-user-skills/OWNER/REPO` to its source's default branch, as described under
[Refresh](#rules). Skills are linked into the clone, so changed skill files, including scripts
they run, take effect at once, and agents see new skills from their next session. A clone with
local changes, another branch checked out or diverged commits, or a source that cannot be
reached, is left as it is with a warning, and init completes; update such a clone yourself, for
example with `git pull`. Subyard never deletes a clone; it clones a configured source only when its directory
is missing or empty, so a deleted clone or store comes back on the next apply while that source
is configured and reachable.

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
  only where that path is free. An existing entry is never replaced.
- **Harness directories** are used as given: a symlinked harness directory is followed for
  linking and cleanup. A harness directory that cannot be created fails apply.
- **Ours.** A link is ours only when its text is exactly `<store>/<name>/skills/<link name>`
  with a valid name. Paths are compared as strings and never resolved, so hand-made, relative or
  differently spelled links are never touched.
- **Order.** Apply first clones every source, then unlinks, then links, so one run converges
  when a freed link path is taken over by another source.
- **Unlink.** Apply unlinks each of our links unless its name is a configured, non-skipped
  source and its target still has `SKILL.md`. So `yard profile disable user-skills`,
  deselecting the profile and running `yard init`, removing a source or deleting a skill folder
  removes those links and keeps the clones. To disable one skill, delete its folder in the
  clone; removing only its link gets it re-added. Apply moves a link aside and checks it again
  before removing it; anything else found there is moved back, or kept beside the path with a
  warning when it cannot be moved back, such as when the path was re-created.
- Other concurrent edits by the same user during a run are not guarded.

Out of scope:

- relative or differently spelled links into the store;
- a hand-made link with our exact spelling, which is treated as ours;
- merging, rebasing, switching or resetting a clone that cannot fast-forward, or deciding
  whether a source is trusted;
- a `.tmp-*` directory left in the store after the clone is killed with SIGKILL.
