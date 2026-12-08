#!/usr/bin/env bash
# Opt-in post-quantum credential peers over a real loopback OpenSSH server with the pinned age and
# SOPS: a published pre-read-compat release next to a post-quantum-only install, restore without
# age-pq.txt, trust order and gossip across three hosts, and concurrent mutual automatic sync.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SSHD="${SUBYARD_REAL_SSHD:-/usr/sbin/sshd}"
TOOLS_DIR="${SUBYARD_REAL_KEYS_TOOLS_DIR:-}"
OLD_VERSION=0.35.0
[ -x "$SSHD" ] || { printf 'pq-credential-peers: sshd is unavailable: %s\n' "$SSHD" >&2; exit 2; }
case "$TOOLS_DIR" in /*) ;; *) printf 'pq-credential-peers: set SUBYARD_REAL_KEYS_TOOLS_DIR\n' >&2; exit 2 ;; esac
for tool in age age-keygen sops; do
  [ -x "$TOOLS_DIR/bin/$tool" ] || { printf 'pq-credential-peers: missing %s\n' "$tool" >&2; exit 2; }
done
for tool in ssh ssh-keygen ssh-keyscan jq git curl sha256sum tar timeout go; do
  command -v "$tool" >/dev/null 2>&1 || { printf 'pq-credential-peers: %s is required\n' "$tool" >&2; exit 2; }
done
"$ROOT/dev/build-engine.sh" >/dev/null

TMP="$(mktemp -d)"
sshd_pid=''
cleanup() {
  if [ -n "$sshd_pid" ] && kill -0 "$sshd_pid" 2>/dev/null; then
    kill -TERM "$sshd_pid" 2>/dev/null || true
    wait "$sshd_pid" 2>/dev/null || true
  fi
  rm -rf "$TMP"
}
trap cleanup EXIT
fail() { printf 'pq-credential-peers: %s\n' "$*" >&2; exit 1; }
ok() { printf '  [pass] %s\n' "$*"; }
# shellcheck source=tests/helpers/loopback-sshd.sh
. "$ROOT/tests/helpers/loopback-sshd.sh"
# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_repository "$TMP" "$ROOT"

# The exact published release before post-quantum read compatibility.
old_sha="$(awk -F '\t' -v version="$OLD_VERSION" '$1 == version {print $3}' "$ROOT/dev/e2e/published-upgrade-baselines.tsv")"
[ -n "$old_sha" ] || fail "no pinned bundle checksum for $OLD_VERSION"
curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --retry-all-errors --connect-timeout 20 --max-time 300 \
  "https://github.com/Subyard/Subyard/releases/download/v$OLD_VERSION/subyard-$OLD_VERSION-linux-amd64.tar.gz" \
  -o "$TMP/old.tar.gz"
[ "$(sha256sum "$TMP/old.tar.gz" | awk '{print $1}')" = "$old_sha" ] || fail "the v$OLD_VERSION bundle checksum changed"
install -d -m 0700 "$TMP/old-runtime"
tar -xzf "$TMP/old.tar.gz" -C "$TMP/old-runtime"

# Each host has its own home, ledger, consumer root and runtime. A forced command per client key
# runs SSH commands as that host, so `ssh to-HOST` reaches HOST from every other host.
hosts=(alpha beta gamma old)
mkdir -p "$TMP/remote-bin" "$TMP/client-bin"
cat > "$TMP/remote-bin/bash" <<'SH'
#!/bin/sh
if [ "${1:-}" = -lc ]; then shift; exec /bin/bash -c "${1:-}"; fi
exec /bin/bash "$@"
SH
chmod 0755 "$TMP/remote-bin/bash"
# use_runtime HOST ENGINE REPOSITORY: the runtime HOST runs, locally and over SSH; HOST's
# environment file holds its paths.
use_runtime() {
  local root="$TMP/$1"
  install -d -m 0700 "$root/bin"
  ln -sfn "$2" "$root/bin/yard"
  printf '%s\n' "HOME=$root/home" "SUBYARD_OPERATOR_HOME=$root/home" "SUBYARD_CONFIG_HOME=$root/config" \
    "SUBYARD_HOME=$root/data" "HOST_BASE=$root/host-data" "RESTRICTED_DISK_PATHS=$root/host-data" \
    "SUBYARD_KEYS_ROOT=$root/keys" "SUBYARD_KEYS_TOOLS_DIR=$TOOLS_DIR" "SUBYARD_KEYS_CONSUMER_ROOT=$root/consumer" \
    "SUBYARD_REPOSITORY_ROOT=$3" "SUBYARD_NO_AUDIT=1" \
    "PATH=$root/slow:$TMP/client-bin:$root/bin:$TMP/remote-bin:/usr/bin:/bin" > "$root/env"
}
on() { # HOST ARGS...: run yard as HOST; EXTRA_ENV adds one assignment
  local host="$1" environment
  shift
  mapfile -t environment < "$TMP/$host/env"
  env -i "${environment[@]}" ${EXTRA_ENV:+"$EXTRA_ENV"} "$TMP/$host/bin/yard" -Y "$host" "$@"
}
ssh-keygen -q -t ed25519 -N '' -f "$TMP/host-key"
user="$(id -un)"
: > "$TMP/authorized_keys"
for host in "${hosts[@]}"; do
  install -d -m 0700 "$TMP/$host/home" "$TMP/$host/config/yards" "$TMP/$host/slow"
  # A distinct yard name per host names its reciprocal (inbound) peer entry on the others.
  printf 'SSH_PORT=%s\n' "$((3200 + ${#host}))" > "$TMP/$host/config/yards/$host.env"
  ssh-keygen -q -t ed25519 -N '' -f "$TMP/client-$host"
  cat > "$TMP/$host/command" <<EOF
#!/usr/bin/env bash
set -euo pipefail
while IFS= read -r assignment; do export "\$assignment"; done < "$TMP/$host/env"
exec /bin/bash -c "\${SSH_ORIGINAL_COMMAND:?missing SSH command}"
EOF
  chmod 0755 "$TMP/$host/command"
  printf 'restrict,command="%s" %s\n' "$TMP/$host/command" "$(cat "$TMP/client-$host.pub")" >> "$TMP/authorized_keys"
done
chmod 0600 "$TMP/authorized_keys"
for host in alpha beta gamma; do use_runtime "$host" "$ROOT/.build/yard" "$TMP/runtime"; done
use_runtime old "$TMP/old-runtime/bin/yard-engine" "$TMP/old-runtime"

port=$((42000 + RANDOM % 10000))
cat > "$TMP/sshd_config" <<EOF
Port $port
ListenAddress 127.0.0.1
HostKey $TMP/host-key
PidFile $TMP/sshd.pid
AuthorizedKeysFile $TMP/authorized_keys
StrictModes no
PasswordAuthentication no
KbdInteractiveAuthentication no
UsePAM no
PermitRootLogin no
AllowUsers $user
LogLevel VERBOSE
MaxStartups 64
EOF
start_loopback_sshd "$TMP" "$SSHD" "$port" || fail 'ephemeral sshd did not become ready'
: > "$TMP/ssh_config"
ssh_port=3300
for host in "${hosts[@]}"; do
  cat >> "$TMP/ssh_config" <<EOF
Host to-$host
  HostName 127.0.0.1
  User $user
  Port $port
  IdentityFile $TMP/client-$host
  IdentitiesOnly yes
  UserKnownHostsFile $TMP/known_hosts
  StrictHostKeyChecking yes
  LogLevel ERROR
EOF
  for peer in "${hosts[@]}"; do
    [ "$peer" != "$host" ] || continue
    ssh_port=$((ssh_port + 1))
    printf 'ACCESS_KIND=remote\nOWNER_ENDPOINT=to-%s\nSSH_PORT=%s\n' "$peer" "$ssh_port" > "$TMP/$host/config/yards/$peer.env"
  done
done
cat > "$TMP/client-bin/ssh" <<EOF
#!/bin/sh
exec /usr/bin/ssh -F $TMP/ssh_config "\$@"
EOF
chmod 0755 "$TMP/client-bin/ssh"

add_value() { # HOST LABEL VALUE
  printf '%s' "$3" | on "$1" keys add "$2" --consumer synthetic-consumer --zone "$2" --yes >/dev/null \
    || fail "$1 could not add $2"
}
credential_id() { on "$1" keys list | awk -F '\t' -v label="$2" '$8==label {print $1}'; }
head_recipients() { # HOST ID
  jq -rs '[.[] as $r | select(([.[].parents // []] | flatten | index($r.revisionId)) == null) | $r.sops.age[].recipient] | .[]' \
    "$TMP/$1/keys/shared/records/$2"/*.json
}
expect_pq() { # HOST ID
  local recipients
  recipients="$(head_recipients "$1" "$2")"
  [ -n "$recipients" ] && ! grep -vq '^age1pq1' <<<"$recipients" || fail "$1: $2 is not post-quantum: $recipients"
}
expect_value() { # HOST LABEL VALUE
  on "$1" keys materialize "$2" --yes >"$TMP/materialize.out" 2>&1 \
    || fail "$1 cannot materialize $2: $(cat "$TMP/materialize.out")"
  [ "$(cat "$TMP/$1/consumer/fixture/$2.env" 2>/dev/null)" = "$3" ] || fail "$1 did not decrypt $2"
}

# 1. A post-quantum-only install and a pre-read-compat release refuse trust in both directions
# while post-quantum values exist; once the older host updates, trust and reads work.
on alpha _keys-init >/dev/null
on old _keys-init >/dev/null
jq -e '.ageRecipient | startswith("age1pq1")' "$TMP/alpha/keys/identity.json" >/dev/null || fail 'a new install is not post-quantum only'
jq -e '.ageRecipient | startswith("age1pq1") | not' "$TMP/old/keys/identity.json" >/dev/null || fail "v$OLD_VERSION wrote a post-quantum identity"
add_value alpha s1 TOKEN=s1
s1="$(credential_id alpha s1)"
expect_pq alpha "$s1"
if on alpha keys trust @old --yes >"$TMP/trust-old.out" 2>&1; then fail 'the post-quantum ledger trusted a pre-read-compat host'; fi
grep -Fq "$s1" "$TMP/trust-old.out" && grep -Fq 'yard keys sync or yard init there' "$TMP/trust-old.out" \
  || fail "trust refusal of the older host was unclear: $(cat "$TMP/trust-old.out")"
[ ! -e "$TMP/alpha/keys/peers/old.json" ] || fail 'the refused trust enrolled the older host'
if on old keys trust @alpha --yes >"$TMP/trust-from-old.out" 2>&1; then fail 'the older host enrolled into a post-quantum ledger'; fi
old_actor="$(jq -r .actorId "$TMP/old/keys/identity.json")"
! grep -rqs "\"$old_actor\"" "$TMP/alpha/keys/peers" || fail 'the post-quantum host accepted the reciprocal trust of the older host'
ok "trust between a post-quantum-only install and v$OLD_VERSION is refused in both directions"
use_runtime old "$ROOT/.build/yard" "$TMP/runtime"
on old _keys-init >/dev/null
[ -f "$TMP/old/keys/identity/age-pq.txt" ] || fail 'yard init did not create the post-quantum identity'
on alpha keys trust @old --yes >"$TMP/trust-updated.out" 2>&1 || fail "the updated host was refused: $(cat "$TMP/trust-updated.out")"
on alpha keys sync @old --now --yes >/dev/null
expect_value old s1 TOKEN=s1
add_value alpha s2 TOKEN=s2
on alpha keys sync @old --now --yes >/dev/null
expect_pq alpha "$(credential_id alpha s2)"
expect_value old s2 TOKEN=s2
ok 'the updated host is trusted and decrypts post-quantum values with age-pq.txt'

# 2. A restore without age-pq.txt blocks: status shows it, its values do not decrypt and new
# values are refused rather than written to a key the host no longer holds.
mv "$TMP/old/keys/identity/age-pq.txt" "$TMP/old-age-pq.txt"
on old keys status >"$TMP/restore-status.out" 2>&1 || true
grep -Eq '^keys .* pq=blocked$' "$TMP/restore-status.out" || fail "status did not show the missing key: $(cat "$TMP/restore-status.out")"
s2="$(credential_id old s2)"
head_before="$(head_recipients old "$s2" | sha256sum)"
if printf 'TOKEN=lost' | on old keys rotate "$s2" --yes >"$TMP/restore-rotate.out" 2>&1; then fail 'rotation without age-pq.txt succeeded'; fi
[ "$(head_recipients old "$s2" | sha256sum)" = "$head_before" ] || fail 'the refused rotation wrote a revision'
if on old keys materialize s2 --yes >/dev/null 2>&1 && [ "$(cat "$TMP/old/consumer/fixture/s2.env" 2>/dev/null)" != TOKEN=s2 ]; then
  fail 'materialization without age-pq.txt wrote a wrong value'
fi
install -m 0600 "$TMP/old-age-pq.txt" "$TMP/old/keys/identity/age-pq.txt"
on old keys status >"$TMP/restore-status.out" 2>&1
grep -Eq '^keys .* pq=yes$' "$TMP/restore-status.out" || fail 'restoring age-pq.txt did not unblock the host'
expect_value old s2 TOKEN=s2
ok 'a restore without age-pq.txt is blocked and refuses rotation until the key returns'

# 3. Trust order and gossip: beta updates from a classic store; gamma, a new install, trusts alpha
# whose history carries beta's and old's commits and must trust them before its first sync.
cat > "$TMP/age-keygen-classic" <<EOF
#!/bin/sh
for arg; do shift; [ "\$arg" = -pq ] || set -- "\$@" "\$arg"; done
exec "$TOOLS_DIR/bin/age-keygen" "\$@"
EOF
chmod 0700 "$TMP/age-keygen-classic"
EXTRA_ENV="SUBYARD_AGE_KEYGEN_BIN=$TMP/age-keygen-classic" on beta _keys-init >/dev/null
[ ! -e "$TMP/beta/keys/identity/age-pq.txt" ] || fail 'the classic store already has a post-quantum identity'
on beta _keys-init >/dev/null
# Alpha's history carries old's commits, so beta's first sync waits for beta to trust old.
if on alpha keys trust @beta --yes >"$TMP/trust-beta.out" 2>&1; then fail 'beta verified commits of a host it does not trust'; fi
grep -Fq 'enrollment kept; run trust @old on beta, then sync again' "$TMP/trust-beta.out" \
  || fail "the trust order refusal did not name the missing trust: $(cat "$TMP/trust-beta.out")"
on beta keys trust @old --yes >"$TMP/beta-old.out" 2>&1 || fail "beta could not trust old: $(cat "$TMP/beta-old.out")"
on alpha keys sync @beta --now --yes >"$TMP/alpha-beta.out" 2>&1 || fail "alpha could not sync beta: $(cat "$TMP/alpha-beta.out")"
add_value beta b1 TOKEN=b1
on alpha keys sync @beta --now --yes >/dev/null
on gamma _keys-init >/dev/null
if on gamma keys trust @alpha --yes >"$TMP/gamma-trust.out" 2>&1; then fail 'gamma verified commits of hosts it does not trust'; fi
grep -Fq 'trust every host whose history it carries' "$TMP/gamma-trust.out" \
  || fail "the trust order refusal was unclear: $(cat "$TMP/gamma-trust.out")"
# Each trust of a host that carries the others' commits keeps its enrollment; the last one syncs.
on gamma keys trust @beta --yes >"$TMP/gamma-beta.out" 2>&1 \
  || grep -Fq 'trust every host whose history it carries; enrollment kept' "$TMP/gamma-beta.out" \
  || fail "gamma could not trust beta: $(cat "$TMP/gamma-beta.out")"
on gamma keys trust @old --yes >"$TMP/gamma-old.out" 2>&1 || fail "gamma could not trust old: $(cat "$TMP/gamma-old.out")"
gamma_actor="$(jq -r .actorId "$TMP/gamma/keys/identity.json")"
for host in alpha beta old; do
  grep -q "^$gamma_actor " "$TMP/$host/keys/allowed_signers" || fail "$host did not enroll gamma"
done
on gamma keys sync @alpha --now --yes >"$TMP/gamma-sync.out" 2>&1 \
  || fail "gamma could not sync after trusting every writer: $(cat "$TMP/gamma-sync.out")"
add_value gamma g1 TOKEN=g1
on gamma keys sync @alpha --now --yes >/dev/null
on alpha keys sync @beta --now --yes >/dev/null
on alpha keys sync @old --now --yes >/dev/null
g1="$(credential_id beta g1)"
[ -n "$g1" ] || fail 'the value of gamma did not reach beta through alpha'
expect_pq beta "$g1"
expect_value beta g1 TOKEN=g1
expect_value old g1 TOKEN=g1
expect_value alpha g1 TOKEN=g1
ok 'trust order is enforced and a value gossips through alpha to every host'

# 4. Alpha and beta are both active and synchronize each other automatically at the same time,
# each holding its own ledger lock while it calls the other; both finish and converge.
on beta keys trust @alpha --yes >/dev/null || fail 'beta could not add its route to alpha'
jq -e '.transport == "ssh" and .manualOnly == false' "$TMP/beta/keys/peers/alpha.json" >/dev/null \
  || fail 'beta is not an active automatic peer of alpha'
for host in alpha beta; do
  printf '#!/bin/sh\nsleep 0.3\nexec /usr/bin/git "$@"\n' > "$TMP/$host/slow/git"
  chmod 0755 "$TMP/$host/slow/git"
done
busy=0 collided=0
for round in 1 2 3; do
  printf 'TOKEN=a%s' "$round" | on alpha keys rotate "$(credential_id alpha s1)" --yes >/dev/null
  add_value beta "b-round-$round" "TOKEN=b$round"
  rm -f "$TMP/alpha/keys/state/beta.json" "$TMP/beta/keys/state/alpha.json"
  EXTRA_ENV=SUBYARD_KEYS_PEER_LOCK_SECONDS=2 on alpha _keys-auto-sync --if-due --yes >"$TMP/auto-alpha.out" 2>&1 & alpha_pid=$!
  EXTRA_ENV=SUBYARD_KEYS_PEER_LOCK_SECONDS=2 on beta _keys-auto-sync --if-due --yes >"$TMP/auto-beta.out" 2>&1 & beta_pid=$!
  for _ in $(seq 1 180); do
    kill -0 "$alpha_pid" 2>/dev/null || kill -0 "$beta_pid" 2>/dev/null || break
    sleep 1
  done
  if kill -0 "$alpha_pid" 2>/dev/null || kill -0 "$beta_pid" 2>/dev/null; then
    kill "$alpha_pid" "$beta_pid" 2>/dev/null || true
    fail "concurrent automatic sync round $round did not finish within 180 seconds"
  fi
  alpha_status=0 beta_status=0
  wait "$alpha_pid" || alpha_status=$?
  wait "$beta_pid" || beta_status=$?
  # Each side either completes or, when both keep pushing at once, stops after its bounded
  # retries and leaves the work to its next due sync.
  for side in "alpha $alpha_status" "beta $beta_status"; do
    read -r host status <<<"$side"
    [ "$status" = 0 ] || grep -Fq 'sync did not converge after 3 attempts' "$TMP/auto-$host.out" \
      || fail "concurrent automatic sync round $round failed on $host ($status): $(cat "$TMP/auto-$host.out")"
    [ "$status" = 0 ] || collided=$((collided + 1))
  done
  busy=$((busy + $(cat "$TMP/auto-alpha.out" "$TMP/auto-beta.out" | grep -c 'is busy' || true)))
done
rm -f "$TMP/alpha/slow/git" "$TMP/beta/slow/git"
for _ in 1 2 3; do
  on alpha keys sync @beta --now --yes >/dev/null
  on beta keys sync @alpha --now --yes >/dev/null
  [ "$(git -C "$TMP/alpha/keys/shared.git" rev-parse main)" = "$(git -C "$TMP/beta/keys/shared.git" rev-parse main)" ] && break
done
[ "$(git -C "$TMP/alpha/keys/shared.git" rev-parse main)" = "$(git -C "$TMP/beta/keys/shared.git" rev-parse main)" ] \
  || fail 'alpha and beta did not converge after concurrent automatic sync'
for host in alpha beta; do
  expect_value "$host" s1 TOKEN=a3
  expect_value "$host" b-round-3 TOKEN=b3
  on "$host" keys status >"$TMP/final-status.out" 2>&1
  ! grep -Fq 'delivery pending' "$TMP/final-status.out" || fail "$host still shows a pending delivery after converging"
done
ok "concurrent mutual automatic sync finished every round and converged (busy reports: $busy, bounded retry stops: $collided)"

printf 'ok: post-quantum credential peers over real OpenSSH with the pinned age and SOPS\n'
