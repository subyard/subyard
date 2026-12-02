#!/usr/bin/env bash
# guest.sh against local sources and unreachable ones, as the current user.
set -euo pipefail
guest="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/guest.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/subyard-user-skills-test.XXXXXX")"
trap 'rm -rf -- "$work"' EXIT
fail() { printf 'user-skills guest test: %s\n' "$*" >&2; exit 1; }
run() { HOME="$work/home" bash "$guest" "$@"; }
harnesses=(.agents/skills .claude/skills .config/opencode/skills .pi/agent/skills .hermes/skills)
repo() { # <owner/repo> <skill...>
  local dir="$work/$1"
  shift
  for skill in "$@"; do mkdir -p "$dir/skills/$skill" && printf -- '---\nname: %s\n---\n' "$skill" >"$dir/skills/$skill/SKILL.md"; done
  git -C "$dir" init -q && git -C "$dir" add -A
  git -C "$dir" -c user.name=t -c user.email=t@example.org commit -qm skills
}
repo owner/skills demo taken subyard-x
repo owner/more extra
repo owner/old same
repo owner/new same
mkdir -p "$work/owner/skills/agents"
for agent in demo taken dangling gone; do
  printf -- '---\nname: %s\n---\n' "$agent" >"$work/owner/skills/agents/$agent.md"
done
printf 'ignored\n' >"$work/owner/skills/agents/notes.txt"
git -C "$work/owner/skills" add agents
git -C "$work/owner/skills" -c user.name=t -c user.email=t@example.org commit -qm agents
mkdir -p "$work/home/.claude/skills" "$work/home/.config" "$work/outside/skills" "$work/elsewhere" "$work/agent-outside"
ln -s "$work/outside" "$work/home/.config/opencode"
ln -s "$work/agent-outside" "$work/home/.claude/agents"
printf 'mine\n' >"$work/home/.claude/skills/taken"
good="file://$work/owner/skills/.git" more="file://$work/owner/more" bad="file://$work/missing/other.git"
store="$work/home/.local/share/subyard-user-skills" clone="$work/home/.local/share/subyard-user-skills/owner/skills"
agent_harness="$work/home/.claude/agents"
ln -s "$clone/agents/stale.md" "$work/agent-outside/stale.md"
ln -s "$clone/skills/stale" "$work/outside/skills/stale"
links_are() { # <expected readlink of demo, empty for none>
  for harness in "${harnesses[@]}"; do
    [ "$(readlink "$work/home/$harness/demo" || :)" = "$1" ] || fail "$harness demo link is not '$1'"
  done
}

[ "$(run check "$good" "$bad")" = work ] || fail 'check missed missing clones'
run apply "$good" "$bad" 2>"$work/stderr"
grep -q 'warning: could not clone missing/other; .*retry yard profile enable user-skills or yard init' "$work/stderr" || fail 'missing warning'
[ ! -L "$work/outside/skills/demo" ] && [ -L "$work/outside/skills/stale" ] || fail 'reconciled skills under a symlinked ancestor'
[ ! -L "$work/agent-outside/demo.md" ] && [ -L "$work/agent-outside/stale.md" ] || fail 'reconciled agents under a symlinked harness'
[ -z "$(run verify "$good" "$bad")" ] || fail 'verify reported drift inside a symlinked path'
mv -T "$work/home/.config/opencode" "$work/opencode-link"
mv -T "$agent_harness" "$work/agent-harness-link"
mkdir -p "$agent_harness"
printf 'mine\n' >"$agent_harness/taken.md"
ln -s "$work/missing" "$agent_harness/dangling.md"
[ "$(run check "$good")" = work ] || fail 'check missed free harnesses'
run apply "$good"
links_are "$clone/skills/demo"
[ "$(readlink "$agent_harness/demo.md")" = "$clone/agents/demo.md" ] || fail 'agent not linked'
[ "$(cat "$agent_harness/taken.md")" = mine ] || fail 'replaced an occupied agent file'
[ "$(readlink "$agent_harness/dangling.md")" = "$work/missing" ] || fail 'replaced a dangling agent link'
[ ! -L "$agent_harness/notes.txt" ] || fail 'linked a non-Markdown file'
[ -z "$(run check "$good")" ] || fail 'agent links did not converge'
for harness in "${harnesses[@]}"; do [ ! -e "$work/home/$harness/subyard-x" ] || fail 'linked a shipped name'; done
[ "$(cat "$work/home/.claude/skills/taken")" = mine ] || fail 'replaced an existing entry'
[ -z "$(run verify "$good" "$bad")" ] || fail 'verify rejected an unreachable source'
[ "$(run check "$good" "$bad")" = work ] || fail 'check stopped retrying'
[ -z "$(find "$store" -name '.tmp-*')" ] || fail 'left a temporary clone'
# Credentials in a source never reach a warning, error or path; invalid sources warn by position.
run apply "$good" "https://user:canary-pw@example.invalid/" "file://$work/missing/repo.git?access_token=canary-token" \
  "https://example.invalid?access_token=/canary/leaf" "https://example.invalid/single-canary" 2>"$work/stderr"
