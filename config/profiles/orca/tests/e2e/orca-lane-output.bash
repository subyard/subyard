# shellcheck shell=bash
# Print the last 40 lines of captured command output on a lane failure. The fixture uses
# synthetic identities, yet pairing links and lines naming credentials are still redacted.
show_output() {
  local path
  for path; do
    [ -f "$path" ] || continue
    python3 - "$path" <<'PY_LANE_OUTPUT'
import pathlib
import re
import sys

path = pathlib.Path(sys.argv[1])
with path.open("rb") as source:
    size = source.seek(0, 2)
    source.seek(max(0, size - 1048576))
    data = source.read()
# Redact whole lines before any truncation, so a cut can never split a secret from its marker.
lines = data.decode(errors="replace").splitlines()
if size > 1048576:
    lines = lines[1:]
redacted = []
for line in lines:
    line = re.sub(r"\x1b\[[0-?]*[ -/]*[@-~]", "", line)
    if re.search(r"(?i)authorization|bearer|pairing|token|secret|password|publicKeyB64|capability", line):
        line = "<redacted>"
    line = re.sub(r"(?i)[a-z][a-z0-9+.-]*://\S+", "<redacted>", line)
    redacted.append(re.sub(r"[A-Za-z0-9_+/=-]{64,}", "<redacted>", line))
for line in redacted[-40:]:
    print(path.name + ": " + line[:512], file=sys.stderr)
PY_LANE_OUTPUT
  done
}

# Read only the service journal and Orca's daemon log before the fixture disappears.
show_orca_runtime_logs() {
  local output="$1"
  shift
  [ -d "$output" ] || return 0
  (
    umask 077
    "$@" timeout --kill-after=2s 10s journalctl -u subyard-orca.service --no-pager -n 40 -o cat \
      >"$output/orca-journal.log" 2>/dev/null || true
    # Keep one extra byte so show_output can detect and drop a partial first line.
    "$@" timeout --kill-after=2s 10s tail -c 1048577 -- /srv/agents/orca/config/orca/logs/daemon.log \
      >"$output/orca-daemon.log" 2>/dev/null || true
  )
  show_output "$output/orca-journal.log" "$output/orca-daemon.log" || true
}
