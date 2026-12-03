#!/usr/bin/env bash
# Candidate and current-worktree two-host configuration sync acceptance.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
MODE="${1:-}"
PEER="${2:-}"
STATE="/var/lib/subyard-config-sync-e2e"
REMOTE_ROOT="/srv/subyard-config-sync-e2e"
VERSION="1.0.0-config-sync.e2e"

if [ "$(id -u)" -ne 0 ]; then
  exec sudo -n env HOME=/root USER=root LOGNAME=root PATH="$PATH" "$0" "$@"
fi
export GIT_CONFIG_COUNT=1
export GIT_CONFIG_KEY_0=safe.directory
export GIT_CONFIG_VALUE_0="$ROOT"

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

reset_owned_directory() {
  local path="$1" marker
  marker="$path/.subyard-config-sync-e2e"
  if [ -e "$path" ]; then
    [ -f "$marker" ] || fail "refusing to reset unmarked path $path"
    rm -rf -- "$path"
  fi
  install -d -m 0700 "$path"
  : >"$marker"
  chmod 0600 "$marker"
}

install_candidate_release() {
  local name="$1" root release yard
  root="$STATE/$name"
  release="${2:-$ROOT/.build/config-sync-release}"
  yard="$root/bin/yard"
  install -d -m 0700 "$root" "$root/home" "$root/config" "$root/data" "$root/bin"
  if [ "$#" = 1 ]; then
    "$ROOT/dev/package-engine.sh" \
      --output-dir "$release" --version "$VERSION" >/dev/null
  fi
  HOME="$root/home" \
    SUBYARD_HOME="$root/data" \
    SUBYARD_CONFIG_HOME="$root/config" \
    YARD_BIN_DIR="$root/bin" \
    YARD_SHELL_RC="$root/home/.bashrc" \
    YARD_LOGIN_RC="$root/home/.profile" \
    YARD_RELEASE_BASE_URL="file://$release" \
    YARD_RELEASE_VERSION="$VERSION" \
    "$release/subyard-install.sh" --yes >/dev/null
  [ "$("$yard" version)" = "yard $VERSION" ] \
    || fail "$name did not activate the installed candidate release"
  case "$(readlink -f "$yard")" in
    "$root/data/runtime/releases/$VERSION-"*/bin/yard) ;;
    *) fail "$name yard command does not resolve to the installed immutable release" ;;
  esac
  printf 'installed: %s -> %s\n' "$("$yard" version)" "$(readlink -f "$yard")"
}

wait_remote() {
  local url="$1" attempt
  for ((attempt = 0; attempt < 30; attempt++)); do
    if git ls-remote "$url" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  fail "Git remote did not become reachable: $url"
}

# Current-worktree acceptance is confined to broker-allocated disposable guests.
SSH_SERVICE=subyard-config-sync-ssh-e2e.service
REMOTE="ssh://root@sync-private$REMOTE_ROOT/remote.git"

acceptance_scope() {
  case "${SUBYARD_E2E_VM:-}" in 1|2) ;; *) fail "current-worktree acceptance requires an allocated VM" ;; esac
  [ -n "${SUBYARD_E2E_RUN_ID:-}" ] || fail "current-worktree acceptance requires lease attribution"
  [ -f "$STATE/.subyard-config-sync-e2e" ] \
    && [ "$(cat "$STATE/.subyard-config-sync-e2e")" = "$SUBYARD_E2E_RUN_ID" ] \
    || fail "acceptance fixture marker does not match this lease"
}

acceptance_host() {
  acceptance_scope
  name="$PEER"
  case "$name" in host-a|host-b) ;; *) fail "acceptance phase requires host-a or host-b" ;; esac
  root="$STATE/$name"
  export HOME="$root/home" SUBYARD_OPERATOR_HOME="$root/home"
  export SUBYARD_CONFIG_HOME="$root/config" SUBYARD_HOME="$root/data"
  export SUBYARD_NO_AUDIT=1 GIT_TERMINAL_PROMPT=0
  unset SUBYARD_HOST_ID SUBYARD_REPOSITORY_ROOT
  export GIT_AUTHOR_NAME='Subyard E2E' GIT_AUTHOR_EMAIL=subyard-e2e@invalid
  export GIT_COMMITTER_NAME="$GIT_AUTHOR_NAME" GIT_COMMITTER_EMAIL="$GIT_AUTHOR_EMAIL"
  export GIT_SSH_COMMAND="ssh -F $root/ssh-config"
  # Empty SSH clones use the client default before a remote branch exists.
  export GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_1=init.defaultBranch GIT_CONFIG_VALUE_1=main
  yard="$root/bin/yard"
  checkout="$root/checkout"
}