for expected in 'skipped source 2: its path' 'could not clone missing/repo;' 'skipped source 4: its path' 'skipped source 5: its path'; do
  grep -q "$expected" "$work/stderr" || fail "missing warning: $expected"
done
! grep -q canary "$work/stderr" || fail 'a warning shows URL text'
[ -z "$(find "$work/home" -name '*canary*')" ] || fail 'a path contains URL text'
[ "$(run check "$good" "https://example.invalid/single")" = work ] || fail 'check accepted an invalid source'
[ -z "$(run verify "$good" "https://example.invalid/single")" ] || fail 'verify rejected an invalid source'
printf 'local\n' >"$clone/skills/demo/SKILL.md"
run apply "$good"
[ "$(cat "$clone/skills/demo/SKILL.md")" = local ] || fail 'touched an existing clone'
[ -z "$(run check "$good")" ] || fail 'converged sources report drift'
# Two sources for one name: warn, keep the first, stay not ready.
run apply "$good" "$good/" 2>"$work/stderr"
grep -q 'warning: skipped source 2: owner/skills duplicates an earlier source' "$work/stderr" || fail 'missing duplicate warning'
[ "$(run check "$good" "$good/")" = work ] || fail 'duplicate source reported ready'
links_are "$clone/skills/demo"
# A source removed from the list loses its links and keeps its clone.
run apply "$good" "$more"
[ -L "$work/home/.agents/skills/extra" ] || fail 'second source not linked'
run apply "$good"
[ ! -L "$work/home/.agents/skills/extra" ] && [ -f "$store/owner/more/skills/extra/SKILL.md" ] || fail 'removed source handling'
# A deleted skill folder loses its links.
mkdir -p "$clone/skills/gone" && printf 'gone\n' >"$clone/skills/gone/SKILL.md"
run apply "$good"
mv -T "$clone/agents/gone.md" "$work/gone.md"
[ "$(run check "$good")" = work ] || fail 'check missed a deleted agent'
run apply "$good"
[ ! -L "$agent_harness/gone.md" ] || fail 'kept a deleted agent link'
mv -T "$clone/skills/gone" "$work/gone"
[ "$(run check "$good")" = work ] || fail 'check missed a dangling link'
run apply "$good"
[ ! -L "$work/home/.agents/skills/gone" ] || fail 'kept a deleted skill link'
# One apply converges when a source is replaced by one with the same skill name, and when the
# winning skill folder is deleted while another source has that name.
old="file://$work/owner/old" new="file://$work/owner/new" same="$work/home/.agents/skills/same"
run apply "$good" "$old"
run apply "$good" "$new"
[ "$(readlink "$same")" = "$store/owner/new/skills/same" ] && [ -z "$(run verify "$good" "$new")" ] || fail 'source replacement needs a second apply'
run apply "$good" "$new" "$old"
mv -T "$store/owner/new/skills/same" "$work/same"
run apply "$good" "$new" "$old"
[ "$(readlink "$same")" = "$store/owner/old/skills/same" ] && [ -z "$(run verify "$good" "$new" "$old")" ] || fail 'deleted winner needs a second apply'
run apply "$good"
# Disable unlinks only links spelled exactly as ours and keeps the clones.
skills="$work/home/.agents/skills"
ln -s "$work/elsewhere" "$skills/foreign"
ln -s "$work/missing" "$skills/foreign-dangling"
ln -s "$store/../x/skills/foreign-dotdot" "$skills/foreign-dotdot"
ln -s "$store/redirect/x/y/skills/foreign-redirect" "$skills/foreign-redirect"
ln -s "$clone/skills/demo" "$skills/mismatch"
ln -s "$store/x/skills/onesegment" "$skills/onesegment"
ln -s ../../.local/share/subyard-user-skills/owner/skills/skills/demo "$skills/relative"
python3 -c 'import os, sys; os.symlink(sys.argv[1] + "\n", sys.argv[2])' "$clone/skills/newline" "$skills/newline"
[ "$(run check)" = work ] || fail 'disable check missed our links'
run apply
[ -z "$(run check)" ] || fail 'links remain after disable'
links_are ''
[ ! -L "$agent_harness/demo.md" ] && [ -f "$clone/agents/demo.md" ] || fail 'disable did not unlink the agent and preserve its source'
[ "$(cat "$agent_harness/taken.md")" = mine ] && [ -L "$agent_harness/dangling.md" ] || fail 'disable removed an occupied agent'
for kept in foreign foreign-dangling foreign-dotdot foreign-redirect mismatch onesegment relative newline; do
  [ -L "$skills/$kept" ] || fail "removed foreign link $kept"
done
[ "$(cat "$work/home/.claude/skills/taken")" = mine ] && [ -f "$clone/skills/demo/SKILL.md" ] || fail 'removed a file or clone'
# A link replaced after the ownership check is moved back, never removed. A fake readlink
# replaces the link right after reading it and, with RACE=reoccupy, refills the freed name too.
mkdir -p "$work/race-bin"
real_readlink="$(command -v readlink)"
cat >"$work/race-bin/readlink" <<SCRIPT
#!/usr/bin/env bash
"$real_readlink" "\$@" && status=0 || status=\$?
case "\${!#}" in
  */.subyard-user-skills.*) [ "\$RACE" != reoccupy ] || printf 'later\\n' >"$skills/demo" ;;
  "$skills/demo") unlink -- "\${!#}"; printf 'raced\\n' >"\${!#}" ;;
