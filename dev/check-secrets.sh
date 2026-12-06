#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

if ! command -v jq >/dev/null; then
  printf 'Secret scanning requires jq on PATH\n' >&2
  exit 1
fi

if [ "$(git rev-parse --is-shallow-repository)" != false ]; then
  printf 'Secret scanning requires a full Git checkout\n' >&2
  exit 1
fi

gitleaks="$(bash dev/pinned-tool.sh gitleaks)"
# Include merge changes, and print only commit, path, rule and line fingerprints.
"$gitleaks" git --redact=100 --no-banner --ignore-gitleaks-allow \
  --config .gitleaks.toml --report-format json --report-path - \
  --log-opts="--full-history --diff-merges=first-parent --end-of-options ${1:-HEAD} --" . \
  | jq '.[].Fingerprint'
