#!/usr/bin/env bash
# Controller for Orca's declared disposable-host acceptance lanes.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd)"
slot=''
lane=full
while [ "$#" -gt 0 ]; do
  case "$1" in
    --slot) [ "$#" -ge 2 ] || { printf 'acceptance: --slot needs a value\n' >&2; exit 2; }; slot="$2"; shift 2 ;;
    --lane) [ "$#" -ge 2 ] || { printf 'acceptance: --lane needs a value\n' >&2; exit 2; }; lane="$2"; shift 2 ;;
    *) printf 'usage: acceptance.sh --slot N [--lane full|bootstrap|existing-yard|resource|projects|ssh-agent|codex-permissions|codex-approvals|managed-agents|claude-recovery|identity-rename|stuck-recovery]\n' >&2; exit 2 ;;
  esac
done
[[ "$slot" =~ ^[1-9][0-9]*$ ]] || { printf 'acceptance: --slot N is required\n' >&2; exit 2; }
case "$lane" in
  # The default run takes every manifest lane except those marked periodic-only.
  full) mapfile -t lanes < <(jq -r '.checks[] | select(.release) | .id | split("/") | last' \
          "$ROOT/config/profiles/orca/tests/e2e/acceptance-lanes.json") ;;
  bootstrap|existing-yard|resource|projects|ssh-agent|codex-permissions|codex-approvals|managed-agents|claude-recovery|identity-rename|stuck-recovery) lanes=("$lane") ;;
  *) printf 'acceptance: invalid lane: %s\n' "$lane" >&2; exit 2 ;;
esac

runner="$ROOT/dev/agent-e2e.sh"
bootstrap=config/profiles/orca/tests/e2e/orca-bootstrap.sh
resource=config/profiles/orca/tests/e2e/orca-resource.sh
projects=config/profiles/orca/tests/e2e/orca-projects.sh
# Each owner-only lane acquires its own fresh generic singleton baseline.
for lane in "${lanes[@]}"; do
  case "$lane" in
    bootstrap)
      bash "$runner" --slot "$slot" --vm-count 1 --purpose orca-bootstrap --vm 1 -- \
        env SUBYARD_E2E_ORCA_BOOTSTRAP=1 bash "$bootstrap" ;;
    existing-yard)
      bash "$runner" --slot "$slot" --vm-count 1 --purpose orca-bootstrap --vm 1 -- \
        env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_EXISTING_YARD=1 bash "$bootstrap" ;;
    resource)
      bash "$runner" --slot "$slot" --vm-count 1 --purpose orca-resource --vm 1 -- \
        env SUBYARD_E2E_ORCA_RESOURCE=1 bash "$resource" ;;
    projects)
      bash "$runner" --slot "$slot" --vm-count 1 --purpose orca-projects --vm 1 -- \
        env SUBYARD_E2E_ORCA_PROJECTS=1 bash "$projects" ;;
    ssh-agent)
      bash "$runner" --slot "$slot" --vm-count 1 --purpose orca-ssh-agent --vm 1 -- \
        env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_SSH_AGENT=1 bash "$bootstrap" ;;
    codex-approvals)
      bash "$runner" --slot "$slot" --vm-count 1 --purpose codex-approvals --vm 1 -- \
        env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_CODEX_PERMISSIONS=1 \
        SUBYARD_E2E_ORCA_CODEX_APPROVALS_ONLY=1 bash "$bootstrap" ;;
    codex-permissions)
      bash "$runner" --slot "$slot" --vm-count 1 --purpose codex-permissions --vm 1 -- \
        env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_CODEX_PERMISSIONS=1 bash "$bootstrap" ;;
    managed-agents)
      bash "$runner" --slot "$slot" --vm-count 1 --purpose managed-agents --vm 1 -- \
        env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_MANAGED_AGENTS=1 bash "$bootstrap" ;;
    claude-recovery)
      bash "$runner" --slot "$slot" --vm-count 1 --purpose claude-recovery --vm 1 -- \
        env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_MANAGED_AGENTS=1 \
        SUBYARD_E2E_ORCA_CLAUDE_RECOVERY_ONLY=1 bash "$bootstrap" ;;
    stuck-recovery)
      # Published anchor -> published 0.29.0 (stuck) -> candidate through --version.
      bash "$runner" --slot "$slot" --vm-count 1 --purpose orca-bootstrap --vm 1 -- \
        env SUBYARD_E2E_ORCA_BOOTSTRAP=1 SUBYARD_E2E_ORCA_STUCK_RECOVERY=1 \
        SUBYARD_E2E_ORCA_UPGRADE_TARGET=0.29.0 bash "$bootstrap" ;;
    identity-rename)
      bash "$runner" --slot "$slot" --vm-count 1 --purpose orca-identity --vm 1 -- \
        bash config/profiles/orca/tests/e2e/identity-rename.sh ;;
  esac
done
