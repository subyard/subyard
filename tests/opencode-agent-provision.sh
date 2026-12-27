#!/usr/bin/env bash
# OpenCode bootstrap checks with a fake installer.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/test-lib.sh
. "$ROOT/tests/helpers/test-lib.sh"
HOOK="$ROOT/config/agents/opencode/provision.sh"

tmp="$(mktemp -d "${TMPDIR:-/tmp}/subyard-opencode-agent-provision.XXXXXX")"
server=""
trap '[ -z "$server" ] || kill "$server" 2>/dev/null || true; rm -rf "$tmp"' EXIT
mkdir -p "$tmp/system-bin" "$tmp/home" "$tmp/bin" "$tmp/pause"

cat > "$tmp/installer" <<'INSTALLER'
#!/usr/bin/env bash
set -euo pipefail
# The first run fails, like an outage during the installer's own download.
if mkdir "$OPENCODE_TEST_COUNT.failed" 2>/dev/null; then exit 22; fi
printf 'run\n' >> "$OPENCODE_TEST_COUNT"
printf '%s\n' "$*" > "$OPENCODE_TEST_ARGS"
mkdir -p "$HOME/.opencode/bin"
cat > "$HOME/.opencode/bin/opencode" <<'BIN'
#!/usr/bin/env bash
[ "$HOME" = "$OPENCODE_EXPECT_HOME" ] || exit 42
if [ "${1:-}" = debug ]; then
  if [ "${OPENCODE_TEST_BAD_SCHEMA:-}" = 1 ]; then
    printf '%s\n' '{"permission":{"bash":"private-sentinel"}}'
    exit 0
  fi
  printf '%s\n' '{"provider":{"synthetic":"private-sentinel"},"permission":{"*":"allow","bash":{"*":"allow","git commit*":"ask","git push*":"ask"}}}'
  exit 0
fi
printf 'test-version\n'
BIN
chmod +x "$HOME/.opencode/bin/opencode"
INSTALLER

# The real curl talks to a server whose first answer is a temporary failure.
cat > "$tmp/server.py" <<'SERVER'
import http.server, pathlib, ssl, sys
root = pathlib.Path(sys.argv[1])
class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with (root / 'requests').open('a') as log:
            log.write(self.path + '\n')
        first = len((root / 'requests').read_text().splitlines()) == 1
        body = b'exit 77\n' if first else (root / 'installer').read_bytes()
        self.send_response(503 if first else 200)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *_):
        pass
server = http.server.HTTPServer(('127.0.0.1', 0), Handler)
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(root / 'tls.pem')
server.socket = context.wrap_socket(server.socket, server_side=True)
(root / 'port.tmp').write_text(str(server.server_port))
(root / 'port.tmp').rename(root / 'port')
server.serve_forever()
SERVER
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=127.0.0.1 -addext subjectAltName=IP:127.0.0.1 \
  -keyout "$tmp/tls.pem" -out "$tmp/ca.pem" 2>/dev/null
cat "$tmp/ca.pem" >> "$tmp/tls.pem"
python3 "$tmp/server.py" "$tmp" &
server=$!
for _ in $(seq 100); do [ ! -s "$tmp/port" ] || break; sleep 0.1; done
[ -s "$tmp/port" ] || fail "test download server did not start"
INSTALL_URL="https://127.0.0.1:$(cat "$tmp/port")/install"
export NO_PROXY=127.0.0.1 no_proxy=127.0.0.1 CURL_CA_BUNDLE="$tmp/ca.pem"
printf '#!/bin/sh\nexit 0\n' > "$tmp/pause/sleep" # The pause before a retry proves nothing here.
chmod +x "$tmp/pause/sleep"