acceptance_package() {
  case "${SUBYARD_E2E_VM:-}" in 1) ;; *) fail "package once on allocated VM 1" ;; esac
  [ -n "${SUBYARD_E2E_RUN_ID:-}" ] || fail "lease attribution is required"
  local release="$ROOT/.build/config-sync-release"
  [ ! -e "$release" ] || fail "refusing to reuse runtime assets"
  if [ -e "$ROOT/.subyard-acceptance/candidate.json" ]; then
    # shellcheck source=tests/helpers/release-candidate.sh
    . "$ROOT/tests/helpers/release-candidate.sh"
    release_candidate_prepare "$ROOT" >/dev/null
    install -d -m 0700 "$release"
    cp -a "$ROOT/.subyard-acceptance/release/." "$release/"
  else
    "$ROOT/dev/package-engine.sh" --output-dir "$release" --version "$VERSION" --arch amd64 >/dev/null
  fi
}

acceptance_install() {
  local release="$ROOT/.build/config-sync-release" runtime bundle digest
  local -a bundles=("$release"/subyard-*-linux-amd64.tar.gz)
  [ "${#bundles[@]}" = 1 ] && [ -f "${bundles[0]}" ] || fail "expected one native runtime artifact"
  bundle="${bundles[0]}"
  VERSION="$(jq -er '.version | select(type == "string" and length > 0)' "$bundle.manifest.json")"
  unset YARD_RELEASE_BASE_URL YARD_RELEASE_REPOSITORY YARD_RELEASE_TAG YARD_RUNTIME_ROOT YARD_RELEASE_CACHE
  install_candidate_release "$name" "$release"
  digest="$(sha256sum "$bundle" | cut -d' ' -f1)"
  [ "$(cut -d' ' -f1 "$bundle.sha256")" = "$digest" ] || fail "candidate bundle checksum mismatch"
  jq -e --arg version "$VERSION" --arg digest "$digest" \
    '.version == $version and .sha256 == $digest and
     .canonicalRepository == "github.com/Subyard/Subyard" and
     (.sourceRevision | type == "string" and length > 0)' "$bundle.provenance.json" >/dev/null \
    || fail "candidate bundle provenance mismatch"
  runtime="$(readlink -f "$yard")"
  [ "$runtime" = "$SUBYARD_HOME/runtime/releases/$VERSION-${digest:0:12}/bin/yard" ] \
    || fail "candidate launcher is outside the verified immutable runtime"
  (cd "${runtime%/bin/yard}" && sha256sum -c runtime-files.sha256 >/dev/null) \
    || fail "installed immutable runtime checksum mismatch"
  printf '%s %s %s\n' "$VERSION" "$digest" \
    "$(jq -r '.sourceRevision' "$bundle.provenance.json")" >"$STATE/release-identity"
  chmod 0600 "$STATE/release-identity"
  printf 'ok: %s installed checksum-verified current-worktree runtime %s\n' "$name" "$VERSION"
}

