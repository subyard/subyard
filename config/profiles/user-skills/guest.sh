#!/usr/bin/env bash
# As the yard developer: clone, update, link and unlink user skills and agents. Rules: docs/user-skills.md.
# Usage: bash -c "$(<guest.sh)" guest.sh check|verify|apply|refresh [URL...] <SKILL.md; check and verify
# print "work" for drift. Refresh updates existing clones, then links as apply does; it never clones.
# Apply and refresh install this script for the agents of the yard: guest.sh list | disable NAME | enable NAME.
set -euo pipefail
refuse() { printf 'user-skills: %s\n' "$1" >&2; exit 1; }
mode="${1:-}"
switch=0
case "$mode:$#" in
  list:1|disable:2|enable:2) switch=1; wanted="${2:-}"; set -- ;;
  check:*|verify:*|apply:*|refresh:*) shift; skill_text="$(cat)" ;;
  *) refuse 'usage: guest.sh list | disable NAME | enable NAME' ;;
esac
cd "$HOME"
store="$HOME/.local/share/subyard-user-skills"
harnesses=(.agents/skills .claude/skills .config/opencode/skills .pi/agent/skills .hermes/skills .claude/agents)
segment='[A-Za-z0-9][A-Za-z0-9._-]*'
own=subyard.local/user-skills # the installed command and its skill, laid out like a clone
sources="$store/$own/sources" # configured names, for the command
choice="$HOME/.config/subyard-user-skills/disabled"
work=0
seen=("$own")
names=() # configured, not skipped
link_text() { # <link>: the exact text; command substitution would strip trailing newlines
  local text
  text="$(readlink -- "$1"; printf x)"
  text="${text%x}"
  printf '%s' "${text%$'\n'}"
}
unlink_ours() { # <link> <text> <relative>: remove the link only if it is still ours when it is moved aside
  local aside moved text
  aside="$(mktemp -d "${1%/*}/.subyard-user-skills.XXXXXX")"
  moved="$aside/link"
  if mv -T -- "$1" "$moved" 2>/dev/null; then
    text="$(link_text "$moved" 2>/dev/null; printf x)"
    if [ -L "$moved" ] && [ "${text%x}" = "$2" ]; then
      unlink -- "$moved"
    else
      mv -nT -- "$moved" "$1" 2>/dev/null || :
      if [ -e "$moved" ] || [ -L "$moved" ]; then
        printf 'user-skills: warning: ~/%s changed while it was unlinked; kept what replaced the link at %s\n' "$3" "$moved" >&2
        return
      fi
    fi
  fi
  rmdir -- "$aside"
}
skipped() {
  case "$mode" in check) work=1 ;; apply) printf 'user-skills: warning: %s\n' "$1" >&2 ;; esac
}
writes=1
case "$mode" in check|verify) writes=0 ;; esac
disabled=()
disabled() { # <skill>
  local other
  for other in "${disabled[@]}"; do [ "$other" != "$1" ] || return 0; done
  return 1
}
put() { # <path> <text>: replace a differing file atomically
  local temporary
  if printf '%s\n' "$2" | cmp -s - "$1"; then return; fi
  if [ "$writes" = 0 ]; then work=1; return; fi
  mkdir -p "${1%/*}"
  temporary="$(mktemp "${1%/*}/.tmp-XXXXXX")"
  printf '%s\n' "$2" >"$temporary"
  mv -fT -- "$temporary" "$1"
}
available() { # the skills that can be switched
  local name manifest entry
  for name in "${names[@]}"; do
    for manifest in "$store/$name/skills"/*/SKILL.md; do
      entry="${manifest%/SKILL.md}"
      entry="${entry##*/}"
      case "$entry" in subyard-*|*$'\n'*) continue ;; esac
      [ ! -f "$manifest" ] || printf '%s\n' "$entry"
    done
  done | LC_ALL=C sort -u
}
switch_skill() { # record the choice for $wanted
  local file temporary status=0 state=enable
  if disabled "$wanted"; then state=disable; fi
  if [ "$mode" = "$state" ]; then
    printf '%s is already %sd\n' "$wanted" "$mode"
    return
  fi
  mkdir -p "${choice%/*}"
  file="$(readlink -f -- "$choice")" # keep a symlinked file a symlink
  temporary="$(mktemp "${file%/*}/.tmp-XXXXXX")"
  if [ -e "$file" ]; then LC_ALL=C grep -avxF -e "$wanted" -- "$file" >"$temporary" || status=$?; fi
  if [ "$status" -gt 1 ]; then rm -f -- "$temporary"; refuse "cannot read $choice"; fi
  if [ "$mode" = disable ]; then printf '%s\n' "$wanted" >>"$temporary"; fi
  mv -fT -- "$temporary" "$file"
  mapfile -t disabled <"$file"
  printf '%sd %s; new agent sessions see the change\n' "$mode" "$wanted"
}
update_clone() { # <clone> <name>: fetch, then fast-forward a clean clone on its default branch; else warn
  local git=(env GIT_CEILING_DIRECTORIES="${1%/*}" GIT_OPTIONAL_LOCKS=0 GIT_TERMINAL_PROMPT=0
    GIT_ALLOW_PROTOCOL=https:ssh:file:subyard-github git -C "$1")
  local branch remote current changes reason
  if [ ! -e "$1/.git" ]; then
    reason='it is not a Git clone'
  elif ! timeout -k 10 60 "${git[@]}" fetch -q origin </dev/null >/dev/null 2>&1 \
    || ! timeout -k 10 60 "${git[@]}" remote set-head origin -a </dev/null >/dev/null 2>&1; then
    reason='could not fetch it; fix Git access, then retry yard init'
  elif ! branch="$("${git[@]}" symbolic-ref -q refs/remotes/origin/HEAD 2>/dev/null)" \
    || ! remote="$("${git[@]}" rev-parse -q --verify "$branch^{commit}" 2>/dev/null)"; then
    reason='its source has no default branch'
  elif "${git[@]}" merge-base --is-ancestor "$remote" HEAD 2>/dev/null; then
    return 0 # current, or local commits on top of it
  else
    branch="${branch#refs/remotes/origin/}"
    current="$("${git[@]}" symbolic-ref -q HEAD 2>/dev/null)" || current=''
    if [ "$current" != "refs/heads/$branch" ]; then
      reason="it is not on its default branch $branch"
    elif ! changes="$("${git[@]}" status --porcelain 2>/dev/null)" || [ -n "$changes" ]; then
      reason='it has local changes'
    elif ! "${git[@]}" merge-base --is-ancestor HEAD "$remote" 2>/dev/null; then
      reason="its $branch has diverged from origin/$branch"
    elif "${git[@]}" merge -q --ff-only "$remote" </dev/null >/dev/null 2>&1; then
      return 0
    else
      reason='the fast-forward failed'
    fi
    reason="$reason; update it by hand"
  fi
  printf 'user-skills: warning: did not update %s: %s\n' "$2" "$reason" >&2
}
# Pass 1: parse and clone every source, giving the configured, non-skipped names.
position=0
for url in "$@"; do
  position=$((position + 1))
  # Query and fragment go first, then the authority (with userinfo) or the SCP host.
  path="${url%%[?#]*}"
  case "$path" in
    *://*) path="${path#*://}"; case "$path" in */*) path="${path#*/}" ;; *) path="" ;; esac ;;
    \[*\]:*|*@\[*\]:*) path="${path#*\]:}" ;; # bracketed SCP host, such as git@[::1]:owner/repo
    *) path="${path#*:}" ;;
  esac
  path="${path%/}"
  path="${path%.git}"
  path="${path%/}"
  path="${path#/}"
  name="${path#"${path%/*/*}/"}"
  if ! [[ "$name" =~ ^$segment/$segment$ ]]; then
    skipped "skipped source $position: its path has no valid owner/repo; fix USER_SKILL_SOURCES"
    continue
  fi
  duplicate=0
  for other in "${seen[@]}"; do [ "$other" != "$name" ] || duplicate=1; done
  if [ "$duplicate" = 1 ]; then
    skipped "skipped source $position: $name duplicates an earlier source; fix USER_SKILL_SOURCES"
    continue
  fi
  seen+=("$name")
  clone="$store/$name"
  if [ -z "$(ls -A "$clone" 2>/dev/null)" ]; then
    # Verify accepts a source that apply could not clone; check reports it for retry.
    case "$mode" in check) work=1; continue ;; verify|refresh) continue ;; esac
    mkdir -p "${clone%/*}"
    temporary="$(mktemp -d "${clone%/*}/.tmp-${clone##*/}.XXXXXX")"
    if GIT_TERMINAL_PROMPT=0 GIT_ALLOW_PROTOCOL=https:ssh:file:subyard-github timeout -k 10 60 \
      git clone -q -- "$url" "$temporary" </dev/null >/dev/null 2>&1; then
      mv -T "$temporary" "$clone" # replaces only an empty directory
    else
      rmdir "$temporary" 2>/dev/null || :
      skipped "could not clone $name; fix Git access or USER_SKILL_SOURCES, then retry yard profile enable user-skills or yard init"
      continue
    fi
  elif [ "$mode" = refresh ]; then
    update_clone "$clone" "$name"
  fi
  names+=("$name")
