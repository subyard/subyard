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
mkdir -p "$work/home/.claude/skills" "$work/home/.config/opencode" "$work/outside" "$work/elsewhere"
ln -s "$work/outside" "$work/home/.config/opencode/skills" # a symlinked harness is used as given
printf 'mine\n' >"$work/home/.claude/skills/taken"
good="file://$work/owner/skills/.git" more="file://$work/owner/more" bad="file://$work/missing/other.git"
store="$work/home/.local/share/subyard-user-skills" clone="$work/home/.local/share/subyard-user-skills/owner/skills"
links_are() { # <expected readlink of demo, empty for none>
  for harness in "${harnesses[@]}"; do
    [ "$(readlink "$work/home/$harness/demo" || :)" = "$1" ] || fail "$harness demo link is not '$1'"
  done
}

[ "$(run check "$good" "$bad")" = work ] || fail 'check missed missing clones'
run apply "$good" "$bad" 2>"$work/stderr"
grep -q 'warning: could not clone missing/other; .*retry yard profile enable user-skills or yard init' "$work/stderr" || fail 'missing warning'
links_are "$clone/skills/demo"
[ "$(readlink "$work/outside/demo")" = "$clone/skills/demo" ] || fail 'symlinked harness not followed'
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
run apply 'git@[::1]:owner/ipv6.git' 2>"$work/stderr"
[ "$(readlink "$skills/v6")" = "$store/owner/ipv6/skills/v6" ] || fail 'bracketed SCP host misparsed'
grep -qF 'warning: did not update owner/ipv6: it is not a Git clone with a default branch' "$work/stderr" || fail 'missing not-a-clone warning'
# GitHub sources rewritten to the GitHub broker transport clone; other helper transports stay refused.
repo owner/brokered via-broker
mkdir -p "$work/bin"
cat >"$work/bin/git-remote-subyard-github" <<'HELPER'
#!/bin/sh
# Fake broker: serve https://github.com/OWNER/REPO from the fixture repository $FAKE_GITHUB/OWNER/REPO.
while read -r command service; do
  case "$command" in
    capabilities) printf 'connect\n\n' ;;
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
# An existing clone is fast-forwarded only when clean and on its default branch; otherwise it
# is left as is with a warning. Check is read-only and reports only an update apply can make.
repo owner/upd first
upstream="$work/owner/upd" upd="file://$work/owner/upd" uclone="$store/owner/upd"
branch="$(git -C "$upstream" symbolic-ref --short HEAD)"
publish() { mkdir -p "$upstream/skills/$1" && printf 'x\n' >"$upstream/skills/$1/SKILL.md" \
  && git -C "$upstream" add -A && git -C "$upstream" -c user.name=t -c user.email=t@example.org commit -qm "$1"; }
head_of() { git -C "$1" rev-parse HEAD; }
run apply "$upd"
publish second
before="$(head_of "$uclone")" tracked="$(git -C "$uclone" rev-parse "origin/$branch")"
[ "$(run check "$upd")" = work ] && [ -z "$(run verify "$upd")" ] || fail 'check missed a pending update'
[ "$(head_of "$uclone")" = "$before" ] && [ "$(git -C "$uclone" rev-parse "origin/$branch")" = "$tracked" ] || fail 'check changed the clone'
run apply "$upd" 2>"$work/stderr"
[ "$(head_of "$uclone")" = "$(head_of "$upstream")" ] && [ ! -s "$work/stderr" ] || fail 'clean clone not fast-forwarded'
[ "$(readlink "$skills/second")" = "$uclone/skills/second" ] || fail 'a new skill was not linked after the update'
[ -z "$(run check "$upd")" ] || fail 'an updated clone reports drift'
blocked() { # <case> <expected warning>: apply keeps the clone and warns; check is then converged
  publish "$1"
  before="$(head_of "$uclone")"
  [ "$(run check "$upd")" = work ] || fail "$1: check missed the upstream change"
  run apply "$upd" 2>"$work/stderr"
  [ "$(head_of "$uclone")" = "$before" ] || fail "$1: the clone was moved"
  grep -qF "user-skills: warning: did not update owner/upd: $2; update it by hand" "$work/stderr" || fail "$1: missing warning"
  [ -z "$(run check "$upd")" ] || fail "$1: a blocked update stays drift"
}
printf 'mine\n' >"$uclone/local-note"
blocked dirty 'it has local changes'
[ "$(cat "$uclone/local-note")" = mine ] || fail 'dirty: lost a local change'
rm -f -- "$uclone/local-note"
git -C "$uclone" merge -q --ff-only "origin/$branch"
git -C "$uclone" checkout -qb feature
blocked branch "it is not on its default branch $branch"
[ "$(git -C "$uclone" symbolic-ref --short HEAD)" = feature ] || fail 'branch: switched the branch'
git -C "$uclone" checkout -q "$branch" && git -C "$uclone" merge -q --ff-only "origin/$branch"
git -C "$uclone" -c user.name=t -c user.email=t@example.org commit -q --allow-empty -m local
blocked diverged "its $branch has diverged from origin/$branch"
git -C "$uclone" reset -q --hard "origin/$branch"
# Local commits on top of the current upstream are not drift.
git -C "$uclone" -c user.name=t -c user.email=t@example.org commit -q --allow-empty -m ahead
before="$(head_of "$uclone")"
run apply "$upd" 2>"$work/stderr"
[ ! -s "$work/stderr" ] && [ "$(head_of "$uclone")" = "$before" ] || fail 'local commits on top: warned or moved'
[ -z "$(run check "$upd")" ] || fail 'local commits on top report drift'
git -C "$uclone" reset -q --hard "origin/$branch"
# An unreachable source is converged for check; apply warns and completes.
mv -T "$upstream" "$work/upd-away"
[ -z "$(run check "$upd")" ] || fail 'unreachable: check reported drift'
run apply "$upd" 2>"$work/stderr"
grep -qF 'user-skills: warning: did not update owner/upd: could not fetch it; fix Git access, then retry yard init' "$work/stderr" \
  || fail 'unreachable: missing warning'
[ "$(readlink "$skills/second")" = "$uclone/skills/second" ] || fail 'unreachable: lost links'
mv -T "$work/upd-away" "$upstream"
printf 'ok: user-skills guest hook\n'