acceptance_server() {
  acceptance_scope
  [ ! -e "$REMOTE_ROOT" ] || fail "refusing to reuse an existing private remote"
  [ ! -e "/run/systemd/system/$SSH_SERVICE" ] || fail "private SSH service already exists"
  install -d -m 0700 "$REMOTE_ROOT"
  printf '%s\n' "$SUBYARD_E2E_RUN_ID" >"$REMOTE_ROOT/.subyard-config-sync-e2e"
  chmod 0600 "$REMOTE_ROOT/.subyard-config-sync-e2e"
  git init --bare -q "$REMOTE_ROOT/remote.git"
  git --git-dir="$REMOTE_ROOT/remote.git" symbolic-ref HEAD refs/heads/main
  ssh-keygen -q -t ed25519 -N '' -f "$REMOTE_ROOT/server-key"
  cat >"$REMOTE_ROOT/git-only" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
case "${SSH_ORIGINAL_COMMAND:-}" in
  "git-upload-pack '/srv/subyard-config-sync-e2e/remote.git'") exec git-upload-pack /srv/subyard-config-sync-e2e/remote.git ;;
  "git-receive-pack '/srv/subyard-config-sync-e2e/remote.git'") exec git-receive-pack /srv/subyard-config-sync-e2e/remote.git ;;
  *) exit 126 ;;
esac
SH
  chmod 0700 "$REMOTE_ROOT/git-only"
  for host in host-a host-b; do
    printf 'restrict,command="%s/git-only" %s\n' "$REMOTE_ROOT" "$(cat "$STATE/$host.pub")"
  done >"$REMOTE_ROOT/authorized_keys"
  chmod 0600 "$REMOTE_ROOT/authorized_keys"
  cat >"$REMOTE_ROOT/sshd-config" <<EOF
Port 19422
ListenAddress 0.0.0.0
HostKey $REMOTE_ROOT/server-key
AuthorizedKeysFile $REMOTE_ROOT/authorized_keys
StrictModes yes
PubkeyAuthentication yes
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin prohibit-password
AllowUsers root
AllowTcpForwarding no
AllowAgentForwarding no
X11Forwarding no
PermitTTY no
UsePAM yes
UseDNS no
LogLevel ERROR
EOF
  chmod 0600 "$REMOTE_ROOT/sshd-config"
  install -d -m 0755 /run/sshd
  /usr/sbin/sshd -t -f "$REMOTE_ROOT/sshd-config"
  cat >"/run/systemd/system/$SSH_SERVICE" <<EOF
# subyard-config-sync-e2e $SUBYARD_E2E_RUN_ID
[Unit]
Description=Disposable authenticated configuration Git remote
[Service]
ExecStart=/usr/sbin/sshd -D -e -f $REMOTE_ROOT/sshd-config
EOF
  chmod 0644 "/run/systemd/system/$SSH_SERVICE"
  systemctl daemon-reload
  systemctl start "$SSH_SERVICE"
}

acceptance_status_failure() {
  local output="$1" reason="$2"
  # Only public status fields: no config values, credential files or raw diagnostics.
  awk '/^  (owner-host|remote|branch|upstream|head|fetch|fetched-upstream|worktree|relation|recovery|applied-commit|generation|live):/ {
    printf "%.200s\n", $0
    if (++count == 14) exit
  }' <<<"$output" >&2
  fail "$reason"
}