esac
exit "\$status"
SCRIPT
chmod +x "$work/race-bin/readlink"
race() { HOME="$work/home" PATH="$work/race-bin:$PATH" RACE="$1" bash "$guest" apply 2>"$work/stderr"; }
others_unlinked() { for harness in "${harnesses[@]:1}"; do [ ! -L "$work/home/$harness/demo" ] || fail "kept $harness/demo"; done; }
run apply "$good"
race back
[ "$(cat "$skills/demo")" = raced ] || fail 'a replacement of our link was not moved back'
[ -z "$(find "$skills" -name '.subyard-user-skills.*')" ] || fail 'left a private unlink directory'
others_unlinked
rm -f -- "$skills/demo"
run apply "$good"
race reoccupy
[ "$(cat "$skills/demo")" = later ] || fail 'overwrote a re-created path'
kept="$(find "$skills" -path '*/.subyard-user-skills.*/link')"
[ -n "$kept" ] && [ "$(cat "$kept")" = raced ] || fail 'lost the replacement of our link'
grep -qF "warning: ~/.agents/skills/demo changed while it was unlinked; kept what replaced the link at $kept" "$work/stderr" \
  || fail 'missing warning for a re-created path'
others_unlinked
rm -f -- "$kept" "$skills/demo"
rmdir -- "${kept%/link}"
# With the store moved away, disable still removes our dangling links.
run apply "$good"
mv -T "$store" "$work/store-moved"
run apply
links_are ''
# A bracketed IPv6 SCP host is stripped whole; the existing clone is used as is.
mkdir -p "$store/owner/ipv6/skills/v6" && printf 'v6\n' >"$store/owner/ipv6/skills/v6/SKILL.md"
run apply 'git@[::1]:owner/ipv6.git'
[ "$(readlink "$skills/v6")" = "$store/owner/ipv6/skills/v6" ] || fail 'bracketed SCP host misparsed'
# GitHub sources rewritten to the GitHub broker transport clone; other helper transports stay refused.
repo owner/brokered via-broker
mkdir -p "$work/bin"
cat >"$work/bin/git-remote-subyard-github" <<'HELPER'
#!/bin/sh
# Fake broker: serve https://github.com/OWNER/REPO from the fixture repository $FAKE_GITHUB/OWNER/REPO.
while read -r command service; do
  case "$command" in
    capabilities) [ -z "$FAKE_HANG" ] || exec sleep 600; printf 'connect\n\n' ;;
    connect) printf '\n'; exec git "${service#git-}" "$FAKE_GITHUB/${2#*://*/}" ;;
    *) exit 1 ;;
  esac