done
# One writer at a time from here on: init and the command read the choice and link under one lock.
if [ "$writes" = 1 ]; then
  [ "$#" = 0 ] || mkdir -p "$store"
  if [ -d "$store" ]; then
    exec {lock}<"$store"
    flock -w 60 "$lock" || refuse 'another run is still linking; retry'
  fi
fi
if [ -f "$choice" ] && [ -r "$choice" ]; then
  mapfile -t disabled <"$choice"
elif [ -e "$choice" ] || [ -L "$choice" ]; then
  [ "$switch" = 0 ] || refuse "cannot read $choice; repair or remove it"
  [ "$writes" = 0 ] || printf 'user-skills: warning: cannot read %s; every skill is on\n' "$choice" >&2
fi
if [ "$switch" = 1 ]; then
  [ -f "$sources" ] || refuse 'no skill sources are configured in this yard'
  while IFS= read -r name; do
    if [[ "$name" =~ ^$segment/$segment$ ]]; then names+=("$name"); fi
  done <"$sources"
  skills="$(available)"
  if [ "$mode" = list ]; then
    while IFS= read -r skill; do
      [ -n "$skill" ] || continue
      if disabled "$skill"; then printf 'off %s\n' "$skill"; else printf 'on  %s\n' "$skill"; fi
    done <<<"$skills"
    exit 0
  fi
  [[ -n "$wanted" && "$wanted" != *$'\n'* && $'\n'"$skills"$'\n' = *$'\n'"$wanted"$'\n'* ]] \
    || refuse "no skill named '$wanted' can be switched; see: guest.sh list"
  switch_skill
  names+=("$own")
