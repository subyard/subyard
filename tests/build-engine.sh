#!/usr/bin/env bash
# Source engine freshness follows production inputs, not test-only Go files.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/subyard-build-engine.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT
fixture="$TMP/repository"
no_go_path="$TMP/no-go-bin"

install -d "$fixture/scripts" "$fixture/cmd/yard" "$fixture/internal/sample" "$fixture/internal/adapters/testvmsruntime" "$fixture/keyanswer" "$fixture/.build" "$no_go_path"
for command in bash basename cut dirname find grep readlink sha256sum sort uname xargs; do
  ln -s "$(command -v "$command")" "$no_go_path/$command"
done
install -m 0755 "$ROOT/dev/build-engine.sh" "$fixture/scripts/build-engine.sh"
printf 'module example.invalid/fixture\n\ngo 1.26.0\n' > "$fixture/go.mod"
: > "$fixture/go.sum"
printf 'package main\nfunc main() {}\n' > "$fixture/cmd/yard/main.go"
printf 'package sample\n' > "$fixture/internal/sample/sample_test.go"
printf 'module example.invalid/fixture/keyanswer\n\ngo 1.22.0\n' > "$fixture/keyanswer/go.mod"
printf 'package keyanswer\n' > "$fixture/keyanswer/answer.go"
printf 'package keyanswer\n' > "$fixture/keyanswer/answer_test.go"
broker="$fixture/internal/adapters/testvmsruntime"
printf 'package testvmsruntime\n' > "$broker/backend.go"
source_digest() { "$fixture/scripts/build-engine.sh" --test-vms-digest; }
digest="$(source_digest)"
printf '#!/usr/bin/env bash\n# %s\nprintf "yard 0.1.0-dev\\n"\n' "$digest" > "$fixture/.build/yard"
chmod +x "$fixture/.build/yard"

touch -r "$fixture/.build/yard" -d '+1 second' "$fixture/internal/sample/sample_test.go"
touch -r "$fixture/.build/yard" -d '+1 second' "$fixture/keyanswer/answer_test.go"
PATH="$no_go_path" /bin/bash "$fixture/scripts/build-engine.sh"

# The broker digest follows shipped test-VM sources only, and an engine without it is stale.
printf 'package testvmsruntime\n' > "$broker/backend_test.go"
[[ "$digest" =~ ^[0-9a-f]{64}$ ]] && [ "$(YARD_BUILD_VERSION=9.9.9 source_digest)" = "$digest" ] \
  || { printf 'build-engine: a test file or the version changed the test-VM source digest\n' >&2; exit 1; }
printf 'package testvmsruntime // changed\n' > "$broker/backend.go"
[ "$(source_digest)" != "$digest" ] \
  || { printf 'build-engine: a test-VM source change kept its digest\n' >&2; exit 1; }
touch -r "$fixture/.build/yard" -d '-1 second' "$broker/backend.go"
if PATH="$no_go_path" /bin/bash "$fixture/scripts/build-engine.sh" >/dev/null 2>&1; then
  printf 'build-engine: an engine without the current test-VM digest was reused\n' >&2
  exit 1
fi
printf 'package testvmsruntime\n' > "$broker/backend.go"
touch -r "$fixture/.build/yard" "$broker/backend.go"

for source in cmd/yard/main.go keyanswer/answer.go keyanswer/go.mod; do
  touch -r "$fixture/.build/yard" -d '+1 second' "$fixture/$source"
  if PATH="$no_go_path" /bin/bash "$fixture/scripts/build-engine.sh" >"$TMP/stdout" 2>"$TMP/stderr"; then
    printf 'build-engine: changing %s did not require a rebuild\n' "$source" >&2
    exit 1
  fi
  grep -Fq 'Go is required' "$TMP/stderr" \
    || { printf 'build-engine: missing-Go diagnostic regressed\n' >&2; exit 1; }
  touch -r "$fixture/.build/yard" "$fixture/$source"
done

# The standalone installer contract must consult freshness even with an executable cache.
mkdir -p "$fixture/dev" "$fixture/tests/helpers"
cp "$ROOT/tests/install-incus-data-home.sh" "$fixture/tests/"
cp "$ROOT/tests/helpers/test-context.sh" "$fixture/tests/helpers/"
cat > "$fixture/dev/build-engine.sh" <<'SH'
printf 'installer consulted engine freshness\n' >&2
exit 73
SH
installer_rc=0
env -u YARD_ENGINE_PATH bash "$fixture/tests/install-incus-data-home.sh" \
  >"$TMP/installer.log" 2>&1 || installer_rc=$?
[ "$installer_rc" = 73 ] && grep -Fxq 'installer consulted engine freshness' "$TMP/installer.log" \
  || { printf 'build-engine: standalone installer skipped the build helper\n' >&2; exit 1; }

mkdir -p "$TMP/fake-go-bin"
cat > "$TMP/fake-go-bin/go" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[ "$PWD" = "$EXPECTED_BUILD_CWD" ] || exit 71
[ "$*" = "mod download" ] && exit 0
while [ $# -gt 0 ]; do
  if [ "$1" = -ldflags ] && [ "${DROP_DIGEST:-0}" = 0 ]; then flags="$2"; fi
  if [ "$1" = -o ]; then printf '%s\n' "${flags:-}" > "$2"; exit 0; fi
  shift
done
exit 72
SH
chmod +x "$TMP/fake-go-bin/go"
(cd "$TMP" && PATH="$TMP/fake-go-bin:$PATH" EXPECTED_BUILD_CWD="$ROOT" \
  "$ROOT/dev/build-engine.sh" --force --output "$TMP/yard")
if PATH="$TMP/fake-go-bin:$PATH" EXPECTED_BUILD_CWD="$ROOT" DROP_DIGEST=1 \
  "$ROOT/dev/build-engine.sh" --force --output "$TMP/undigested" 2>"$TMP/stderr"; then
  printf 'build-engine: an engine without the test-VM source digest was published\n' >&2; exit 1
fi
grep -Fq 'lacks its test-VM source digest' "$TMP/stderr" && [ ! -e "$TMP/undigested" ] \
  || { printf 'build-engine: missing digest diagnostic regressed\n' >&2; exit 1; }
[ -x "$TMP/yard" ] \
  || { printf 'build-engine: invocation outside the repository did not produce an engine\n' >&2; exit 1; }
[ "$(stat -c '%a' "$TMP")" = 700 ] \
  || { printf 'build-engine: output parent permissions changed\n' >&2; exit 1; }

install -m 0755 "$ROOT/.build/yard" "$TMP/release-engine"
expected_version="$("$ROOT/.build/yard" version)"
[ "$(PATH="$no_go_path" YARD_ENGINE_PATH="$TMP/release-engine" "$ROOT/bin/yard" version)" = "$expected_version" ] \
  || { printf 'build-engine: explicit release engine did not run without Go\n' >&2; exit 1; }

printf 'ok: engine freshness is source-aware and the release launcher runs without Go\n'