acceptance_status() {
  local expected="$1" output head generation manifest upstream upstream_ref
  output="$("$yard" config sync status)" || acceptance_status_failure "$output" "$name did not converge"
  head="$(git -C "$checkout" rev-parse HEAD)"
  upstream_ref="$(git -C "$checkout" rev-parse --symbolic-full-name '@{upstream}')" \
    || acceptance_status_failure "$output" "$name has no exact Git upstream"
  [ "$upstream_ref" = refs/remotes/origin/main ] \
    || acceptance_status_failure "$output" "$name upstream is not the expected origin/main ref"
  # Match the CLI's Git presentation while binding the full ref above.
  upstream="$(git -C "$checkout" rev-parse --abbrev-ref --symbolic-full-name '@{upstream}')"
  for line in "owner-host: $name" "remote: $REMOTE" 'branch: main' "upstream: $upstream" \
    "head: $head" "fetched-upstream: $head" "applied-commit: $head" \
    'worktree: clean (staged=0 unstaged=0 untracked=0 conflicts=0)' \
    'relation: up-to-date' 'recovery: none' 'live: converged'; do
    grep -Fxq "  $line" <<<"$output" || acceptance_status_failure "$output" "$name missing status assertion: $line"
  done
  generation="$(awk '/^  generation:/ {print $2}' <<<"$output")"
  [[ "$generation" =~ ^[1-9][0-9]*$ ]] || acceptance_status_failure "$output" "$name has no applied generation"
  manifest="$SUBYARD_CONFIG_HOME/.sync/manifest.json"
  jq -e --arg host "$name" --arg head "$head" --argjson generation "$generation" \
    '.hostId == $host and .sourceCommit == $head and .generation == $generation' \
    "$manifest" >/dev/null || acceptance_status_failure "$output" "$name applied manifest differs from status"
  [ "$(cat "$SUBYARD_CONFIG_HOME/host-id")" = "$name" ] \
    && [ "$(stat -c %a "$SUBYARD_CONFIG_HOME/host-id")" = 600 ] \
    || fail "$name did not retain its protected HostID"
  "$yard" config show YARD_IMAGE >"$root/show.out"
  grep -Fq "effective: $expected" "$root/show.out" || fail "$name effective value differs"
  grep -Fq "$SUBYARD_CONFIG_HOME/.sync/settings/overrides/shared/config.env" "$root/show.out" \
    || fail "$name effective value is not persisted in the Git cache"
  grep -Eq "^YARD_IMAGE=['\"]?${expected}['\"]?$" \
    "$SUBYARD_CONFIG_HOME/.sync/settings/overrides/shared/config.env" \
    || fail "$name live persisted settings differ"
  printf '%s\n' "$generation" >"$root/generation"
  printf 'ok: %s commit=%s generation=%s clean/up-to-date/live-converged\n' "$name" "$head" "$generation"
}

acceptance_snapshot() {
  local target="$1"
  (cd "$SUBYARD_CONFIG_HOME" && find . -type f -print0 | sort -z | xargs -0 sha256sum) >"$target.live"
  (cd "$SUBYARD_CONFIG_HOME" && find . -printf '%P %y %m\n' | sort) >>"$target.live"
  git ls-remote "$REMOTE" | sort >"$target.remote"
  git --git-dir="$REMOTE_ROOT/remote.git" for-each-ref --format='%(refname) %(objectname)' | sort >>"$target.remote"
  git -C "$checkout" rev-parse HEAD >"$target.head"
  git -C "$checkout" status --porcelain=v1 --untracked-files=all >"$target.worktree"
  sha256sum "$checkout/shared/config.env" >>"$target.worktree"
  sha256sum "$checkout/.git/index" >"$target.index"
}

acceptance_blocked() {
  local label="$1" diagnostic="$2" operation
  acceptance_snapshot "$root/before"
  for operation in push pull set; do
    case "$operation" in
      push) args=(config sync push --apply --yes) ;;
      pull) args=(config sync pull --apply --yes) ;;
      set) args=(config set YARD_IMAGE images:alpine/3.22 --scope shared --git --yes) ;;
    esac
    if "$yard" "${args[@]}" >"$root/blocked.out" 2>&1; then
      fail "$label $operation unexpectedly succeeded"
    fi
    grep -Fiq "$diagnostic" "$root/blocked.out" || fail "$label $operation failed for the wrong reason"
    acceptance_snapshot "$root/after"
    for part in live remote head worktree index; do
      cmp -s "$root/before.$part" "$root/after.$part" || fail "$label $operation changed $part"
    done
  done
  printf 'ok: %s push/pull/typed-set fail closed without live, refs or checkout mutation\n' "$label"
}