elif [ "$#" -gt 0 ]; then
  put "$store/$own/guest.sh" "$BASH_EXECUTION_STRING"
  put "$store/$own/skills/subyard-user-skills/SKILL.md" "$skill_text"
  put "$sources" "$(printf '%s\n' "${seen[@]:1}")"
  names+=("$own")
elif [ -e "$sources" ]; then
  if [ "$writes" = 1 ]; then rm -f -- "$sources"; else work=1; fi
fi
# Reconcile each harness: remove stale links before filling free paths.
# Skip symlinked directories, including ancestors of the harness below HOME.
for harness in "${harnesses[@]}"; do
  directory="$HOME/$harness"
  ancestor="$directory"
  while [ "$ancestor" != "$HOME" ] && [ ! -L "$ancestor" ]; do
    ancestor="${ancestor%/*}"
  done
  [ "$ancestor" = "$HOME" ] || continue

  case "$harness" in
    .claude/agents) kind=agents; pattern=.md; marker='' ;;
    *) kind=skills; pattern=/SKILL.md; marker=/SKILL.md ;;
  esac
  for link in "$directory"/*; do
    [ -L "$link" ] || continue
    entry="${link##*/}"
    if [ "$kind" = agents ] && [[ "$entry" != *.md ]]; then continue; fi
    # Compare exact link text, including trailing newlines.
    target="$(link_text "$link"; printf x)"
    target="${target%x}"
    name="${target#"$store/"}"
    name="${name%"/$kind/$entry"}"
    [ "$target" = "$store/$name/$kind/$entry" ] && [[ "$name" =~ ^$segment/$segment$ ]] || continue
    keep=0
    for other in "${names[@]}"; do [ "$other" != "$name" ] || keep=1; done
    if [ "$kind" = skills ] && [ "$name" != "$own" ] && disabled "$entry"; then keep=0; fi
    if [ "$keep" = 1 ]; then
      if [ "$kind" = skills ] && [ -e "$target$marker" ]; then continue; fi
      if [ "$kind" = agents ] && [ -f "$target" ]; then continue; fi
    fi
    if [ "$writes" = 1 ]; then unlink_ours "$link" "$target" "$harness/$entry"; else work=1; fi
  done

  for name in "${names[@]}"; do
    for manifest in "$store/$name/$kind"/*"$pattern"; do
      [ -f "$manifest" ] || continue
      target="${manifest%"$marker"}"
      entry="${target##*/}"
      if [ "$kind" = skills ] && [ "$name" != "$own" ]; then
        if [[ "$entry" = subyard-* ]] || disabled "$entry"; then continue; fi # shipped names, switched off
      fi
      link="$directory/$entry"
      if [ -e "$link" ] || [ -L "$link" ]; then continue; fi # never replace an existing entry
      if [ "$writes" = 1 ]; then
        mkdir -p "$directory"
        ln -sT -- "$target" "$link"
      else
        work=1
      fi
    done
  done
done
if [ "$work" = 1 ]; then printf 'work\n'; fi