done
HELPER
chmod +x "$work/bin/git-remote-subyard-github"
ln -s git-remote-subyard-github "$work/bin/git-remote-other"
printf '%s\n' '[protocol "subyard-github"]' 'allow = always' '[url "subyard-github::https://github.com/"]' \
  'insteadOf = https://github.com/' '[protocol "other"]' 'allow = always' '[url "other::https://other.example/"]' \
  'insteadOf = https://other.example/' >"$work/gitconfig"
brokered() { PATH="$work/bin:$PATH" GIT_CONFIG_GLOBAL="$work/gitconfig" FAKE_GITHUB="$work" run "$@"; }
brokered apply https://github.com/owner/brokered https://other.example/owner/more 2>"$work/stderr"
[ "$(readlink "$skills/via-broker")" = "$store/owner/brokered/skills/via-broker" ] || fail 'broker transport refused'
grep -q 'warning: could not clone owner/more;' "$work/stderr" || fail 'allowed an unlisted transport'
# Refresh fetches, follows the source's default branch, and fast-forwards only a clean clone on
# it; otherwise it keeps the clone and warns. Check and verify never run Git.
repo owner/upd first
upstream="$work/owner/upd" upd="file://$work/owner/upd" uclone="$store/owner/upd"
branch="$(git -C "$upstream" symbolic-ref --short HEAD)"
commit() { git -C "$1" -c user.name=t -c user.email=t@example.org commit -q "${@:2}"; }
publish() { mkdir -p "$upstream/skills/$1" && printf 'x\n' >"$upstream/skills/$1/SKILL.md" && git -C "$upstream" add -A && commit "$upstream" -m "$1"; }
head_of() { git -C "$1" rev-parse HEAD; }
mkdir -p "$work/nogit"
printf '#!/bin/sh\nprintf "%%s\\n" "$*" >>"%s/git-calls"\nexit 1\n' "$work" >"$work/nogit/git"
chmod +x "$work/nogit/git"
run apply "$upd"
publish second
before="$(head_of "$uclone")"
for mode in check verify; do
  [ -z "$(PATH="$work/nogit:$PATH" run "$mode" "$upd")" ] || fail "$mode: an upstream commit is drift"