export OPENCODE_TEST_COUNT="$tmp/install-count"
export OPENCODE_TEST_ARGS="$tmp/install-args"
export OPENCODE_EXPECT_HOME="$tmp/home"
common_env=(
  PATH="$tmp/pause:$PATH"
  DEV_USER="$(id -un)"
  OPENCODE_INSTALL_HOME="$tmp/home"
  OPENCODE_BIN_LINK="$tmp/bin/opencode"
  OPENCODE_SYSTEM_PATH="$tmp/system-bin"
  OPENCODE_INSTALL_URL="$INSTALL_URL"
)

env "${common_env[@]}" bash "$HOOK" >/dev/null
[ "$(wc -l < "$tmp/requests")" -eq 2 ] || fail "a temporary download failure was not retried once"
[ -d "$OPENCODE_TEST_COUNT.failed" ] || fail "the fake installer did not fail once"
[ -x "$tmp/home/.opencode/bin/opencode" ] || fail "official installer target is missing"
[ -L "$tmp/bin/opencode" ] || fail "yard-wide OpenCode link is missing"
[ "$(readlink "$tmp/bin/opencode")" = "$tmp/home/.opencode/bin/opencode" ] \
  || fail "yard-wide OpenCode link points to the wrong target"
[ "$(HOME="$tmp/home" "$tmp/bin/opencode" --version)" = test-version ] \
  || fail "installed CLI is not runnable in the dev user context"
[ "$(cat "$OPENCODE_TEST_ARGS")" = --no-modify-path ] \
  || fail "provision allowed the upstream installer to edit shell rc files"
diagnostic_status=0
HOME="$tmp/home" PATH="$tmp/bin:$PATH" "$tmp/bin/opencode-permission-check" > "$tmp/diagnostic.json" || diagnostic_status=$?
[ "$diagnostic_status" = 3 ] || fail 'native always persistence was advertised as compatible'
python3 - "$tmp/diagnostic.json" <<'PY'
import json, sys
text = open(sys.argv[1]).read()
result = json.loads(text)
assert result['state'] == 'unsupported-single-use'
assert result['configured_protected'] == ['ask'] * 5
assert result['configured_ordinary'] == 'allow'
assert 'private-sentinel' not in text
PY
HOME="$tmp/home" PATH="$tmp/bin:$PATH" OPENCODE_TEST_BAD_SCHEMA=1 \
  "$tmp/bin/opencode-permission-check" > "$tmp/unknown.json" || diagnostic_status=$?
[ "$diagnostic_status" = 3 ] || fail 'unexpected diagnostic status for unknown decision'
python3 - "$tmp/unknown.json" <<'PY'
import json, sys
text = open(sys.argv[1]).read()
result = json.loads(text)
assert result['configured_protected'] == ['unknown'] * 5
assert result['configured_ordinary'] == 'unknown'
assert 'private-sentinel' not in text
PY

# Re-provision is idempotent.
env "${common_env[@]}" bash "$HOOK" >/dev/null
[ "$(wc -l < "$OPENCODE_TEST_COUNT")" -eq 1 ] || fail "provision is not idempotent"

# Preserve a pre-existing executable.
mkdir -p "$tmp/existing-home" "$tmp/existing-bin"
printf '#!/usr/bin/env bash\nexit 0\n' > "$tmp/existing-bin/opencode"
chmod +x "$tmp/existing-bin/opencode"
env DEV_USER="$(id -un)" \
  OPENCODE_INSTALL_HOME="$tmp/existing-home" \
  OPENCODE_BIN_LINK="$tmp/existing-bin/opencode" \
  OPENCODE_SYSTEM_PATH="$tmp/system-bin" \
  OPENCODE_INSTALL_URL="$INSTALL_URL" \
  bash "$HOOK" >/dev/null
[ ! -e "$tmp/existing-home/.opencode/bin/opencode" ] \
  || fail "provision replaced a pre-existing OpenCode install"
[ "$(wc -l < "$OPENCODE_TEST_COUNT")" -eq 1 ] \
  || fail "pre-existing OpenCode unexpectedly ran the installer"

printf 'ok: OpenCode agent provision\n'