acceptance_fail_closed() {
  local saved remote_commit branch
  saved="$(git -C "$checkout" rev-parse HEAD)"
  branch="$(git -C "$checkout" symbolic-ref HEAD)"
  printf '\n# dirty fixture\n' >>"$checkout/shared/config.env"
  if "$yard" config sync status --offline >"$root/blocked.status"; then fail "dirty status succeeded"; fi
  grep -Fq 'worktree: dirty' "$root/blocked.status" || fail "missing dirty status"
  acceptance_blocked dirty dirty
  git -C "$checkout" restore -- shared/config.env

  # Fixture-only Git commits intentionally put the same line in conflict.
  git clone -q "$REMOTE" "$STATE/divergence-candidate"
  printf '\n# remote conflict fixture\n' >>"$STATE/divergence-candidate/shared/config.env"
  git -C "$STATE/divergence-candidate" add shared/config.env
  git -C "$STATE/divergence-candidate" commit -q -m 'Create isolated remote conflict fixture'
  git -C "$STATE/divergence-candidate" push -q origin main
  remote_commit="$(git -C "$STATE/divergence-candidate" rev-parse HEAD)"
  printf '\n# local conflict fixture\n' >>"$checkout/shared/config.env"
  git -C "$checkout" add shared/config.env
  git -C "$checkout" commit -q -m 'Create isolated local conflict fixture'
  if "$yard" config sync status >"$root/blocked.status"; then fail "diverged status succeeded"; fi
  grep -Fq 'relation: diverged 1/1' "$root/blocked.status" || fail "missing diverged status"
  acceptance_blocked diverged diverged
  git -C "$checkout" fetch -q origin
  if git -C "$checkout" merge --no-edit origin/main >"$root/merge.out" 2>&1; then fail "fixture merge did not conflict"; fi
  [ -n "$(git -C "$checkout" ls-files -u)" ] || fail "fixture did not create index conflicts"
  if "$yard" config sync status --offline >"$root/blocked.status"; then fail "conflict status succeeded"; fi
  grep -Eq 'conflicts=[1-9][0-9]*' "$root/blocked.status" || fail "missing conflict status"
  acceptance_blocked conflict conflicted
  git -C "$checkout" merge --abort
  git --git-dir="$REMOTE_ROOT/remote.git" update-ref "$branch" "$saved" "$remote_commit"
  git -C "$checkout" reset --hard -q "$saved"
  git -C "$checkout" fetch -q origin
  "$yard" config sync pull --apply --yes >/dev/null
  acceptance_status images:debian/13
}

# The yard's Git-managed DEV_UID and its host-local SSH port follow every rename.
rename_effective_port() { # yard
  "$yard" -Y "$1" config show DEV_UID >"$root/rename-show.out" 2>&1 \
    && grep -Fq 'effective: 2234' "$root/rename-show.out" \
    || { cat "$root/rename-show.out" >&2; fail "yard $1 lost its source-managed settings"; }
  "$yard" -Y "$1" config show SSH_PORT >"$root/rename-show.out" 2>&1 \
    && grep -Fq 'effective: 3330' "$root/rename-show.out" \
    || { cat "$root/rename-show.out" >&2; fail "yard $1 lost its host-local SSH port"; }
}

