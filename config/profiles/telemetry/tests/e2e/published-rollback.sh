# shellcheck shell=bash
# Rollback scenario sourced by dev/e2e/published-upgrade.sh on the candidate, before its rollback.
# The candidate and the published release both read telemetry runtime format 2, so enabled
# telemetry needs no preparation: the core lane's rollback, Ready and update after it keep it.
# shellcheck disable=SC2154 # The core lane defines STATE_ROOT.
[ "${BASH_SOURCE[0]}" != "$0" ] || { printf 'published-rollback.sh: run through dev/e2e/published-upgrade.sh\n' >&2; exit 2; }
info 'enabling telemetry before the rollback'
operator_yard profile enable telemetry --yes >"$STATE_ROOT/telemetry-enable.log" 2>&1 \
  || { cat "$STATE_ROOT/telemetry-enable.log" >&2; die 'telemetry did not enable on the candidate'; }
guest test -f /etc/systemd/system/subyard-telemetry.service || die 'enabled telemetry left no collector unit'
ok 'telemetry is enabled for the rollback'