done
[ ! -e "$work/git-calls" ] || fail "readiness ran Git: $(cat "$work/git-calls")"
run apply "$upd"
[ "$(head_of "$uclone")" = "$before" ] || fail 'apply updated the clone'
run refresh "$upd" 2>"$work/stderr"
[ "$(head_of "$uclone")" = "$(head_of "$upstream")" ] && [ ! -s "$work/stderr" ] || fail 'refresh did not fast-forward a clean clone'
[ "$(readlink "$skills/second")" = "$uclone/skills/second" ] || fail 'refresh did not link a new skill'
[ -z "$(run check "$upd")" ] || fail 'a refreshed clone reports drift'
# Behind after a manual fetch: readiness stays offline and ready, refresh fast-forwards.
publish third
git -C "$uclone" fetch -q origin
[ -z "$(run check "$upd")" ] || fail 'a fetched update is drift'
run refresh "$upd" 2>"$work/stderr"
[ "$(head_of "$uclone")" = "$(head_of "$upstream")" ] && [ ! -s "$work/stderr" ] || fail 'refresh missed a fetched update'
kept() { # <case> <expected reason>: refresh keeps the clone and warns
  before="$(head_of "$uclone")"
  run refresh "$upd" 2>"$work/stderr"
  [ "$(head_of "$uclone")" = "$before" ] || fail "$1: the clone was moved"
  grep -qxF "user-skills: warning: did not update owner/upd: $2" "$work/stderr" || fail "$1: missing warning: $(cat "$work/stderr")"
}
publish dirty
printf 'mine\n' >"$uclone/local-note"
kept dirty 'it has local changes; update it by hand'
[ "$(cat "$uclone/local-note")" = mine ] || fail 'dirty: lost a local change'
rm -f -- "$uclone/local-note"
git -C "$uclone" checkout -qb feature
kept branch "it is not on its default branch $branch; update it by hand"
git -C "$uclone" checkout -q "$branch"
commit "$uclone" --allow-empty -m local
kept diverged "its $branch has diverged from origin/$branch; update it by hand"
git -C "$uclone" reset -q --hard "origin/$branch"
commit "$uclone" --allow-empty -m ahead
before="$(head_of "$uclone")"
run refresh "$upd" 2>"$work/stderr"
[ ! -s "$work/stderr" ] && [ "$(head_of "$uclone")" = "$before" ] || fail 'local commits on top: warned or moved'
git -C "$uclone" reset -q --hard "origin/$branch"
# A renamed default branch of the source is followed; the clone on the old one is kept.
git -C "$upstream" branch -m "$branch" trunk
publish renamed
kept renamed 'it is not on its default branch trunk; update it by hand'
git -C "$upstream" branch -m trunk "$branch"
git -C "$uclone" remote set-head origin "$branch"
mv -T "$upstream" "$work/upd-away"
kept unreachable 'could not fetch it; fix Git access, then retry yard init'
[ "$(readlink "$skills/second")" = "$uclone/skills/second" ] || fail 'unreachable: lost links'
mv -T "$work/upd-away" "$upstream"
# Refresh never clones a missing source.
run refresh "$upd" "file://$work/owner/more" 2>"$work/stderr"
[ ! -e "$store/owner/more" ] && [ "$(head_of "$uclone")" = "$(head_of "$upstream")" ] || fail 'refresh cloned or skipped an update'
# Through the GitHub broker transport, and bounded when it hangs.
mkdir -p "$work/owner/brokered/skills/later" && printf 'x\n' >"$work/owner/brokered/skills/later/SKILL.md"
git -C "$work/owner/brokered" add -A && commit "$work/owner/brokered" -m later
brokered refresh https://github.com/owner/brokered 2>"$work/stderr"
[ "$(readlink "$skills/later")" = "$store/owner/brokered/skills/later" ] && [ ! -s "$work/stderr" ] || fail 'broker refresh did not update'
real_timeout="$(command -v timeout)"
mkdir -p "$work/fast-bin"
printf '#!/bin/sh\n# The same command under a 1-second limit.\nshift 3\nexec %s -k 1 1 "$@"\n' "$real_timeout" >"$work/fast-bin/timeout"
chmod +x "$work/fast-bin/timeout"
SECONDS=0
PATH="$work/fast-bin:$work/bin:$PATH" GIT_CONFIG_GLOBAL="$work/gitconfig" FAKE_GITHUB="$work" FAKE_HANG=1 \
  run refresh https://github.com/owner/brokered 2>"$work/stderr"
[ "$SECONDS" -lt 30 ] || fail "a hanging source took $SECONDS seconds"
grep -qxF 'user-skills: warning: did not update owner/brokered: could not fetch it; fix Git access, then retry yard init' "$work/stderr" \
  || fail "hanging source: missing warning: $(cat "$work/stderr")"
printf 'ok: user-skills guest hook\n'