# A yard with Git-managed settings in this host's subtree is renamed with one source commit; a
# rename whose source moves on after its commit point leaves the source alone, and config sync
# refuses until the operator commits the subtree move.
acceptance_rename() {
  local cut="$root/rename-cut" subtree="$checkout/hosts/$name/yards" rc=0
  # shellcheck source=dev/e2e/lib-yard-rename.sh
  . "$ROOT/dev/e2e/lib-yard-rename.sh"
  yard_rename_cut_shim "$cut"
  install -d -m 0700 "$subtree/cs-old"
  printf 'DEV_UID=2234\n' >"$subtree/cs-old/config.env"
  chmod 0600 "$subtree/cs-old/config.env"
  # SSH_PORT is host-local: config sync strips it from Git settings, so the
  # yard's registration on this host owns its port beside the default yard's.
  install -d -m 0700 "$SUBYARD_CONFIG_HOME/yards/cs-old"
  printf 'SSH_PORT=3330\n' >"$SUBYARD_CONFIG_HOME/yards/cs-old/config.env"
  chmod 0600 "$SUBYARD_CONFIG_HOME/yards/cs-old/config.env"
  git -C "$checkout" add "hosts/$name/yards/cs-old"
  git -C "$checkout" commit -q -m 'Add a source-managed yard'
  "$yard" config sync push --apply --yes >/dev/null
  rename_effective_port cs-old

  "$yard" -Y cs-old rename cs-new --yes >"$root/rename.out" 2>&1 || { cat "$root/rename.out" >&2; fail 'source-managed rename failed'; }
  [ "$(git -C "$checkout" log -1 --format=%s)" = 'Rename yard settings cs-old to cs-new' ] \
    && [ -z "$(git -C "$checkout" status --porcelain)" ] \
    && git -C "$checkout" cat-file -e "HEAD:hosts/$name/yards/cs-new/config.env" \
    && ! git -C "$checkout" cat-file -e "HEAD:hosts/$name/yards/cs-old" 2>/dev/null \
    || fail 'source-managed rename did not write one clean source commit'
  rename_effective_port cs-new
  "$yard" config sync push --apply --yes >/dev/null
  acceptance_status images:debian/13

  PATH="$cut:$PATH" SUBYARD_E2E_RENAME_CUT=after-commit "$yard" -Y cs-new rename cs-next --yes \
    >"$root/rename-cut.out" 2>&1 || rc=$?
  [ "$rc" = 137 ] && [ "$(cat "$cut/cut")" = after-commit ] \
    || { cat "$root/rename-cut.out" >&2; fail "rename killed after its commit point exited $rc"; }
  printf '# moved on during a yard rename\n' >>"$checkout/shared/config.env"
  git -C "$checkout" commit -q -am 'Move the source on during a yard rename'
  "$yard" -Y cs-new rename cs-next --yes >"$root/rename-resume.out" 2>&1 \
    && grep -Fxq 'Yard renamed: cs-new -> cs-next' "$root/rename-resume.out" \
    || { cat "$root/rename-resume.out" >&2; fail 'resumed rename with a moved source did not finish'; }
  git -C "$checkout" cat-file -e "HEAD:hosts/$name/yards/cs-new/config.env" \
    || fail 'the deferred rename changed a source that moved on'
  rename_effective_port cs-next
  if "$yard" config sync push --apply --yes >"$root/rename-refused.out" 2>&1; then
    fail 'config sync applied a source that still has the renamed yard under its old name'
  fi
  grep -Fq "still has hosts/$name/yards/cs-new; move it to hosts/$name/yards/cs-next there and commit it before yard config sync" \
    "$root/rename-refused.out" || { cat "$root/rename-refused.out" >&2; fail 'deferred source refusal was not actionable'; }
  git -C "$checkout" mv "hosts/$name/yards/cs-new" "hosts/$name/yards/cs-next"
  if "$yard" config sync push --apply --yes >"$root/rename-refused.out" 2>&1; then
    fail 'an uncommitted subtree move lifted the deferred source refusal'
  fi
  git -C "$checkout" commit -q -m 'Move the renamed yard settings'
  "$yard" config sync push --apply --yes >"$root/rename-sync.out" 2>&1 \
    || { cat "$root/rename-sync.out" >&2; fail 'config sync after the subtree move failed'; }
  rename_effective_port cs-next
  acceptance_status images:debian/13
  printf 'ok: %s source-managed rename, deferred source refusal and sync after the subtree move\n' "$name"
}

if [[ "$MODE" = acceptance-* ]]; then
  case "$MODE" in
    acceptance-package) acceptance_package ;;
    acceptance-prepare)
      case "${SUBYARD_E2E_VM:-}" in 1|2) ;; *) fail "current-worktree acceptance requires an allocated VM" ;; esac
      [ -n "${SUBYARD_E2E_RUN_ID:-}" ] || fail "lease attribution is required"
      [ ! -e "$STATE" ] || fail "refusing to reuse acceptance fixture state"
      reset_owned_directory "$STATE"
      printf '%s\n' "$SUBYARD_E2E_RUN_ID" >"$STATE/.subyard-config-sync-e2e"
      acceptance_host
      acceptance_install
      ;;
    acceptance-server) acceptance_server ;;
    acceptance-auth)
      acceptance_host
      address="${3:?acceptance-auth requires the remote address}"
      cat >"$root/ssh-config" <<EOF
Host sync-private
    HostName $address
    Port 19422
    User root
    IdentityFile $root/client-key
    IdentitiesOnly yes
    BatchMode yes
    StrictHostKeyChecking yes
    HostKeyAlias sync-private
    UserKnownHostsFile $root/known-hosts
    GlobalKnownHostsFile /dev/null
    LogLevel ERROR
EOF
      chmod 0600 "$root/client-key" "$root/ssh-config" "$root/known-hosts"
      wait_remote "$REMOTE"
      # Both authenticated keys are limited to the isolated repository.
      shell_rc=0
      ssh -F "$root/ssh-config" sync-private true >/dev/null 2>&1 || shell_rc=$?
      [ "$shell_rc" = 126 ] || fail "Git authentication did not enforce the command restriction"
      if GIT_SSH_COMMAND="ssh -F $root/ssh-config -o PubkeyAuthentication=no -o PreferredAuthentications=none" \
        git ls-remote "$REMOTE" >/dev/null 2>&1; then
        fail "private remote allowed access without synthetic authentication"
      fi
      ;;
    acceptance-connect)
      acceptance_host
      args=(config sync connect "$REMOTE" --host-id "$name" --checkout "$checkout" --yes)
      [ "$name" != host-a ] || args+=(--init)
      "$yard" "${args[@]}" >/dev/null
      ;;
    acceptance-change)
      acceptance_host
      value="${3:?acceptance-change requires a typed value}"
      previous="$(jq -r '.generation' "$SUBYARD_CONFIG_HOME/.sync/manifest.json")"
      "$yard" config set YARD_IMAGE "$value" --scope shared --git --yes >/dev/null
      "$yard" config sync push --apply --yes >/dev/null
      acceptance_status "$value"
      [ "$(cat "$root/generation")" -gt "$previous" ] || fail "$name generation did not advance"
      ;;
    acceptance-pull)
      acceptance_host
      value="${3:?acceptance-pull requires a typed value}"
      previous="$(jq -r '.generation' "$SUBYARD_CONFIG_HOME/.sync/manifest.json")"
      if "$yard" config sync status >"$root/before-pull.status"; then fail "$name was not behind before pull"; fi
      grep -Fq 'relation: behind 1' "$root/before-pull.status" || fail "$name missing behind relation"
      "$yard" config sync pull --apply --yes >/dev/null
      acceptance_status "$value"
      [ "$(cat "$root/generation")" -gt "$previous" ] || fail "$name pull generation did not advance"
      ;;
    acceptance-verify) acceptance_host; acceptance_status "${3:?expected typed value required}" ;;
    acceptance-rename) acceptance_host; [ "$name" = host-a ] || fail "rename phase owns host A settings"; acceptance_rename ;;
    acceptance-pull-renamed)
      acceptance_host
      "$yard" config sync pull --apply --yes >/dev/null
      acceptance_status "${3:?expected typed value required}"
      ;;
    acceptance-fail-closed) acceptance_host; [ "$name" = host-a ] || fail "fail-closed phase owns host A remote"; acceptance_fail_closed ;;
    acceptance-cleanup)
      if [ -e "$STATE" ]; then
        acceptance_scope
        if [ -e "$REMOTE_ROOT" ]; then
          [ -f "$REMOTE_ROOT/.subyard-config-sync-e2e" ] \
            && [ "$(cat "$REMOTE_ROOT/.subyard-config-sync-e2e")" = "$SUBYARD_E2E_RUN_ID" ] \
            || fail "refusing to remove unowned private remote"
          if [ -e "/run/systemd/system/$SSH_SERVICE" ]; then
            grep -Fxq "# subyard-config-sync-e2e $SUBYARD_E2E_RUN_ID" "/run/systemd/system/$SSH_SERVICE" \
              || fail "refusing to remove unowned private SSH service"
            systemctl stop "$SSH_SERVICE"
            rm -f "/run/systemd/system/$SSH_SERVICE"
            systemctl daemon-reload
            ! systemctl is-active --quiet "$SSH_SERVICE" || fail "private SSH service remains active"
          fi
          rm -rf -- "$REMOTE_ROOT"
        fi
        rm -rf -- "$STATE"
      fi
      [ ! -e "$STATE" ] && [ ! -e "$REMOTE_ROOT" ] || fail "acceptance fixture cleanup incomplete"
      printf 'ok: configuration-sync marker-owned fixtures removed\n'
      ;;
    *) fail "unknown acceptance phase" ;;
  esac
  exit 0
fi

fail "usage: $0 acceptance-{package,prepare,server,auth,connect,change,pull,verify,rename,pull-renamed,fail-closed,cleanup}"
