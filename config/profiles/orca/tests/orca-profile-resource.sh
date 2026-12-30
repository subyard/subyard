#!/usr/bin/env bash
# Host-free contract for the minimal profile-owned Orca lifecycle.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../" && pwd)"
export TMPDIR="${SUBYARD_RUN_TEMP:-/tmp}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
# Mocked guest commands read their stdin like native Incus; an inherited open
# stdin would block them, so the contract never reads the caller's stdin.
exec </dev/null

# shellcheck source=tests/helpers/test-context.sh
. "$ROOT/tests/helpers/test-context.sh"
setup_test_context "$TMP"
if [ "${1:-}" = --prepare-parser-fixture ] || [ "${1:-}" = --startup-binding-fixture ]; then
  export INCUS_PROJECT=subyard-orca-bootstrap-5b9fe2b7ea30
  export YARD_INSTANCE_NAME=yard-orca-bootstrap-5b9fe2b7ea30
fi
# shellcheck source=config/profiles/orca/release.env
. "$ROOT/config/profiles/orca/release.env"
export ORCA_TEST_VERSION="$ORCA_VERSION"
printf 'owner-host\n' >"$SUBYARD_CONFIG_HOME/host-id"
chmod 0600 "$SUBYARD_CONFIG_HOME/host-id"
export HOME="$TMP/home" SUBYARD_NO_AUDIT=1 PATH="$TMP/bin:$PATH"
export ORCA_TEST_LOG="$TMP/commands.log" ORCA_TEST_ROUTE="$TMP/route"
export ORCA_TEST_CAPTURE="$TMP/capture" ORCA_TEST_GUEST="$TMP/guest"
export ORCA_TEST_STAGE_COUNTER="$TMP/stage-counter"
export ORCA_TEST_PUSH_COUNTER="$TMP/push-counter"
export ORCA_TEST_SERVICE="$TMP/service" ORCA_TEST_INGRESS="$TMP/ingress"
export ORCA_TEST_CLEANUP_FAILED="$TMP/cleanup-failed"
mkdir -p "$HOME" "$TMP/bin" "$ORCA_TEST_CAPTURE" "$ORCA_TEST_GUEST/tmp"
touch "$ORCA_TEST_GUEST/tmp/unrelated"
cp "$ROOT/config/profiles/orca/tests/daemon-manager-fixture.bash" "$TMP/daemon-manager-fixture.bash"

cat >"$TMP/bin/incus" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
state_root="$(cd "$(dirname "$0")/.." && pwd)"
log="$state_root/commands.log"
route="$state_root/route"
capture="$state_root/capture"
guest="$state_root/guest"
stage_counter_file="$state_root/stage-counter"
push_counter_file="$state_root/push-counter"
service="$state_root/service"
ingress="$state_root/ingress"
cleanup_failed="$state_root/cleanup-failed"
[ -n "${ORCA_MOCK_GUEST_STEP:-}" ] || printf '%s\n' "$*" >> "$log"
# Synthetic saved Claude chat reset: chat-dirty holds the service invocation in which a reset
# was attempted; chat-reset-needed makes the next pass reset a chat in the running Orca.
chat_reset_pass() {
  local runtime
  runtime="$(cat "$state_root/invocation" 2>/dev/null || printf 1)"
  if [ -e "$state_root/chat-state-unreadable" ]; then
    # Recovery: the rewritten state treats the running Orca as dirty.
    rm -f "$state_root/chat-state-unreadable"
    printf '%s\n' "$runtime" >"$state_root/chat-dirty"
  fi
  if [ -e "$state_root/chat-reset-needed" ]; then
    printf '%s\n' "$runtime" >"$state_root/chat-dirty"
    [ -e "$state_root/chat-reset-recurs" ] || rm -f "$state_root/chat-reset-needed"
  fi
  if [ -e "$state_root/chat-dirty" ] && [ "$(cat "$state_root/chat-dirty")" != "$runtime" ] &&
    [ ! -e "$state_root/chat-reset-incomplete" ]; then
    rm -f "$state_root/chat-dirty"
  fi
}
chat_reset_state() {
  local runtime
  runtime="$(cat "$state_root/invocation" 2>/dev/null || printf 1)"
  if [ -e "$state_root/chat-state-unreadable" ]; then
    printf unreadable
  elif [ -e "$state_root/chat-dirty" ] && [ "$(cat "$state_root/chat-dirty")" = "$runtime" ]; then
    printf restart-pending
  elif [ -e "$state_root/chat-dirty" ] || [ -e "$state_root/chat-reset-incomplete" ] ||
    [ -e "$state_root/chat-reset-needed" ]; then
    printf incomplete
  else
    printf complete
  fi
}
case "${1:-}" in
  info) [ -z "${2:-}" ] || [ ! -e "$state_root/missing-yard" ] ;;
  list) [ ! -e "$state_root/fail-list" ] || exit 1
    if [ -e "$state_root/yard-stopped" ]; then printf '%s,STOPPED\n' "$2"; else printf '%s,RUNNING\n' "$2"; fi ;;
  file) exit 1 ;;
  query)
    if [ "$2" = '/1.0/instances?recursion=1&all-projects=true' ]; then
      [ ! -e "$state_root/fail-instances" ] || exit 1
      status=Running; [ ! -e "$state_root/yard-stopped" ] || status=Stopped
      if [ -e "$state_root/missing-yard" ]; then printf '[]\n'
      else printf '[{"project":"%s","name":"%s","status":"%s"}]\n' "$INCUS_PROJECT" "$YARD_INSTANCE_NAME" "$status"; fi
      exit 0
    fi
    # Like Incus, a missing yard has no device map. Chosen reads of the map can fail.
    [ ! -e "$state_root/missing-yard" ] || exit 1
    [ ! -e "$state_root/fail-device-list" ] || exit 1
    [ ! -e "$state_root/fail-device-list-started" ] || [ ! -e "$service" ] || exit 1
    if [ -e "$state_root/fail-device-list-calls" ]; then
      calls="$(( $(cat "$state_root/device-list-count" 2>/dev/null || printf 0) + 1 ))"
      printf '%s\n' "$calls" >"$state_root/device-list-count"
      ! grep -qx "$calls" "$state_root/fail-device-list-calls" || exit 1
    fi
    if [ -f "$route" ]; then
      printf '{"devices":{"orca-server":{"type":"proxy","bind":"host","listen":"%s","connect":"%s"}}}\n' \
        "$(sed -n '1p' "$route")" "$(sed -n '2p' "$route")"
    else printf '{"devices":{}}\n'; fi
    ;;
  config)
    if [ "${2:-}" = get ]; then
      # Chosen reads of one key fail with Incus's own transport status.
      if [ -e "$state_root/fail-config-get-${4:-}" ]; then
        calls="$(( $(cat "$state_root/config-get-count-${4:-}" 2>/dev/null || printf 0) + 1 ))"
        printf '%s\n' "$calls" >"$state_root/config-get-count-${4:-}"
        ! grep -qx "$calls" "$state_root/fail-config-get-${4:-}" || exit 255
      fi
      [ ! -f "$state_root/config-${4:-}" ] || cat "$state_root/config-${4:-}"
      exit 0
    elif [ "${2:-}" = set ]; then
      printf '%s' "${5:-}" > "$state_root/config-${4:-}"
      exit 0
    elif [ "${2:-}" = unset ]; then
      rm -f -- "$state_root/config-${4:-}"
      exit 0
    fi
    case "${2:-} ${3:-}" in
      'device add')
        [ ! -e "$state_root/fail-route" ] || exit 1
        listen= connect=
        for argument in "$@"; do
          case "$argument" in
            listen=*) listen="${argument#listen=}" ;;
            connect=*) connect="${argument#connect=}" ;;
          esac
        done
        printf '%s\n%s\n' "$listen" "$connect" > "$route"
        ;;
      'device remove') [ -e "$state_root/ignore-remove" ] || rm -f "$route" ;;
    esac
    ;;
  exec)
    # A guest step of the runtime apply: run the step itself and map its failure
    # to 200 as the guest wrapper does. An injected transport error never runs it.
    args=("$@")
    for separator in "${!args[@]}"; do [ "${args[$separator]}" = -- ] && break; done
    command=("${args[@]:$((separator + 1))}")
    if [ "${command[4]:-}" = subyard-install-file ]; then
      [ "${args[$((separator - 1))]}" = --mode=non-interactive ]
      [ "${command[*]:0:3}" = 'sh -eu -c' ]
      push_counter="$(cat "$push_counter_file" 2>/dev/null || printf 0)"
      printf '%s\n' "$((push_counter + 1))" >"$push_counter_file"
      guest_path="${command[5]}"
      target="$guest$guest_path"
      if [ -e "$state_root/fail-push" ]; then
        printf 'injected push failure for %s\n' "$guest_path" >&2
        exit 1
      fi
      command[5]="$target"
      (umask 077; "${command[@]}")
      case "$guest_path" in
        */orca-ingress|*/subyard-orca-ingress) cp -p "$target" "$capture/orca-ingress" ;;
        */orca-capture-ready|*/subyard-orca-capture-ready)
          cp -p "$target" "$capture/orca-capture-ready"
          ;;
        */orca-sync|*/subyard-orca-sync) cp -p "$target" "$capture/orca-sync" ;;
        */subyard-orca.service) cp -p "$target" "$capture/subyard-orca.service" ;;
      esac
      exit 0
    fi
    if [ "${args[$((separator + 1))]:-}" = sh ] && [ "${args[$((separator + 4))]:-}" = subyard-orca-guest-step ]; then
      if [ -e "$state_root/fail-guest-transport" ]; then
        printf 'Error: injected Incus transport failure\n' >&2
        exit 1
      fi
      # Chosen native catalog reads fail in the transport with Incus's own status.
      if [ -e "$state_root/transport-owner-host-calls" ] && [[ " $* " == *' /usr/bin/python3 -I -B - owner-host '* ]]; then
        calls="$(( $(cat "$state_root/owner-host-count" 2>/dev/null || printf 0) + 1 ))"
        printf '%s\n' "$calls" >"$state_root/owner-host-count"
        if grep -qx "$calls" "$state_root/transport-owner-host-calls"; then
          cat >/dev/null
          printf 'Error: injected Incus transport failure\n' >&2
          exit 255
        fi
      fi
      if ! ORCA_MOCK_GUEST_STEP=1 "$0" "${args[@]:0:$((separator + 1))}" "${args[@]:$((separator + 5))}"; then
        # A failed guest command whose stderr does not end with a newline.
        [ ! -e "$state_root/guest-stderr-no-newline" ] || printf 'partial guest output' >&2
        exit 200
      fi
      exit 0
    fi
    if [ -e "$state_root/drain-exec-stdin" ]; then
      # Native Incus forwards stdin even when the guest command does not read it.
      # Explicit script execution keeps its intended script input.
      case " $* " in *' bash -s'*|*' /usr/bin/python3 -I -B - '*) ;; *) cat >/dev/null ;; esac
    fi
    case " $* " in
      *' bash -se -- orca-link-check '*)
        # The fixed-path symbolic link refusal of an apply, under the guest root.
        arguments=("$@")
        for index in "${!arguments[@]}"; do
          [ "${arguments[$index]}" = -- ] && command=("${arguments[@]:$((index + 1))}")
        done
        for index in "${!command[@]}"; do
          case "${command[$index]}" in /*) command[$index]="$guest${command[$index]}" ;; esac
        done
        /bin/bash -se -- "${command[@]}"
        ;;
      *' bash -se -- orca-remove-inspect '*|*' bash -se -- orca-remove-apply '*)
        # Fixed absolute Orca paths under the guest root, against a small model
        # of systemd units whose files and activity are separate.
        arguments=("$@")
        for index in "${!arguments[@]}"; do
          [ "${arguments[$index]}" = -- ] && command=("${arguments[@]:$((index + 1))}")
        done
        for index in "${!command[@]}"; do
          case "${command[$index]}" in /*) command[$index]="$guest${command[$index]}" ;; esac
        done
        export ORCA_TEST_STATE_ROOT="$state_root" ORCA_TEST_SERVICE_FILE="$service" ORCA_TEST_GUEST_ROOT="$guest"
        systemctl() {
          local root="$ORCA_TEST_STATE_ROOT"
          printf 'remove systemctl %s\n' "$*" >>"$root/commands.log"
          [ ! -e "$root/fail-remove-systemd" ] || return 1
          case "$*" in
            daemon-reload) return 0 ;;
            *' --property=Id --value')
              # A unit path that is a symbolic link names the unit it points to.
              if [ -L "$ORCA_TEST_GUEST_ROOT/etc/systemd/system/$2" ]; then
                basename "$(readlink "$ORCA_TEST_GUEST_ROOT/etc/systemd/system/$2")"
              else printf '%s\n' "$2"; fi ;;
            *' --property=ActiveState --value')
              ! grep -qx "$2" "$root/fail-remove-active-query" 2>/dev/null || return 1
              case "$2" in
                subyard-orca.service) if [ -f "$ORCA_TEST_SERVICE_FILE" ]; then printf 'active\n'; else printf 'inactive\n'; fi ;;
                subyard-orca-discovery.timer) if [ -f "$root/discovery-active" ]; then printf 'active\n'; else printf 'inactive\n'; fi ;;
                *) printf 'inactive\n' ;;
              esac ;;
            *' --property=UnitFileState --value')
              case "$2" in
                subyard-orca.service)
                  if [ -f "$ORCA_TEST_GUEST_ROOT/etc/systemd/system/$2" ] && [ ! -e "$root/main-disabled" ]; then printf 'enabled\n'; else printf '\n'; fi ;;
                subyard-orca-discovery.timer) if [ -f "$root/discovery-enabled" ]; then printf 'enabled\n'; else printf '\n'; fi ;;
                *) printf '\n' ;;
              esac ;;
            'stop '*)
              case "$2" in
                subyard-orca.service)
                  [ ! -e "$root/fail-remove-stop" ] || return 1
                  # The unit's own stop removes its owned ingress guard.
                  rm -f "$ORCA_TEST_SERVICE_FILE"
                  [ "$(cat "$root/nft-mode" 2>/dev/null)" = foreign ] || [ -e "$root/keep-ingress-on-stop" ] || rm -f "$root/ingress" ;;
                subyard-orca-discovery.timer) rm -f "$root/discovery-active" ;;
              esac ;;
            'disable '*)
              # Disabling a unit whose file is gone fails, as systemd does.
              [ -f "$ORCA_TEST_GUEST_ROOT/etc/systemd/system/$2" ] || return 1
              [ ! -e "$root/fail-remove-disable" ] || return 1
              case "$2" in
                subyard-orca.service) touch "$root/main-disabled" ;;
                subyard-orca-discovery.timer) rm -f "$root/discovery-enabled" ;;
              esac ;;
            *) return 1 ;;
          esac
        }
        export -f systemctl
        /bin/bash -se -- "${command[@]}"
        ;;
      *' bash -se -- dev list '*|*' bash -se -- dev stop '*)
        . "$state_root/daemon-manager-fixture.bash"
        daemon_manager_fixture "$state_root" "${*: -1}"
        ;;
      *' bash -se -- subyard-orca.service '*)
        if [ -e "$state_root/service-pids" ]; then
          . "$state_root/daemon-manager-fixture.bash"
          service_scan_fixture "$state_root"
          exit
        fi
        cat >/dev/null
        [ ! -e "$state_root/fail-service-scan" ] || exit 1
        if [ -e "$state_root/daemon-in-service" ]; then printf service; else printf absent; fi ;;
      *' systemctl show user@1234.service --property=ActiveState --value '*)
        [ ! -e "$state_root/fail-manager-state" ] || exit 1
        if [ -e "$state_root/no-user-manager" ]; then printf 'inactive\n'; else printf 'active\n'; fi ;;
      *' test -e /etc/systemd/system/subyard-orca.service '*)
        [ ! -e "$state_root/no-orca-unit" ] ;;
      *' test -f /etc/systemd/system/subyard-orca.service '*)
        [ ! -e "$state_root/no-orca-unit" ] && [ -f "$guest/etc/systemd/system/subyard-orca.service" ] ;;
      *' cat /etc/systemd/system/subyard-orca.service '*)
        cat "$guest/etc/systemd/system/subyard-orca.service" ;;
      *' systemctl show subyard-orca.service --property=NeedDaemonReload --value '*)
        if [ -e "$state_root/need-daemon-reload" ]; then printf 'yes\n'; else printf 'no\n'; fi ;;
      *' grep -Eq '*'/etc/systemd/system/subyard-orca.service '*)
        [ ! -e "$state_root/legacy-unit-ordering" ] ;;
      *' id -u dev '*) printf '1234\n' ;;
      *' loginctl show-user dev --property=Linger --value '*)
        if [ -e "$state_root/linger" ]; then printf 'yes\n'; else printf 'no\n'; fi ;;
      *' loginctl enable-linger dev '*)
        [ ! -e "$state_root/fail-linger" ] || exit 1
        [ -e "$state_root/ignore-linger" ] || touch "$state_root/linger" ;;
      *' bash -se -- /usr/local/libexec/subyard/orca-contract.sha256 '*)
        arguments=("$@")
        for index in "${!arguments[@]}"; do
          [ "${arguments[$index]}" = -- ] && command=("${arguments[@]:$((index + 1))}")
        done
        mapped=("$guest${command[0]}" "${command[1]}")
        for source in "${command[@]:2}"; do mapped+=("$guest$source"); done
        /bin/bash -se -- "${mapped[@]}"
        ;;
      *' bash -se ')
        dpkg-query() {
          [ "${*: -1}" != dbus-user-session ] || [ ! -e "$ORCA_TEST_MANAGER_ROOT/missing-dbus" ] || return 1
          printf 'install ok installed'
        }
        export ORCA_TEST_MANAGER_ROOT="$state_root"
        export -f dpkg-query
        /bin/bash -se
        ;;
      *' apt-get install -y -qq dbus-user-session '*) rm -f "$state_root/missing-dbus" ;;
      *' bash -se -- '*'orca-registration.sha256'*)
        arguments=("$@")
        command=()
        for index in "${!arguments[@]}"; do
          [ "${arguments[$index]}" = -- ] && command=("${arguments[@]:$((index + 1))}")
        done
        mapped=()
        if [[ "${command[0]}" = /tmp/subyard-orca.* ]]; then
          for index in 0 1 2 3 4; do mapped+=("$guest${command[$index]}"); done
          mapped+=("${command[5]}" "$guest${command[6]}" "$guest${command[7]}")
          mapped+=("$guest${command[8]}" "$guest${command[9]}" "$guest${command[10]}" "$guest${command[11]}")
        else
          mapped+=("${command[0]}")
          for index in 1 2 3 4 5 6 7 8 9 10 11; do mapped+=("$guest${command[$index]}"); done
          # The shared fixed-path list follows its count; component names stay.
          for argument in "${command[@]:12}"; do
            case "$argument" in /*) mapped+=("$guest$argument") ;; *) mapped+=("$argument") ;; esac
          done
        fi
        export ORCA_TEST_GUEST_ROOT="$guest" ORCA_TEST_STATE_ROOT="$state_root"
        stat() {
          if [ "${1:-}" = -c ] && { [ "${2:-}" = %u ] || [ "${2:-}" = %g ]; }; then
            printf '0\n'
          else
            command stat "$@"
          fi
        }
        chown() { :; }
        mv() {
          local target="${!#}"
          if [ -e "$ORCA_TEST_STATE_ROOT/fail-registration-marker" ] &&
            [[ "$target" = "$ORCA_TEST_GUEST_ROOT/usr/local/libexec/subyard/orca-registration.sha256" ]]; then
            return 1
          fi
          command mv "$@"
        }
        systemctl() {
          if [ "${1:-}" = is-enabled ] && [[ "${*: -1}" = *subyard-orca-discovery.timer ]]; then
            [ -f "$ORCA_TEST_STATE_ROOT/discovery-enabled" ]
          else return 0; fi
        }
        export -f stat chown mv systemctl
        /bin/bash -se -- "${mapped[@]}"
        ;;
      *' test -x /usr/local/libexec/subyard/projects-changed '*)
        [ ! -e "$state_root/missing-dispatcher" ]
        ;;
      *' runuser -u dev -- /usr/local/libexec/subyard/projects-changed.d/orca '*|*' runuser -u dev -- env SUBYARD_ORCA_REGISTRATION_SCOPE='*' /usr/local/libexec/subyard/projects-changed.d/orca '*)
        [ ! -e "$state_root/project-sync-fail" ] || exit 1
        rm -f "$state_root/codex-defaults-drift"
        chat_reset_pass
        ;;
      *' runuser -u dev -- bash -c '*)
        arguments=("$@")
        for index in "${!arguments[@]}"; do
          if [ "${arguments[$index]}" = bash ] && [ "${arguments[$((index + 1))]:-}" = -c ]; then
            script="${arguments[$((index + 2))]}"
            target="$guest${arguments[$((index + 4))]}"
            operation="${arguments[$((index + 5))]:-}"
            mkdir -p "${target%/*}"
            case "$script" in
              *mktemp*'ln -T'*)
                [ ! -e "$state_root/fail-mobile-request" ] || exit 1
                bash -c "$script" _ "$target" "$operation"
                [ ! -e "$state_root/signal-mobile-request" ] || kill -TERM "$PPID"
                [ ! -e "$state_root/fail-after-mobile-request" ] || exit 1
                ;;
              *) bash -c "$script" _ "$target" "$operation" ;;
            esac
            exit
          fi
        done
        exit 1
        ;;
      *' runuser -u dev -- rm -f -- /srv/agents/orca/ready.json.mobile-request '*)
        rm -f "$guest${*: -1}"
        ;;
      *' /usr/bin/python3 -B /usr/local/libexec/subyard/orca-registration/settings.py --check '*)
        # A helper from before the chat reset prints nothing.
        [ ! -e "$state_root/chat-check-silent" ] || exit 0
        launch=ready
        [ ! -e "$state_root/codex-defaults-drift" ] || launch=unready
        reset="$(chat_reset_state)"
        printf 'launch=%s reset=%s\n' "$launch" "$reset"
        [ "$reset" != restart-pending ] || exit 3
        [ "$launch" = ready ]
        ;;
      *' /usr/bin/python3 -B /usr/local/libexec/subyard/orca-registration/settings.py --reset-chats '*)
        chat_reset_pass
        ;;
      *' /usr/bin/python3 -B /usr/local/libexec/subyard/orca-registration/settings.py '*)
        rm -f "$state_root/codex-defaults-drift"
        # A chat needing a reset appears after the plan, between the native guard and this pass.
        [ ! -e "$state_root/chat-reset-during-apply" ] || mv "$state_root/chat-reset-during-apply" "$state_root/chat-reset-needed"
        chat_reset_pass
        ;;
      *' mktemp -d /tmp/subyard-orca.XXXXXX '*)
        if [ -e "$state_root/forge-guest-record" ]; then
          # Guest output that imitates the typed record, then an unsafe path.
          printf 'subyard-profile-runtime-diagnostic-v1 apply yard-local\n' >&2
          printf 'subyard-profile-runtime-diagnostic-v1 0123456789abcdef0123456789abcdef apply yard-local\n' >&2
          printf '/tmp/../subyard-orca.escape\n'
          exit 0
        fi
        if [ -e "$state_root/unsafe-guest-tmp" ]; then
          printf '/tmp/../subyard-orca.escape\n'
          exit 0
        fi
        counter="$(cat "$stage_counter_file" 2>/dev/null || printf 0)"
        counter=$((counter + 1))
        printf '%s\n' "$counter" >"$stage_counter_file"
        guest_path="$(printf '/tmp/subyard-orca.%06d' "$counter")"
        mkdir "$guest$guest_path"
        printf '%s\n' "$guest_path"
        ;;
      *' rm -rf -- /tmp/subyard-orca.'*)
        guest_path="${*: -1}"
        case "$guest_path" in
          /tmp/subyard-orca.[0-9][0-9][0-9][0-9][0-9][0-9])
            if [ -e "$state_root/fail-cleanup-once" ] &&
              [ ! -e "$cleanup_failed" ]; then
              touch "$cleanup_failed"
              exit 1
            fi
            rm -rf -- "$guest$guest_path"
            ;;
          *) exit 1 ;;
        esac
        ;;
      *' cmp -s /tmp/subyard-orca.'*)
        source_path="${*: -2:1}"
        target_path="${*: -1}"
        cmp -s "$guest$source_path" "$guest$target_path"
        ;;
      *' install -m '*' /tmp/subyard-orca.'*)
        mode="${*: -3:1}"
        source_path="${*: -2:1}"
        target_path="${*: -1}"
        install -D -m "$mode" \
          "$guest$source_path" "$guest$target_path"
        ;;
      # Its text, which guards the package work, has an rm of its own mark.
      *' subyard-guest-work apt-get update -qq ') ;;
      *' rm '*|*' rm -'*)
        printf 'unexpected destructive guest command: %s\n' "$*" >&2
        exit 1
        ;;
      *' systemctl show -p InvocationID --value subyard-orca.service '*)
        printf '%032x\n' "$(cat "$state_root/invocation" 2>/dev/null || printf 1)"
        ;;
      *' systemctl is-active --quiet subyard-orca.service '*)
        [ -f "$service" ]
        ;;
      *' systemctl enable subyard-orca.service '*) rm -f "$state_root/main-disabled" ;;
      *' systemctl show -p UnitFileState --value subyard-orca.service '*)
        if [ -e "$state_root/service-absent" ]; then printf '\n'
        elif [ -e "$state_root/service-disabled" ]; then printf 'disabled\n'
        else printf 'enabled\n'; fi ;;
      *' systemctl enable --now subyard-orca-discovery.timer '*)
        touch "$state_root/discovery-enabled" "$state_root/discovery-active"
        ;;
      *' systemctl is-enabled --quiet subyard-orca-discovery.timer '*)
        [ -f "$state_root/discovery-enabled" ]
        ;;
      *' systemctl is-active --quiet subyard-orca-discovery.timer '*)
        [ -f "$state_root/discovery-active" ]
        ;;
      *' systemctl is-active --quiet subyard-orca-discovery.service '*) exit 1 ;;
      *' systemctl start subyard-orca-discovery.timer '*) touch "$state_root/discovery-active" ;;
      *' systemctl stop subyard-orca-discovery.timer '*) rm -f "$state_root/discovery-active" ;;
      *' systemctl start subyard-orca.service '*|*' systemctl restart subyard-orca.service '*)
        [ ! -e "$state_root/fail-restart" ] || exit 1
        invocation="$(cat "$state_root/invocation" 2>/dev/null || printf 1)"
        printf '%s\n' "$((invocation+1))" > "$state_root/invocation"
        touch "$service" "$ingress"
        ready="$guest/srv/agents/orca/ready.json"
        mkdir -p "${ready%/*}"
        "$guest/usr/local/libexec/subyard/orca-capture-ready" "$ready" \
          "$state_root/bin/orca-ide" serve --port 6768 --pairing-address fixture:17678 --json
        ;;
      *' systemctl disable --now subyard-orca.service '*)
        rm -f "$service" "$ingress"
        ;;
      *' /usr/local/libexec/subyard/orca-ingress down '*)
        rm -f "$ingress"
        ;;
      *' dpkg --print-architecture '*) printf 'amd64\n' ;;
      *' dpkg-query -W '*orca-ide*) printf '%s\n' "$ORCA_TEST_VERSION" ;;
      *' nft list chain inet subyard_orca input '*)
        nft list chain inet subyard_orca input
        ;;
      *' jq -e '*|*' jq -er '*)
        [ ! -e "$state_root/fail-service-ready" ] || exit 1
        arguments=("$@")
        command=()
        for index in "${!arguments[@]}"; do
          [ "${arguments[$index]}" = -- ] && command=("${arguments[@]:$((index + 1))}")
        done
        for index in "${!command[@]}"; do
          case "${command[$index]}" in
            /srv/agents/orca/*) command[$index]="$guest${command[$index]}" ;;
          esac
        done
        "${command[@]}"
        ;;
      *' /usr/bin/python3 -I -B - owner-host ')
        source="$(cat)"
        if [ -n "${ORCA_TEST_NATIVE_WORKSPACES:-}" ]; then
          source="${source//\/srv\/workspaces/$ORCA_TEST_NATIVE_WORKSPACES}"
          source="${source//\/srv\/agents\/orca/$ORCA_TEST_NATIVE_STATE}"
          printf '%s\n' "$source" | /usr/bin/python3 -I -B - owner-host
          exit $?
        fi
        [ ! -e "$state_root/project-counts-fail" ] || exit 1
        printf '%s\n' '{"ready":true,"settled":true,"registered":2,"total":2,"errors":[],"warnings":[],"scopeDigest":"0000000000000000000000000000000000000000000000000000000000000001","catalogDigest":"0000000000000000000000000000000000000000000000000000000000000002"}'
        ;;
      *' /usr/bin/python3 -B /usr/local/libexec/subyard/orca-registration/main.py status --host-name owner-host ')
        if [ -e "$state_root/project-counts-fail" ]; then
          exit 1
        elif [ -e "$state_root/project-cleanup-pending" ]; then
          printf '%s\n' '{"ready":false,"settled":false,"registered":2,"total":2,"errors":[],"warnings":[],"cleanup":[{"path":"/srv/workspaces/removed/src","reason":"session tabs are retained","nextAction":"Inspect retained sessions, then retry Orca sync"}]}'
          exit 1
        elif [ -e "$state_root/project-report.json" ]; then
          cat "$state_root/project-report.json"
          exit 1
        elif [ -e "$state_root/project-counts-drift" ]; then
          printf '%s\n' '{"ready":false,"settled":false,"registered":1,"total":2,"errors":["nested checkout has the wrong group"],"warnings":[],"scopeDigest":"0000000000000000000000000000000000000000000000000000000000000001","catalogDigest":"0000000000000000000000000000000000000000000000000000000000000002"}'
          exit 1
        else
          printf '%s\n' '{"ready":true,"settled":true,"registered":2,"total":2,"errors":[],"warnings":[],"scopeDigest":"0000000000000000000000000000000000000000000000000000000000000001","catalogDigest":"0000000000000000000000000000000000000000000000000000000000000002"}'
        fi
        ;;
    esac
    ;;
esac
MOCK

cat >"$TMP/bin/nft" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
state_root="$(cd "$(dirname "$0")/.." && pwd)"
printf 'nft %s\n' "$*" >>"$state_root/commands.log"
case "${1:-} ${2:-}" in
  'list table')
    [ -f "$state_root/ingress" ] || exit 1
    printf 'table inet subyard_orca {\n'
    # An interrupted creation leaves the table without its input chain.
    [ -e "$state_root/nft-no-chain" ] || printf '\tchain input {\n\t}\n'
    printf '}\n' ;;
  'list tables')
    [ ! -e "$state_root/fail-nft-list" ] || exit 1
    [ ! -f "$state_root/ingress" ] || printf 'table inet subyard_orca\n' ;;
  'list chain')
    [ -f "$state_root/ingress" ] && [ ! -e "$state_root/nft-no-chain" ] || exit 1
    mode="$(cat "$state_root/nft-mode" 2>/dev/null || printf owned)"
    # A finite stream larger than the pipe buffer exposes early-closing readers.
    python3 - "$mode" <<'PY'
import os
import signal
import sys

signal.signal(signal.SIGPIPE, signal.SIG_DFL)
marker = "foreign" if sys.argv[1] == "foreign" else "subyard-orca-managed"
os.write(1, f'chain input {{ comment "{marker}"; }}\n'.encode())
for _ in range(64):
    os.write(1, b"# trailing rules\n" * 4096)
PY
    [ "$mode" != error ] || exit 42
    ;;
  'delete table') [ ! -e "$state_root/fail-nft-delete" ] || exit 1; rm -f "$state_root/ingress" ;;
  'add table') touch "$state_root/ingress" ;;
esac
MOCK

cat >"$TMP/bin/tailscale" <<'MOCK'
#!/usr/bin/env bash
[ "${1:-} ${2:-}" = 'ip -4' ] && printf '100.64.1.20\n'
MOCK

cat >"$TMP/bin/getent" <<'MOCK'
#!/usr/bin/env bash
[ "${1:-}" = ahostsv4 ] && printf '100.64.1.20 STREAM %s\n' "${2:-}"
MOCK

cat >"$TMP/bin/ip" <<'MOCK'
#!/usr/bin/env bash
printf 'tailscale0 UP 100.64.1.20/32\n'
MOCK

cat >"$TMP/bin/ss" <<'MOCK'
#!/usr/bin/env bash
[ ! -e "$(dirname "$0")/../port-occupied" ] || printf 'LISTEN 0 5 127.0.0.1:17678 0.0.0.0:*\n'
exit 0
MOCK

cat >"$TMP/bin/curl" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
state_root="$(cd "$(dirname "$0")/.." && pwd)"
printf 'curl %s\n' "$*" >> "$state_root/commands.log"
out='' speed='' seconds='' resume='' forbidden=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o|--output) out="$2"; shift 2 ;;
    --speed-limit) speed="$2"; shift 2 ;;
    --speed-time) seconds="$2"; shift 2 ;;
    --continue-at|-C) resume="$2"; shift 2 ;;
    --max-time|--retry|--retry-max-time) forbidden=1; shift 2 ;;
    *) shift ;;
  esac
done
if [ -n "$out" ] && [ "$out" != /dev/null ]; then
  [ "$speed:$seconds:$resume:$forbidden" = '1024:120:-:0' ] || exit 91
  if [ ! -s "$out" ]; then
    printf 'partial' > "$out"
    exit 28
  fi
  [ "$(cat "$out")" = partial ] || exit 92
  printf ' complete\n' >> "$out"
fi
MOCK

cat >"$TMP/bin/orca-ide" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
state_root="$(cd "$(dirname "$0")/.." && pwd)"
mobile=0
for argument in "$@"; do
  [ "$argument" = --mobile-pairing ] && mobile=$((mobile + 1))
done
printf 'orca-ide mobile=%s args=%s\n' "$mobile" "$*" >> "$state_root/commands.log"
[ ! -e "$state_root/fail-orca-cli" ] || exit 1
if [ -e "$state_root/unready-orca" ]; then
  printf '%s\n' '{}'
  exit 0
fi
scope=runtime
[ "$mobile" -eq 0 ] || scope=mobile
[ ! -e "$state_root/wrong-pairing-scope" ] || scope=runtime
printf '{"type":"orca_server_ready","schemaVersion":1,"pairing":{"available":true,"scope":"%s","url":"orca://pair?code=%s-fixture"}}\n' \
  "$scope" "$scope"
MOCK

cat >"$TMP/bin/sleep" <<'MOCK'
#!/usr/bin/env bash
exit 0
MOCK
chmod 0755 "$TMP/bin/"*

# Exercise the real artifact downloader, including its checksum after a resumed stall.
(
  # shellcheck source=scripts/lib/download.sh
  . "$ROOT/scripts/lib/download.sh"
  # shellcheck disable=SC1090
  . <(awk '/^download_release\(\) \{/ { copy=1 } copy { print }
    copy && /^\}$/ { exit } END { if (!copy) exit 1 }' "$ROOT/config/profiles/orca/resources/orca/handler.sh")
  info() { :; }
  die() { fail "$*"; }
  export TMPDIR="$TMP" PATH="$TMP/bin:$PATH"
  export ORCA_RELEASE_URL=https://example.invalid/orca.deb
  export ORCA_RELEASE_SHA256
  ORCA_RELEASE_SHA256="$(printf 'partial complete\n' | sha256sum | cut -d' ' -f1)"
  download_release
  printf 'partial complete\n' | cmp - "$ORCA_ARTIFACT"
)
printf 'ok: Orca artifact stalls then resumes without a total deadline\n'

sources="$TMP/sources.list.d"
mkdir "$sources"
guard="$ROOT/config/profiles/orca/resources/orca/apt-source.bash"
(
  # shellcheck disable=SC1090 # Exercise the production installer at the package boundary.
  . <(awk '/^install_release\(\) \{/ { copy=1 } copy { print }
    copy && /^\}$/ { exit } END { if (!copy) exit 1 }' "$ROOT/config/profiles/orca/resources/orca/handler.sh")
  RESOURCE_DIR="${guard%/*}" ORCA_ARTIFACT=orca.deb
  ok() { :; }
  die() { fail "$*"; }
  download_release() { :; }
  svc_install_file() { :; }
  # shellcheck disable=SC2034 # The sourced installer reads the prefix.
  subyard_guest_work_prefix() { SUBYARD_GUEST_WORK=(guest-work); }
  release_ready() { [ -e "$TMP/orca-package-installed" ]; }
  yexec() {
    case "$*" in
      'bash -se') bash -se -- "$sources" ;;
      *'apt-get install'*)
        grep -q '^#' "$sources/orca-ide.sources" && ! grep -q '^[^#]' "$sources/orca-ide.sources" \
          || fail 'Orca install did not reserve a comment-only APT source for interrupted package recovery'
        touch "$TMP/orca-package-installed" ;;
    esac
  }
  install_release
)
printf '# operator\n' >"$sources/orca-ide.sources"
bash "$guard" "$sources"
grep -Fxq '# operator' "$sources/orca-ide.sources" || fail 'Orca install replaced an existing APT source'

run_orca() {
  # Exercise the physical adapter contract in isolation. Native CLI bootstrap,
  # confirmation and init composition have separate CLI and real-host coverage.
  local verb="$1" assessment action argument
  shift
  local -a arguments=()
  for argument in "$@"; do
    [ "$argument" = --yes ] || arguments+=("$argument")
  done
  assessment="$(ORCA_ADVERTISE_HOST="${ORCA_TEST_ADVERTISE:-owner.example-tailnet.ts.net}" \
    ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" "$verb" "${arguments[@]}")" || return
  action="$(jq -er '.action' <<<"$assessment")" || return
  ORCA_ADVERTISE_HOST="${ORCA_TEST_ADVERTISE:-owner.example-tailnet.ts.net}" \
    ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION="$action" \
    SUBYARD_RESOURCE_BINDING="$(jq -r '.binding // ""' <<<"$assessment")" \
    SUBYARD_RESOURCE_STEPS="$(jq -c 'if .steps then .steps else empty end' <<<"$assessment")" \
    SUBYARD_OPERATION_ID=orca-handler-test \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" "$verb" "${arguments[@]}" || return
  if [ "$(jq -r .schema <<<"$assessment")" = yard.resource-action-assessment.v2 ]; then
    local verified
    verified="$(ORCA_ADVERTISE_HOST="${ORCA_TEST_ADVERTISE:-owner.example-tailnet.ts.net}" ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=verify SUBYARD_RESOURCE_BINDING="$(jq -r .binding <<<"$assessment")" SUBYARD_RESOURCE_STEPS="$(jq -c .steps <<<"$assessment")" "$ROOT/config/profiles/orca/resources/orca/handler.sh" "$verb" "${arguments[@]}")" || return
    jq -e '.changed == false and all(.steps[]; .observed == .desired and .decision == "skip")' <<<"$verified" >/dev/null \
      || fail 'native Orca verifier did not prove stopped/absent exact targets'
    [ "$(jq -r .binding <<<"$assessment")" = "$(jq -r .binding <<<"$verified")" ] \
      || fail 'native Orca verifier changed desired/target scope'
  fi
}

assert_down() {
  [ ! -e "$ORCA_TEST_ROUTE" ] || fail "$1 left the owned route attached"
  [ ! -e "$ORCA_TEST_SERVICE" ] || fail "$1 left the candidate service active"
  [ ! -e "$ORCA_TEST_INGRESS" ] || fail "$1 left the ingress guard active"
}

assert_guest_staging_clean() {
  if find "$ORCA_TEST_GUEST/tmp" -mindepth 1 -maxdepth 1 -type d \
    -name 'subyard-orca.*' | grep -a >/dev/null .; then
    fail "$1 left a guest staging directory"
  fi
  [ -f "$ORCA_TEST_GUEST/tmp/unrelated" ] \
    || fail "$1 removed an unrelated temporary file"
}

count_log() {
  grep -Fc -- "$1" "$ORCA_TEST_LOG" || true
}

touch "$TMP/missing-yard"
prepare_mode=prepare
[ "${1:-}" != --startup-binding-fixture ] || prepare_mode=prepare-start
ORCA_ADVERTISE_HOST=127.0.0.1 ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE="$prepare_mode" \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/bootstrap-plan.json" \
  || fail 'first bring-up cannot be assessed before the yard exists'
jq -e '.action == "up" and .changed == true' "$TMP/bootstrap-plan.json" >/dev/null \
  || fail 'absent yard did not produce an up assessment'
[ ! -e "$ORCA_TEST_SERVICE" ] || fail 'bootstrap assessment started the service'
rm -f "$TMP/missing-yard"
# An unreadable yard is refused, never taken for one that does not exist yet.
touch "$TMP/fail-instances"
if ORCA_ADVERTISE_HOST=127.0.0.1 ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE="$prepare_mode" \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/unread-yard.out" 2>&1; then
  fail 'up assessed an unreadable yard as absent'
fi
grep -Fq 'could not read yard' "$TMP/unread-yard.out" && ! grep -Fq 'jq:' "$TMP/unread-yard.out" || { cat "$TMP/unread-yard.out" >&2; fail 'up did not name the unreadable yard'; }
rm -f "$TMP/fail-instances"
if [ "${1:-}" = --source-observer-fixture ]; then
  observer="$ROOT/config/profiles/orca/resources/orca/handler.sh"
  cp "$ORCA_TEST_LOG" "$TMP/before-invalid-runtime"
  empty_digest="$(printf '%064d' 0)"
  if "$observer" _runtime-contract apply bad/operation "$empty_digest" "$empty_digest" \
    >"$TMP/invalid-runtime-id.out" 2>&1; then fail 'runtime contract accepted an invalid operation ID'; fi
  if "$observer" _runtime-contract apply valid-operation bad-digest "$empty_digest" \
    >"$TMP/invalid-runtime-digest.out" 2>&1; then fail 'runtime contract accepted an invalid digest'; fi
  cmp "$ORCA_TEST_LOG" "$TMP/before-invalid-runtime" \
    || fail 'invalid runtime activation arguments reached the transport'
  for artifact in etc/profile.d/subyard-orca-codex.sh usr/local/libexec/subyard/orca-codex/codex \
    usr/local/libexec/subyard/orca-claude/claude etc/systemd/system/subyard-orca-discovery.service etc/systemd/system/subyard-orca-discovery.timer; do
    target="$ORCA_TEST_GUEST/$artifact"
    mkdir -p "${target%/*}"
    printf 'orphaned Codex integration\n' >"$target"
    "$observer" _runtime-contract observe >"$TMP/codex-orphan.json"
    jq -e '.state == "stale"' "$TMP/codex-orphan.json" >/dev/null \
      || fail "runtime contract ignored orphaned $artifact"
    rm -f "$target"
    ln -s "$TMP/missing-contract-target" "$target"
    # An unsafe link is an explicit stale installation, never current.
    if ! "$observer" _runtime-contract observe >"$TMP/contract-symlink.json" 2>"$TMP/contract-symlink.err" ||
      ! jq -e '.state == "stale" and .actual != .desired' "$TMP/contract-symlink.json" >/dev/null; then
      fail "runtime contract did not report an orphaned symbolic link at $artifact as stale"
    fi
    rm -f "$target"
  done
  ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >"$TMP/up-output"
  touch "$TMP/drain-exec-stdin"
  mkdir -p "$ORCA_TEST_GUEST/usr/bin"
  ln -s "$ORCA_TEST_GUEST/tmp/unrelated" "$ORCA_TEST_GUEST/usr/bin/orca-ide"
  "$observer" _runtime-contract observe >"$2/current.json"
  jq -e '.state == "current"' "$2/current.json" >/dev/null \
    || fail 'runtime contract refused the package-owned launcher symlink'
  rm -f "$ORCA_TEST_GUEST/usr/bin/orca-ide"
  restart_count="$(count_log 'systemctl restart subyard-orca.service')"
  unit_hash="$(sha256sum "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service")"
  cp "$ORCA_TEST_GUEST/etc/profile.d/subyard-orca-codex.sh" "$TMP/expected-codex-profile"
  cp "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-codex/codex" "$TMP/expected-codex-bin"
  for artifact in etc/profile.d/subyard-orca-codex.sh usr/local/libexec/subyard/orca-codex/codex \
    usr/local/libexec/subyard/orca-claude/claude; do
    target="$ORCA_TEST_GUEST/$artifact"
    cp -p "$target" "$TMP/codex-artifact"
    for drift in missing content mode; do
      case "$drift" in
        missing) rm -f "$target" ;;
        content) printf '# legacy Codex integration\n' >"$target" ;;
        mode) chmod 0600 "$target" ;;
      esac
      "$observer" _runtime-contract observe >"$TMP/codex-artifact-stale.json"
      jq -e '.state == "stale" and .actual != .desired' "$TMP/codex-artifact-stale.json" >/dev/null \
        || fail "runtime contract accepted $drift drift in $artifact with intact helpers"
      cp -p "$TMP/codex-artifact" "$target"
    done
  done
  rm -f "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-codex/codex"
  printf '# legacy Codex login integration\n' >"$ORCA_TEST_GUEST/etc/profile.d/subyard-orca-codex.sh"
  "$observer" _runtime-contract observe >"$TMP/codex-launch-stale.json"
  jq -e '.state == "stale" and .actual != .desired' "$TMP/codex-launch-stale.json" >/dev/null \
    || fail 'runtime contract accepted missing Codex chat launcher and legacy login integration'
  printf '# old helper\n' >>"$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration/reconcile.py"
  pushes="$(cat "$ORCA_TEST_PUSH_COUNTER")"
  stages="$(count_log 'mktemp -d /tmp/subyard-orca.')"
  "$observer" _runtime-contract observe >"$2/stale.json"
  [ "$pushes" = "$(cat "$ORCA_TEST_PUSH_COUNTER")" ] || fail 'source observation pushed guest files'
  [ "$stages" = "$(count_log 'mktemp -d /tmp/subyard-orca.')" ] || fail 'source observation staged guest files'
  "$observer" _runtime-contract apply source-observer-repair \
    "$(jq -r .actual "$2/stale.json")" "$(jq -r .desired "$2/stale.json")" >"$TMP/applied.json"
  "$observer" _runtime-contract observe >"$2/repaired.json"
  cmp -s "$TMP/expected-codex-profile" "$ORCA_TEST_GUEST/etc/profile.d/subyard-orca-codex.sh" \
    || fail 'runtime contract repair left the legacy Codex login integration'
  cmp -s "$TMP/expected-codex-bin" "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-codex/codex" \
    || fail 'runtime contract repair omitted the Codex chat launcher'
  [ "$(stat -c %a "$ORCA_TEST_GUEST/etc/profile.d/subyard-orca-codex.sh")" = 644 ] \
    || fail 'runtime contract repair changed the Codex login integration mode'
  [ "$(stat -c %a "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-codex/codex")" = 755 ] \
    || fail 'runtime contract repair changed the Codex chat launcher mode'
  [ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] \
    || fail 'Codex launcher repair restarted Orca'
  [ "$(sha256sum "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service")" = "$unit_hash" ] \
    || fail 'Codex launcher repair changed the installed service unit'
  exit 0
fi
if [ "${1:-}" = --startup-binding-fixture ]; then
  cp "$TMP/bootstrap-plan.json" "$2/cold.json"
  touch "$TMP/drain-exec-stdin"
  export ORCA_ADVERTISE_HOST=127.0.0.1 ORCA_HOST_PORT=17678
  SUBYARD_RESOURCE_BINDING="$(jq -r .binding "$2/cold.json")"
  SUBYARD_RESOURCE_STEPS="$(jq -c .steps "$2/cold.json")"
  export SUBYARD_RESOURCE_BINDING SUBYARD_RESOURCE_STEPS
  SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" up > "$2/running.json"
  SUBYARD_RESOURCE_MODE=prepare "$3" up > "$2/relocated.json"
  SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=orca-startup-fixture \
    "$3" up > "$TMP/startup-output"
  SUBYARD_RESOURCE_MODE=verify "$3" up > "$2/verified.json"
  stages="$(count_log 'mktemp -d /tmp/subyard-orca.')"
  if SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=orca-startup-fixture \
    "$4" up > "$TMP/source-drift-output" 2>&1; then fail 'changed native source bytes accepted'; fi
  grep -Fq 'Orca settings or files changed while the command ran; run it again' "$TMP/source-drift-output" \
    || fail 'native source byte guard did not reject before effects'
  if ORCA_HOST_PORT=17679 SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=orca-startup-fixture \
    "$3" up > "$TMP/target-drift-output" 2>&1; then fail 'changed native desired endpoint accepted'; fi
  grep -Fq 'Orca settings or files changed while the command ran; run it again' "$TMP/target-drift-output" \
    || fail 'native desired endpoint guard did not reject before effects'
  [ "$stages" = "$(count_log 'mktemp -d /tmp/subyard-orca.')" ] || fail 'stale native input started target staging'
  exit 0
fi
if [ "${1:-}" = --prepare-parser-fixture ]; then
  cp "$TMP/bootstrap-plan.json" "$2/up.json"
  ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes > "$TMP/up-output"
  printf '3735928559\n' > "$TMP/invocation"
  SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" restart > "$2/restart.json"
  printf 'tcp:127.0.0.1:17678\ntcp:127.0.0.1:6768\n' > "$ORCA_TEST_ROUTE"
  incus query "/1.0/instances/$YARD_INSTANCE_NAME?project=$INCUS_PROJECT" | jq -cS '.devices["orca-server"]' > "$2/down-device.json"
  incus config get "$YARD_INSTANCE_NAME" user.subyard.resource.orca-server \
    --project "$INCUS_PROJECT" > "$2/down-receipt"
  SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" down > "$2/down.json"
  SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=restart SUBYARD_OPERATION_ID=orca-parser-fixture \
    SUBYARD_RESOURCE_BINDING="$(jq -r .binding "$2/restart.json")" \
    SUBYARD_RESOURCE_STEPS="$(jq -c .steps "$2/restart.json")" \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" restart > "$TMP/restart-output"
  SUBYARD_RESOURCE_MODE=verify SUBYARD_RESOURCE_STEPS="$(jq -c .steps "$2/restart.json")" \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" restart > "$2/restart-verified.json"
  touch "$TMP/codex-defaults-drift"
  SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" sync > "$2/sync.json"
  rm -f "$TMP/codex-defaults-drift"
  SUBYARD_RESOURCE_MODE=verify SUBYARD_RESOURCE_STEPS="$(jq -c .steps "$2/sync.json")" \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" sync > "$2/sync-verified.json"
  ORCA_ADVERTISE_HOST=127.0.0.1 ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" up > "$2/up-noop.json"
  ORCA_TEST_ADVERTISE=127.0.0.1 run_orca down --yes > "$TMP/down-output"
  SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" down > "$2/down-noop.json"
  exit 0
fi
for mode in prepare apply; do
  for port in '' 17678; do
    if ORCA_ADVERTISE_HOST=127.0.0.1 ORCA_HOST_PORT="$port" \
      SUBYARD_RESOURCE_MODE="$mode" SUBYARD_RESOURCE_ACTION=pair \
      SUBYARD_OPERATION_ID=orca-handler-test \
      "$ROOT/config/profiles/orca/resources/orca/handler.sh" pair >"$TMP/pair-stopped.out" 2>&1; then
      fail "pair $mode accepted a stopped Orca service"
    fi
    grep -Fq "Orca is not running; run 'yard orca up' first" "$TMP/pair-stopped.out" \
      || fail "pair $mode did not explain that Orca must be started first (port='$port')"
    if ORCA_ADVERTISE_HOST=127.0.0.1 ORCA_HOST_PORT="$port" \
      SUBYARD_RESOURCE_MODE="$mode" SUBYARD_RESOURCE_ACTION=pair \
      SUBYARD_OPERATION_ID=orca-handler-test \
      "$ROOT/config/profiles/orca/resources/orca/handler.sh" pair --mobile \
      >"$TMP/pair-mobile-stopped.out" 2>&1; then
      fail "mobile pair $mode accepted a stopped Orca service"
    fi
    grep -Fq "Orca is not running; run 'yard orca up' first" "$TMP/pair-mobile-stopped.out" \
      || fail "mobile pair $mode did not explain that Orca must be started first (port='$port')"
    assert_down "pair $mode while stopped"
  done
done
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq 0 ] \
  || fail 'pair restarted a stopped Orca service'
[ "$(count_log '.pairing.url')" -eq 0 ] \
  || fail 'pair read a pairing capability while Orca was stopped'
touch "$TMP/fail-list"
if "$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe >"$TMP/unread-power.out" 2>&1; then
  fail 'the runtime observation took an unreadable yard state for a stopped yard'
fi
grep -Fq 'the yard state could not be read' "$TMP/unread-power.out" || { cat "$TMP/unread-power.out" >&2; fail 'the runtime observation did not name the unreadable yard state'; }
rm -f "$TMP/fail-list"
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe)"
jq -e '.state == "absent" and .actual == "" and .desired == ""' <<<"$observation" >/dev/null \
  || fail 'runtime contract observation did not distinguish an absent Orca installation'
# The kept orca-ide package launcher alone is not an installed Orca contract.
mkdir -p "$ORCA_TEST_GUEST/usr/bin"
printf '#!/bin/sh\n' >"$ORCA_TEST_GUEST/usr/bin/orca-ide"
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe)"
jq -e '.state == "absent" and .actual == "" and .desired == ""' <<<"$observation" >/dev/null \
  || fail 'the orca-ide launcher alone was observed as an installed Orca contract'
rm -f "$ORCA_TEST_GUEST/usr/bin/orca-ide"
run_orca up --yes >"$TMP/up.out"
[ -e "$TMP/linger" ] || fail 'up did not enable lingering'
# A package change restarts the running service; the plan names what that restart ends.
ORCA_TEST_VERSION=1.4.1 ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 \
  SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/package-plan.json"
jq -e --arg version "pinned-$ORCA_VERSION" 'any(.steps[]; .id == "package" and .decision == "apply"
  and .desired == $version and (.consequence | test("restarts a running Orca once, which ends agents and chats the previous Orca runs inside its service")))' \
  "$TMP/package-plan.json" >/dev/null || fail "up plan hid the Orca restart of a package change: $(cat "$TMP/package-plan.json")"
linger_count="$(count_log 'loginctl enable-linger dev')"
run_orca up --yes >/dev/null
[ "$(count_log 'loginctl enable-linger dev')" -eq "$linger_count" ] || fail 'converged up enabled lingering again'
rm -f "$TMP/linger"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/linger-drift.json"
jq -e '.steps | any(.id == "runtime-contract" and .decision == "apply")' "$TMP/linger-drift.json" >/dev/null \
  || fail 'disabled lingering did not make the runtime contract unready'
touch "$TMP/ignore-linger"
if run_orca up --yes >"$TMP/linger-failed.out" 2>&1; then fail 'up accepted ineffective enable-linger'; fi
grep -Fq 'lingering is disabled for dev after reconciliation' "$TMP/linger-failed.out" || fail 'linger readback failure lacks a diagnostic'
rm -f "$TMP/ignore-linger"
touch "$TMP/fail-linger"
if run_orca up --yes >"$TMP/linger-error.out" 2>&1; then fail 'up accepted failed enable-linger'; fi
grep -Fq 'could not enable lingering for dev' "$TMP/linger-error.out" || fail 'linger failure lacks a diagnostic'
rm -f "$TMP/fail-linger"
touch "$TMP/missing-dbus"
run_orca up --yes >/dev/null
[ -e "$TMP/linger" ] && [ ! -e "$TMP/missing-dbus" ] || fail 'up did not repair linger and the user bus dependency'
# Reinstalling the registration removes the search database of earlier releases, nothing else.
for name in sqlite3 sqlite3-wal sqlite3-shm lock; do
  : >"$ORCA_TEST_GUEST/srv/agents/orca/subyard-discovery.$name"
done
: >"$ORCA_TEST_GUEST/srv/agents/orca/subyard-registration.lock"
printf 'legacy-contract\n' >"$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration.sha256"
# An existing service without manager ordering must be replaced and restarted.
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
sed -i 's/ user@1234.service//' "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service"
printf '6:legacy-runtime\n' >"$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-contract.sha256"
run_orca up --yes >/dev/null
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq $((restart_count + 1)) ] \
  || fail 'up did not restart the existing service after ordering repair'
cmp -s "$ORCA_TEST_CAPTURE/subyard-orca.service" "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service" \
  || fail 'up did not replace the stale installed service unit'
if compgen -G "$ORCA_TEST_GUEST/srv/agents/orca/subyard-discovery.*" >/dev/null; then
  fail 'up kept the search database of an earlier release'
fi
[ -e "$ORCA_TEST_GUEST/srv/agents/orca/subyard-registration.lock" ] || fail 'up removed the registration lock'
python3 - "$ORCA_TEST_CAPTURE/subyard-orca.service" <<'PY'
from pathlib import Path
import sys
unit = dict(line.split('=', 1) for line in Path(sys.argv[1]).read_text().splitlines() if '=' in line)
for directive in ('Wants', 'After'):
    assert 'user@1234.service' in unit[directive].split(), f'{directive} does not order the actual guest user manager'
PY
ready_file="$ORCA_TEST_GUEST/srv/agents/orca/ready.json"
mobile_request="$ready_file.mobile-request"
[ "$(stat -c %a "$ready_file")" = 600 ] || fail 'captured readiness file is not mode 0600'
[ "$(count_log 'orca-ide mobile=0')" -ge 1 ] \
  || fail 'staged capture wrapper did not execute the normal stock command'
grep -Fxq 'Environment=SSH_AUTH_SOCK=/home/dev/.ssh/subyard-agent.sock' \
  "$ORCA_TEST_CAPTURE/subyard-orca.service" \
  || fail 'service lacks the fixed yard SSH agent environment'
python3 - "$TMP" "$ORCA_TEST_CAPTURE/subyard-orca.service" <<'PY'
import os
from pathlib import Path
import shlex
import subprocess
import sys

root = Path(sys.argv[1])/'git-environment'
environment = {key: value for key, value in os.environ.items() if not key.startswith('GIT_')}
for line in Path(sys.argv[2]).read_text().splitlines():
    if line.startswith('Environment='):
        for assignment in shlex.split(line.removeprefix('Environment=')):
            key, value = assignment.split('=', 1)
            environment[key] = value
profile_path = environment.get('ORCA_USER_DATA_PATH')
for key in ('HOME', 'XDG_CONFIG_HOME', 'XDG_DATA_HOME', 'XDG_STATE_HOME'):
    if key in environment:
        environment[key] = str(root/environment[key].lstrip('/'))
environment.update(GIT_CONFIG_NOSYSTEM='1', GIT_TERMINAL_PROMPT='0')
home = root/'home/dev'
config = home/'.config/git/config'
config.parent.mkdir(parents=True)
upstream = root/'upstream'
config.write_text('[fixture]\n\txdg = visible\n\tprecedence = xdg\n'
                  f'[url "{upstream.as_uri()}"]\n\tinsteadOf = https://git-fixture.invalid/repo\n')
(home/'.gitconfig').write_text('[fixture]\n\tprecedence = legacy\n')
def git(*args, cwd=root):
    return subprocess.check_output(['git', *map(str, args)], cwd=cwd, env=environment,
                                   stderr=subprocess.PIPE, text=True).strip()

assert git('config', '--get', 'fixture.xdg') == 'visible', 'Orca Git bypassed developer XDG config'
assert git('config', '--get', 'fixture.precedence') == 'legacy', 'Orca Git bypassed legacy global config'
git('init', '--initial-branch=main', upstream)
(upstream/'fixture').write_text('native fetch\n')
git('add', 'fixture', cwd=upstream)
git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid',
    'commit', '-qm', 'Fixture commit', cwd=upstream)
checkout = root/'checkout'
git('init', '--initial-branch=main', checkout)
git('config', 'fixture.precedence', 'repository', cwd=checkout)
assert git('config', '--get', 'fixture.precedence', cwd=checkout) == 'repository'
git('remote', 'add', 'origin', 'https://git-fixture.invalid/repo', cwd=checkout)
git('fetch', '--prune', 'origin', cwd=checkout)
assert git('rev-parse', 'origin/main', cwd=checkout) == git('rev-parse', 'HEAD', cwd=upstream)
assert profile_path == '/srv/agents/orca/config/orca', 'Orca app profile moved away from its existing state'
PY
grep -Fxq 'tcp:100.64.1.20:17678' "$ORCA_TEST_ROUTE" \
  || fail 'Tailscale mode did not bind the exact owner address'
grep -Fxq 'tcp:127.0.0.1:6768' "$ORCA_TEST_ROUTE" \
  || fail 'owner route did not target yard loopback'
python3 - "$ORCA_TEST_CAPTURE/subyard-orca.service" <<'PY'
import shlex
import sys
from pathlib import Path

section = None
commands, environment = [], []
for line in Path(sys.argv[1]).read_text().splitlines():
    line = line.strip()
    if line.startswith('['):
        section = line
    elif section == '[Service]':
        key, _, value = line.partition('=')
        if key.strip() == 'ExecStart':
            commands.append(shlex.split(value))
        if key.strip() == 'Environment':
            environment.extend(shlex.split(value))

command, = commands
assert command[:4] == ['/usr/local/libexec/subyard/orca-capture-ready',
                       '/srv/agents/orca/ready.json', '/usr/bin/orca-ide', 'serve'], command
assert command[command.index('--pairing-address') + 1] == 'owner.example-tailnet.ts.net:17678', command
assert '--json' in command and '--no-pairing' not in command, command
values = dict(word.split('=', 1) for word in environment)
assert values['SUBYARD_ORCA_CODEX_CONFIG'] == '1'
assert 'XDG_DATA_HOME' not in values and 'XDG_STATE_HOME' not in values
PY
cmp -s "$ORCA_TEST_CAPTURE/subyard-orca.service" \
  "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service" \
  || fail 'service candidate was not installed at the canonical guest path'
for source in "$ROOT"/config/profiles/orca/resources/orca/registration/*.py \
  "$ROOT"/scripts/lib/checkout-discovery/discovery.py; do
  cmp -s "$source" "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration/${source##*/}" \
    || fail 'registration component was not installed intact'
done
grep -Fq -- "sync --host-name 'owner-host'" \
  "$ORCA_TEST_GUEST/usr/local/libexec/subyard/projects-changed.d/orca" \
  || fail 'installed project hook did not receive the owner HostID'
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe)"
jq -e '.state == "current" and (.actual | test("^[0-9a-f]{64}$")) and .actual == .desired' \
  <<<"$observation" >/dev/null || fail 'installed runtime contract was not observed as current'
touch "$TMP/project-counts-fail"
# A running Orca without a native catalog fingerprint is an explicit stale
# installation, never current with a conditional binding.
"$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe \
  >"$TMP/unavailable-binding.out" 2>"$TMP/unavailable-binding.err" || fail 'an unavailable native catalog failed observation'
jq -e '.state == "stale" and .actual != .desired and .hook_binding == ""' "$TMP/unavailable-binding.out" >/dev/null \
  || fail 'running native observation errors were downgraded to conditional scope'
rm -f "$TMP/project-counts-fail"

touch "$TMP/project-cleanup-pending"
ENVIRONMENT_PROFILES=orca run_orca status >"$TMP/status-cleanup-pending.out"
grep -Fq '[ .. ] checkouts registered: 2/2; project cleanup pending' "$TMP/status-cleanup-pending.out" \
  || fail 'status rendered expected cleanup drift as a warning'
grep -Fq 'Orca cleanup pending: /srv/workspaces/removed/src: session tabs are retained; Inspect retained sessions' \
  "$TMP/status-cleanup-pending.out" || fail 'status omitted a removed-project cleanup reason'
! grep -Fq '[warn]' "$TMP/status-cleanup-pending.out" \
  || fail 'expected cleanup drift generated a warning'
rm -f "$TMP/project-cleanup-pending"

# A close Orca refused in an earlier pass stays protected in the real report,
# and status emits a warning for the affected checkout.
python3 -B - "$ROOT/config/profiles/orca/tests/orca_registration" "$TMP/refused-fixture" >"$TMP/project-report.json" <<'PY_REFUSED_REPORT'
import json, shutil, sys
from pathlib import Path
sys.path.insert(0, sys.argv[1])
from support import Catalog, project
from discovery import discover
from reconcile import reconcile
base = Path(sys.argv[2])
workspaces, state = base / "workspaces", base / "state"
root = project(workspaces, "removed", "Removed")
rpc = Catalog()
run = lambda apply: reconcile(discover(str(workspaces)), rpc, str(state), apply=apply, host_name="owner-host")
assert run(True)["ready"]
repo = rpc.repos[0]
rpc.snapshots = [{"worktree": repo["id"] + "::" + repo["path"], "tabs": [{"id": "kept"}]}]
shutil.rmtree(root.parent)
original = rpc.call
def refuse(method, params=None, before_send=None):
    if method != "session.tabs.close":
        return original(method, params, before_send=before_send)
    before_send(rpc.runtime_id)
    return {"closed": True, "refused": True, "refusalReason": "live-host-pty"}
rpc.call = refuse
assert run(True)["settled"]
print(json.dumps(run(False), separators=(",", ":")))
PY_REFUSED_REPORT
refused_path="$(jq -er 'select(.settled == true and .registered == 0 and .total == 0)
  | .cleanup[] | select(.retention == "protected" and .attention == true) | .path' "$TMP/project-report.json")" \
  || fail 'the real report lost the refused-close protection'
ENVIRONMENT_PROFILES=orca run_orca status >"$TMP/status-refused.out"
grep -F '[warn]' "$TMP/status-refused.out" | grep -F -- "$refused_path" >/dev/null \
  || fail 'status did not warn about a refused close'
rm -f "$TMP/project-report.json"

# The rendered hook succeeds from validated settlement, never from main.py's strict exit.
hook_dir="$TMP/hook-contract"
mkdir -p "$hook_dir/registration" "$hook_dir/bin"
printf '#!/bin/sh\nexit 0\n' >"$hook_dir/bin/systemctl"
chmod 0755 "$hook_dir/bin/systemctl"
cat >"$hook_dir/registration/main.py" <<'PY'
import fcntl, os, sys
if sys.argv[1] == "search":
    # An installation can take its exclusive lock while the search runs.
    with open(os.environ["ORCA_TEST_HOOK_DIR"] + "/lock", "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    if os.environ.get("ORCA_TEST_HOOK_REPLACE"):
        open(os.environ["ORCA_TEST_HOOK_DIR"] + "/digest", "w").write("newer")
    if os.environ.get("ORCA_TEST_HOOK_SEARCH_FAIL"):
        raise SystemExit(3)
    print("found-by-search")
    raise SystemExit()
assert sys.argv[sys.argv.index("--deadline") + 1]
found = sys.stdin.read().strip()
if os.environ.get("ORCA_TEST_HOOK_SEARCH_FAIL"):
    assert "Search for nested repositories failed" in found, found
else:
    assert found == ("found-by-search" if sys.argv[1] == "discover" else ""), found
open(os.environ["ORCA_TEST_HOOK_SETTINGS"], "a").write("registration\n")
print(os.environ["ORCA_TEST_HOOK_REPORT"])
raise SystemExit(int(os.environ["ORCA_TEST_HOOK_EXIT"]))
PY
cat >"$hook_dir/registration/settings.py" <<'PY'
import os, sys
assert sys.argv[1] in ("--launch-defaults", "--reset-chats") and sys.argv[2] == "--deadline"
assert float(sys.argv[3]) > 0
open(os.environ["ORCA_TEST_HOOK_SETTINGS"], "a").write(sys.argv[1] + "\n")
raise SystemExit(int(sys.argv[1] == "--launch-defaults" and os.environ.get("ORCA_TEST_HOOK_LAUNCH_FAIL") == "1"))
PY
touch "$hook_dir/lock"
(
  RESOURCE_DIR="$ROOT/config/profiles/orca/resources/orca"
  ORCA_REGISTRATION="$hook_dir/registration" ORCA_REGISTRATION_LOCK="$hook_dir/lock"
  ORCA_REGISTRATION_DIGEST="$hook_dir/digest" ORCA_UNIT=subyard-orca.service ORCA_CONTRACT_VERSION=7
  # shellcheck source=config/profiles/orca/resources/orca/registration-contract.sh
  . "$RESOURCE_DIR/registration-contract.sh"
  registration_contract_version >"$hook_dir/digest"
  render_registration_hook sync >"$hook_dir/sync"
  render_registration_hook discover >"$hook_dir/discover"
)
chmod 0755 "$hook_dir/sync" "$hook_dir/discover"
(
  # Without the shared discovery library the contract has no digest and nothing to install.
  layout="$hook_dir/layout/config/profiles/orca/resources/orca"
  mkdir -p "$layout/registration" "$hook_dir/layout/scripts/lib/checkout-discovery"
  cp "$ROOT"/config/profiles/orca/resources/orca/registration/*.py "$layout/registration/"
  RESOURCE_DIR="$layout" ORCA_CONTRACT_VERSION=7
  # shellcheck source=config/profiles/orca/resources/orca/registration-contract.sh
  . "$ROOT/config/profiles/orca/resources/orca/registration-contract.sh"
  if registration_contract_version >/dev/null; then fail 'contract digest accepted a missing discovery.py'; fi
  cp "$ROOT/scripts/lib/checkout-discovery/discovery.py" "$hook_dir/layout/scripts/lib/checkout-discovery/"
  [ "$(registration_contract_version)" = "$(cat "$hook_dir/digest")" ] || fail 'copied layout changed the contract digest'
)
run_hook() {
  local mode="$1" report="$2" exit_code="$3"
  rm -f "$hook_dir/settings-ran"
  PATH="$hook_dir/bin:$PATH" ORCA_TEST_HOOK_REPORT="$report" ORCA_TEST_HOOK_EXIT="$exit_code" \
    ORCA_TEST_HOOK_SETTINGS="$hook_dir/settings-ran" ORCA_TEST_HOOK_DIR="$hook_dir" "$hook_dir/$mode" \
    >"$hook_dir/out" 2>"$hook_dir/err" </dev/null
}
protected='{"ready":false,"settled":true,"registered":1,"total":1,"errors":[],"warnings":[],"cleanup":[{"path":"/srv/workspaces/removed/src","reason":"repository belongs to another execution host","nextAction":"Inspect the exact repository in Orca; Subyard retains it","removedProject":true,"retention":"protected"}]}'
run_hook sync "$protected" 1 || fail 'hook failed for settled protected cleanup'
[ "$(cat "$hook_dir/settings-ran")" = "$(printf -- '--launch-defaults\nregistration\n--reset-chats')" ] \
  || fail 'settled hook did not run launch defaults before registration and the chat reset after it'
grep -Fq 'Orca cleanup pending: /srv/workspaces/removed/src: repository belongs to another execution host' \
  "$hook_dir/err" || fail 'settled hook omitted the pending cleanup line'
run_hook discover "$protected" 1 || fail 'discovery failed for settled protected cleanup'
[ "$(cat "$hook_dir/settings-ran")" = registration ] || fail 'discovery ran settings'
if ORCA_TEST_HOOK_SEARCH_FAIL=1 run_hook discover "$protected" 1; then fail 'discovery hid a failed search'; fi
[ "$(cat "$hook_dir/settings-ran")" = registration ] || fail 'a failed search kept known repositories from being reconciled'
cp "$hook_dir/digest" "$hook_dir/digest.saved"
ORCA_TEST_HOOK_REPLACE=1 run_hook discover "$protected" 1 || fail 'discovery failed because its helper was replaced during the search'
[ ! -e "$hook_dir/settings-ran" ] || fail 'replaced discovery helper still ran the registration'
if run_hook sync "$protected" 1; then fail 'sync accepted a stale helper'; fi
mv "$hook_dir/digest.saved" "$hook_dir/digest"
if ORCA_TEST_HOOK_LAUNCH_FAIL=1 run_hook sync "$protected" 1; then
  fail 'hook succeeded although required launch defaults failed'
fi
[ "$(cat "$hook_dir/settings-ran")" = "$(printf -- '--launch-defaults\nregistration')" ] \
  || fail 'failed launch defaults skipped registration or still ran the chat reset'
for report in \
  '{"ready":false,"settled":false,"registered":1,"total":1,"errors":[],"warnings":[],"cleanup":[{"path":"/srv/workspaces/removed/src","reason":"workspace absence is unverified","nextAction":"Retry","removedProject":true,"retention":"undetermined"}]}' \
  '{"ready":false,"settled":false,"registered":0,"total":1,"errors":["Orca registration time budget exhausted"],"warnings":[]}' \
  '{"ready":true,"registered":1,"total":1,"errors":[],"warnings":[]}'; do
  for mode in sync discover; do
    if run_hook "$mode" "$report" 0; then fail "hook settled an unsettled or invalid report: $report"; fi
    ! grep -Fqx -- --reset-chats "$hook_dir/settings-ran" || fail 'unsettled hook ran the chat reset'
  done
done
rm -f "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration.sha256"
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe)"
jq -e '.state == "stale" and .actual != .desired' <<<"$observation" >/dev/null \
  || fail 'runtime contract observation accepted a missing completion marker'
printf 'legacy-contract\n' >"$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration.sha256"
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe)"
jq -e '.state == "stale" and .actual != .desired' <<<"$observation" >/dev/null \
  || fail 'runtime contract observation accepted an old completion marker'
push_count="$(cat "$ORCA_TEST_PUSH_COUNTER")"
printf '# drift\n' >>"$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration/main.py"
chmod 0644 "$ORCA_TEST_GUEST/usr/local/libexec/subyard/projects-changed.d/orca"
rm -f "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration.lock"
printf 'legacy-contract\n' >"$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration.sha256"
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe)"
jq -e '.state == "stale" and .actual != .desired' <<<"$observation" >/dev/null \
  || fail 'runtime contract observation missed helper drift'
[ "$(cat "$ORCA_TEST_PUSH_COUNTER")" -eq "$push_count" ] \
  || fail 'runtime contract observation wrote guest files'
if run_orca sync >"$TMP/stale-sync.out" 2>&1; then
  fail 'sync assessment accepted a stale installed helper'
fi
grep -Fq 'yard init' "$TMP/stale-sync.out" \
  || fail 'stale sync assessment did not provide an init recovery hint'
if ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 \
  SUBYARD_RESOURCE_MODE=apply SUBYARD_RESOURCE_ACTION=sync SUBYARD_OPERATION_ID=stale-sync \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" sync >"$TMP/stale-sync-apply.out" 2>&1; then
  fail 'sync apply executed a stale installed helper'
fi
grep -Fq 'yard init' "$TMP/stale-sync-apply.out" \
  || fail 'stale sync apply did not provide an init recovery hint'
# A stale helper has no chat reset pass: restart still works and points to init or up.
touch "$TMP/chat-reset-needed"
SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" restart >"$TMP/stale-restart-plan.json"
jq -e 'all(.steps[]; .id != "chat-permissions")' "$TMP/stale-restart-plan.json" >/dev/null \
  || fail "restart planned a chat reset with a stale helper: $(cat "$TMP/stale-restart-plan.json")"
reset_passes="$(count_log 'settings.py --reset-chats')"
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
run_orca restart --yes >"$TMP/stale-restart.out" 2>&1 || fail "restart failed with a stale helper: $(cat "$TMP/stale-restart.out")"
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq $((restart_count + 1)) ] || fail 'stale-helper restart did not restart'
[ "$(count_log 'settings.py --reset-chats')" -eq "$reset_passes" ] || fail 'restart ran a stale helper chat reset'
grep -Fq "run 'yard init' or 'yard orca up'" "$TMP/stale-restart.out" \
  || fail "stale-helper restart gave no recovery hint: $(cat "$TMP/stale-restart.out")"
rm -f "$TMP/chat-reset-needed"
# The core passes a per-apply nonce that guests never receive; a typed record
# carries it.
export SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE=00112233445566778899aabbccddeeff
typed_record="subyard-profile-runtime-diagnostic-v1 $SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE"
if "$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract apply \
  orca-refresh "$(printf '%064d' 0)" "$(jq -r .desired <<<"$observation")" >"$TMP/runtime-stale.out" 2>&1; then
  fail 'runtime contract apply accepted a stale assessment'
fi
! grep -Fq 'subyard-profile-runtime-diagnostic-v1' "$TMP/runtime-stale.out" \
  || fail 'a refused stale assessment was reported as a yard-local failure'
# Host staging, file pushes, safety guards and Incus transport errors inside the
# apply are not yard-local: their failures report no record and stay blocking.
# Guest output imitating the record, even beside a guard refusal, is no record.
for injected in host-staging push unsafe-guest-path guest-transport forged-guest-record; do
  host_tmp="$TMPDIR" expected='injected push failure'
  case "$injected" in
    host-staging) host_tmp="$TMP/missing-host-tmp" expected='mktemp' ;;
    push) touch "$TMP/fail-push" ;;
    unsafe-guest-path) touch "$TMP/unsafe-guest-tmp"; expected='unsafe temporary path' ;;
    # The first bracketed guest read is the native catalog read of the running Orca.
    guest-transport) touch "$TMP/fail-guest-transport"; expected='Incus did not reach the yard' ;;
    forged-guest-record) touch "$TMP/forge-guest-record"; expected='unsafe temporary path' ;;
  esac
  if TMPDIR="$host_tmp" "$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract apply orca-refresh \
    "$(jq -r .actual <<<"$observation")" "$(jq -r .desired <<<"$observation")" \
    >"$TMP/runtime-$injected.out" 2>&1; then
    cat "$TMP/runtime-$injected.out" >&2
    fail "runtime contract apply concealed an injected $injected failure"
  fi
  rm -f "$TMP/fail-push" "$TMP/unsafe-guest-tmp" "$TMP/fail-guest-transport" "$TMP/forge-guest-record"
  grep -Fq "$expected" "$TMP/runtime-$injected.out" \
    || fail "injected $injected failure did not stop the apply where expected"
  ! grep -Fq "$typed_record" "$TMP/runtime-$injected.out" \
    || fail "a $injected failure was reported as yard-local"
done
grep -Fq 'subyard-profile-runtime-diagnostic-v1 apply yard-local' "$TMP/runtime-forged-guest-record.out" \
  || fail 'forged guest output did not reach the handler output'
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
unit_hash="$(sha256sum "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service")"
touch "$TMP/fail-registration-marker" "$TMP/guest-stderr-no-newline"
if "$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract apply orca-refresh \
  "$(jq -r .actual <<<"$observation")" "$(jq -r .desired <<<"$observation")" \
  >"$TMP/runtime-interrupted.out" 2>&1; then
  fail 'runtime contract apply concealed an interruption before marker publication'
fi
# The record stays on its own line after guest stderr without a final newline.
rm -f "$TMP/guest-stderr-no-newline"
grep -Fq 'partial guest output' "$TMP/runtime-interrupted.out" || fail 'the fixture did not print unterminated guest stderr'
[ "$(grep -c '^subyard-profile-runtime-diagnostic-v1 ' "$TMP/runtime-interrupted.out")" -eq 1 ] &&
  grep -Fxq "$typed_record apply yard-local" "$TMP/runtime-interrupted.out" \
  || fail 'a failed guest effect of the runtime apply was not reported as yard-local'
# A guest-side failure whose staging cleanup also fails reports nothing.
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe < /dev/null)"
touch "$TMP/fail-cleanup-once"
if "$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract apply orca-refresh \
  "$(jq -r .actual <<<"$observation")" "$(jq -r .desired <<<"$observation")" \
  >"$TMP/runtime-cleanup-failed.out" 2>&1; then
  fail 'runtime contract apply concealed a failure with failed cleanup'
fi
[ -e "$ORCA_TEST_CLEANUP_FAILED" ] || fail 'injected cleanup failure did not happen'
! grep -Fq 'changed since assessment' "$TMP/runtime-cleanup-failed.out" \
  || fail 'cleanup failure case was refused before its guest effect'
! grep -Fq 'subyard-profile-runtime-diagnostic-v1' "$TMP/runtime-cleanup-failed.out" \
  || fail 'a failure with failed staging cleanup was reported as yard-local'
rm -f "$TMP/fail-cleanup-once" "$ORCA_TEST_CLEANUP_FAILED"
for leftover in "$ORCA_TEST_GUEST"/tmp/subyard-orca.[0-9]*; do
  [ ! -e "$leftover" ] || rm -rf -- "$leftover"
done
rm -f "$TMP/fail-registration-marker"
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe < /dev/null)"
jq -e '.state == "stale" and .actual != .desired' <<<"$observation" >/dev/null \
  || fail 'interrupted runtime contract apply appeared current without its marker'
assert_runtime_diagnostics() {
  local normal detailed
  normal="$(SUBYARD_PROFILE_DIAGNOSTICS=0 "$ROOT/config/profiles/orca/runtime.sh" observe)"
  detailed="$(SUBYARD_PROFILE_DIAGNOSTICS=1 "$ROOT/config/profiles/orca/runtime.sh" observe)"
  jq -en --argjson normal "$normal" --argjson detailed "$detailed" --argjson expected "$1" '
    ($normal | has("diagnostics") | not) and
    ($detailed | del(.diagnostics)) == $normal and
    (if $expected == [] then ($detailed | has("diagnostics") | not) else $detailed.diagnostics == $expected end)' >/dev/null \
    || fail 'opt-in runtime diagnostics changed the observation or exposed unexpected values'
}
assert_runtime_diagnostics '[{"parameter":"orca.registration","installed":"unknown","desired":"current"}]'
rm -f "$TMP/linger"
"$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract apply orca-refresh \
  "$(jq -r .actual <<<"$observation")" "$(jq -r .desired <<<"$observation")" \
  >"$TMP/runtime-applied.json"
jq -e '.state == "current" and .actual == .desired' "$TMP/runtime-applied.json" >/dev/null \
  || fail 'runtime contract apply did not verify the repaired helper'
[ -e "$TMP/linger" ] || fail 'runtime contract repair did not enable lingering on an existing yard'
[ "$(stat -c %a "$ORCA_TEST_GUEST/usr/local/libexec/subyard/projects-changed.d/orca")" = 755 ] \
  || fail 'runtime contract repair did not restore the hook mode'
[ "$(stat -c %a "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration.lock")" = 644 ] \
  || fail 'runtime contract repair did not restore the persistent lock'
grep -Fq 'orca-registration.sha256' "$ORCA_TEST_GUEST/usr/local/libexec/subyard/projects-changed.d/orca" \
  || fail 'project hook does not guard against an interrupted helper generation'
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] \
  || fail 'registration-only runtime repair restarted Orca'
[ "$(sha256sum "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service")" = "$unit_hash" ] \
  || fail 'registration-only runtime repair changed the installed service unit'

# Activation applies a changed main unit with the installed endpoint and discloses the restart.
installed_unit="$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service"
cp "$installed_unit" "$TMP/current-unit"
sed -i 's#^Environment=XDG_CONFIG_HOME=.*#Environment=XDG_CONFIG_HOME=/srv/agents/orca/config#' "$installed_unit"
sed -i 's#--pairing-address owner.example-tailnet.ts.net:17678#--pairing-address legacy.example-tailnet.ts.net:17679#' "$installed_unit" "$TMP/current-unit"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 run_orca status >"$TMP/status-unit-drift.out"
grep -Fq "service runs an outdated unit: its updated environment is not applied; run 'yard migrate' or 'yard orca up'" \
  "$TMP/status-unit-drift.out" || fail 'status did not report an unapplied service unit'
observation="$(ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe)"
jq -e '.state == "stale" and .actual != .desired and
  .consequence == "Orca service restarts to apply its updated unit; Orca clients reconnect; agents or terminals running inside the service end"' \
  <<<"$observation" >/dev/null || fail "runtime contract did not disclose main-unit drift: $observation"
assert_runtime_diagnostics '[{"parameter":"orca.main-unit","installed":"changed","desired":"current"}]'
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract apply orca-refresh \
  "$(jq -r .actual <<<"$observation")" "$(jq -r .desired <<<"$observation")" >"$TMP/runtime-unit.json"
jq -e '.state == "current" and .actual == .desired and (has("consequence") | not)' "$TMP/runtime-unit.json" >/dev/null \
  || fail 'runtime contract apply did not converge the main unit'
cmp -s "$TMP/current-unit" "$installed_unit" \
  || fail 'runtime contract apply did not install the current unit with the installed endpoint'
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq $((restart_count + 1)) ] \
  || fail 'runtime contract apply did not restart Orca once for its updated unit'
touch "$TMP/need-daemon-reload"
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe)"
jq -e '.state == "stale" and (.consequence | length > 0)' <<<"$observation" >/dev/null \
  || fail 'runtime contract missed a unit change systemd has not loaded'
rm -f "$TMP/need-daemon-reload"
# Restore the configured endpoint; up republishes its contract marker for the restored unit.
sed -i 's#--pairing-address legacy.example-tailnet.ts.net:17679#--pairing-address owner.example-tailnet.ts.net:17678#' "$installed_unit"
run_orca up --yes >/dev/null
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe)"
jq -e '.state == "current" and .actual == .desired' <<<"$observation" >/dev/null \
  || fail 'runtime contract did not match the unit installed by up'
assert_runtime_diagnostics '[]'
if grep -Eqi 'nodejs|npm|AppImage|squashfs|APPDIR|SHA512' \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" "$ROOT/config/profiles/orca/release.env"; then
  fail 'removed SSH/AppImage dependencies returned'
fi

restart_count="$(count_log 'systemctl restart subyard-orca.service')"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" pair --mobile >"$TMP/mobile-plan.json"
jq -e '.action == "pair" and .changed == true and .schema == "yard.resource-action-assessment.v2" and
  any(.consequences[]; contains("mobile single-client pairing link") and contains("agents inside the Orca service itself end (none run there now)"))' \
  "$TMP/mobile-plan.json" >/dev/null \
  || fail 'mobile pair was not assessed through the normal resource action'
[ ! -e "$mobile_request" ] || fail 'mobile pairing prepare created a request'
touch "$TMP/daemon-in-service"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" pair >"$TMP/pair-hosted-plan.json"
rm -f "$TMP/daemon-in-service"
jq -e 'any(.consequences[]; contains("(some run there now)"))' "$TMP/pair-hosted-plan.json" >/dev/null \
  || fail 'the pair plan does not name agents that the restart ends'
# These agents ended since; agents that appeared need a new consent.
for approved in pair-hosted-plan:0 mobile-plan:1; do
  touch "$TMP/daemon-in-service"
  [ "${approved#*:}" = 1 ] || rm -f "$TMP/daemon-in-service"
  ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
    SUBYARD_RESOURCE_STEPS="$(jq -c .steps "$TMP/${approved%:*}.json")" \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" pair >"$TMP/pair-refreshed-plan.json"
  kept="$(jq -n --slurpfile old "$TMP/${approved%:*}.json" --slurpfile new "$TMP/pair-refreshed-plan.json" \
    '$old[0].steps[0].consequence == $new[0].steps[0].consequence')"
  [ "$kept" = "$([ "${approved#*:}" = 0 ] && printf true || printf false)" ] || fail "a refreshed pair plan mishandled a change of hosted agents: $approved"
done
rm -f "$TMP/daemon-in-service"
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] \
  || fail 'mobile pairing prepare restarted the service'
for invalid in '--unknown' '--mobile --mobile' '--mobile extra'; do
  status=0
  # shellcheck disable=SC2086 # Deliberate argument cases for the resource parser.
  if ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" pair $invalid >"$TMP/pair-invalid.out" 2>&1; then
    fail "pair prepare accepted invalid arguments: $invalid"
  else
    status=$?
  fi
  [ "$status" -eq 2 ] || fail "pair prepare did not reject invalid arguments with code 2: $invalid"
  [ ! -e "$mobile_request" ] || fail "invalid pair arguments created a request: $invalid"
  [ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] \
    || fail "invalid pair arguments restarted the service: $invalid"
done

restart_count="$(count_log 'systemctl restart subyard-orca.service')"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/nft-plan.json"
jq -e '.changed == false' "$TMP/nft-plan.json" >/dev/null \
  || fail 'owned ingress was reported as drift after its marker matched'
for verb in up down; do
  bash "$ORCA_TEST_CAPTURE/orca-ingress" "$verb" 6768 \
    || fail "$verb rejected owned ingress after its marker matched"
  touch "$ORCA_TEST_INGRESS"
done
for mode in foreign error; do
  printf '%s\n' "$mode" >"$TMP/nft-mode"
  ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/nft-plan.json"
  jq -e '.changed == true' "$TMP/nft-plan.json" >/dev/null \
    || fail "ingress assessment accepted a $mode nft listing"
  mutations="$(count_log 'nft delete table') $(count_log 'nft add')"
  for verb in up down; do
    if bash "$ORCA_TEST_CAPTURE/orca-ingress" "$verb" 6768 >"$TMP/nft-refusal.out" 2>&1; then
      fail "$verb accepted a $mode nft listing"
    fi
    [ -f "$ORCA_TEST_INGRESS" ] || fail "$verb deleted an unverified ingress table"
  done
  [ "$(count_log 'nft delete table') $(count_log 'nft add')" = "$mutations" ] \
    || fail "ingress guards mutated the table after a $mode nft listing"
done
rm -f "$TMP/nft-mode"
run_orca up --yes >/dev/null
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] \
  || fail 'identical up restarted an unchanged runtime'
# A fully converged historical exact route still needs the new owning receipt.
rm -f "$TMP/config-user.subyard.resource.orca-server"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/legacy-route-plan.json"
jq -e '.changed and (.steps|all(.[]; if .id == "host-route" then .decision == "apply" else .decision == "skip" end))' \
  "$TMP/legacy-route-plan.json" >/dev/null || fail 'fully converged legacy route was incorrectly a no-op'
route_mutations="$(count_log 'config device add') $(count_log 'config device remove')"
receipt_writes="$(count_log 'config set yard user.subyard.resource.orca-server')"
run_orca up --yes >/dev/null
expected_receipt="v1:$(printf 'v1\nbind=host\nconnect=tcp:127.0.0.1:6768\nlisten=tcp:100.64.1.20:17678\ntype=proxy\n' | sha256sum | awk '{print $1}')"
[ "$(cat "$TMP/config-user.subyard.resource.orca-server")" = "$expected_receipt" ] \
  || fail 'explicit legacy convergence did not establish the exact receipt'
[ "$route_mutations" = "$(count_log 'config device add') $(count_log 'config device remove')" ] \
  || fail 'legacy receipt convergence rewrote the exact route'
[ "$(count_log 'config set yard user.subyard.resource.orca-server')" -eq "$((receipt_writes + 1))" ] \
  || fail 'legacy receipt convergence did not write exactly once'
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/owned-route-noop.json"
jq -e '.changed == false' "$TMP/owned-route-noop.json" >/dev/null || fail 'receipt convergence was not idempotent'
run_orca up --yes >/dev/null
[ "$(count_log 'config set yard user.subyard.resource.orca-server')" -eq "$((receipt_writes + 1))" ] \
  || fail 'unchanged explicit up rewrote the owning receipt'
if grep -Fq 'apt-get install -y -qq /tmp/subyard-orca' "$ORCA_TEST_LOG"; then
  fail 'repeated up reinstalled the already verified Orca release'
fi

dash -n "$ORCA_TEST_GUEST/etc/profile.d/subyard-orca-codex.sh" \
  || fail 'Codex shell integration is not valid for ordinary POSIX login shells'
env -u SUBYARD_ORCA_CODEX_CONFIG bash --noprofile --norc -c \
  'previous_path="$PATH"; . "$1"; ! declare -F codex && [ "$PATH" = "$previous_path" ]' \
  _ "$ORCA_TEST_GUEST/etc/profile.d/subyard-orca-codex.sh" \
  || fail 'Codex shell integration changed a non-Orca shell'
SUBYARD_ORCA_CODEX_CONFIG=1 bash --noprofile --norc -c \
  '. "$1"; [ "${PATH%%:*}" = /usr/local/libexec/subyard/orca-codex ]' \
  _ "$ORCA_TEST_GUEST/etc/profile.d/subyard-orca-codex.sh" \
  || fail 'Orca login environment did not select its native chat launcher'
[ "$(stat -c %a "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-codex/codex")" = 755 ] \
  || fail 'Orca native chat launcher is not executable'
# Orca's Codex command is the launcher by absolute path, so a developer Codex that a stock
# ~/.profile puts first on PATH cannot replace it. The launcher runs the developer's Codex.
launcher=/usr/local/libexec/subyard/orca-codex/codex
python3 -B - "$ORCA_TEST_GUEST" "$launcher" <<'PY'
import os
import sys
from pathlib import Path

guest = Path(sys.argv[1])
sys.path.insert(0, str(guest / 'usr/local/libexec/subyard/orca-registration'))
from settings import LAUNCHERS

assert LAUNCHERS == {'codex': sys.argv[2], 'claude': '/usr/local/libexec/subyard/orca-claude/claude'}
for launcher in LAUNCHERS.values():
    assert os.access(guest / launcher.lstrip('/'), os.X_OK), launcher
PY
sed 's#^exec /usr/bin/python3 -B [^ ]*codex_appserver.py #exec printf "%s\\n" #' \
  "$ORCA_TEST_GUEST$launcher" > "$TMP/codex-launcher"
mkdir -p "$TMP/launcher-home/.local/bin"
printf '# set PATH so it includes user'"'"'s private bin if it exists\nif [ -d "$HOME/.local/bin" ] ; then\n    PATH="$HOME/.local/bin:$PATH"\nfi\n' \
  > "$TMP/launcher-home/.profile"
if HOME="$TMP/launcher-home" sh "$TMP/codex-launcher" app-server >/dev/null 2>"$TMP/launcher.err"; then
  fail 'Orca Codex launcher ran without the developer Codex'
fi
grep -Fxq "Codex is not installed at $TMP/launcher-home/.local/bin/codex; run yard init" "$TMP/launcher.err" \
  || fail 'Orca Codex launcher did not name the missing developer Codex'
printf '#!/bin/sh\n' > "$TMP/launcher-home/.local/bin/codex"
chmod 0755 "$TMP/launcher-home/.local/bin/codex"
SUBYARD_ORCA_CODEX_CONFIG=1 HOME="$TMP/launcher-home" bash --noprofile --norc -c \
  '. "$1"; . "$HOME/.profile"; [ "$(sh "$2" app-server --flag | tr "\n" " ")" = "$HOME/.local/bin/codex app-server --flag " ]' \
  _ "$ORCA_TEST_GUEST/etc/profile.d/subyard-orca-codex.sh" "$TMP/codex-launcher" \
  || fail "Orca Codex launcher does not run the developer's Codex from a shadowing login environment"
# Orca's Claude command runs the developer's Claude without data homes under /srv/agents/orca,
# so Claude keeps one copy; without it, the launcher runs PATH's claude unchanged.
launcher=/usr/local/libexec/subyard/orca-claude/claude
[ "$(stat -c %a "$ORCA_TEST_GUEST$launcher")" = 755 ] || fail 'Orca Claude launcher is not executable'
mkdir -p "$TMP/claude-path"
printf '#!/bin/sh\nprintf "%%s %%s data=%%s state=%%s\\n" "$0" "$*" "${XDG_DATA_HOME-unset}" "${XDG_STATE_HOME-unset}"\n' \
  | tee "$TMP/claude-path/claude" > "$TMP/launcher-home/.local/bin/claude"
chmod 0755 "$TMP/claude-path/claude" "$TMP/launcher-home/.local/bin/claude"
orca_claude() {
  HOME="$TMP/launcher-home" PATH="$TMP/claude-path:/usr/bin:/bin" XDG_DATA_HOME=/srv/agents/orca/data \
    XDG_STATE_HOME=/srv/agents/orca/state sh "$ORCA_TEST_GUEST$launcher" --flag 'two words'
}
[ "$(orca_claude)" = "$TMP/launcher-home/.local/bin/claude --flag two words data=unset state=unset" ] \
  || fail "Orca Claude launcher does not run the developer's Claude with the developer's data home"
rm -f "$TMP/launcher-home/.local/bin/claude"
[ "$(orca_claude)" = "$TMP/claude-path/claude --flag two words data=/srv/agents/orca/data state=/srv/agents/orca/state" ] \
  || fail 'Orca Claude launcher without the developer Claude does not run the stock PATH lookup'
# A shell opened before the upgrade keeps the launcher first on PATH; the launcher must not run itself.
mkdir -p "$TMP/orca-claude"
ORCA_CLAUDE_BIN="$TMP/orca-claude/claude" bash -c '. "$1"; render_claude_bin' _ \
  "$ROOT/config/profiles/orca/resources/orca/registration-contract.sh" >"$TMP/orca-claude/claude"
chmod 0755 "$TMP/orca-claude/claude"
status=0
HOME="$TMP/launcher-home" PATH="$TMP/orca-claude:$TMP/claude-path:/usr/bin:/bin" timeout 10 \
  sh "$TMP/orca-claude/claude" x >/dev/null 2>"$TMP/orca-claude.err" || status=$?
[ "$status" = 127 ] && grep -Fxq "Claude is not installed at $TMP/launcher-home/.local/bin/claude; run yard init" \
  "$TMP/orca-claude.err" || fail 'Orca Claude launcher ran itself from PATH'
touch "$TMP/codex-defaults-drift"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/codex-plan.json"
jq -e '.changed == true' "$TMP/codex-plan.json" >/dev/null \
  || fail 'Codex default drift was not assessed'
[ -e "$TMP/codex-defaults-drift" ] || fail 'assessment changed Codex settings'
run_orca up --yes >/dev/null
[ ! -e "$TMP/codex-defaults-drift" ] || fail 'up did not repair Codex defaults'
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] \
  || fail 'Codex settings repair unnecessarily restarted Orca'

# A saved Claude chat reset attempted in the running Orca needs exactly one restart.
chat_status() { ENVIRONMENT_PROFILES=orca run_orca status >"$TMP/chat-status.out"; }
chat_status_has() { grep -Fq "$1" "$TMP/chat-status.out" || fail "$2: $(cat "$TMP/chat-status.out")"; }
chat_status_lacks() { if grep -Fq "$1" "$TMP/chat-status.out"; then fail "$2: $(cat "$TMP/chat-status.out")"; fi; }
cp "$TMP/invocation" "$TMP/chat-dirty"
chat_status
chat_status_has 'Codex and Claude stock YOLO launch defaults disabled' 'a pending chat restart hid ready launch defaults'
chat_status_has 'saved Claude chats may still run Git without approval until Orca restarts' \
  'status hid a pending saved Claude chat restart'
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/chat-plan.json"
jq -e '.changed == true and any(.steps[]; .id == "chat-permissions" and .decision == "apply"
  and .observed == "saved-claude-chats-await-orca-restart" and (.consequence | test("restarting Orca once"))
  and (.consequence | test("a reset chat that keeps running leaves Full access with its next message"))
  and (.consequence | test("switch each such chat to Ask in an Orca client")))
  and any(.steps[]; .id == "codex-defaults" and .decision == "skip")' "$TMP/chat-plan.json" >/dev/null \
  || fail "up plan hid the pending saved Claude chat restart: $(cat "$TMP/chat-plan.json")"
SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" sync >"$TMP/chat-sync-plan.json"
jq -e 'any(.steps[]; .id == "chat-permissions" and .decision == "apply"
  and .observed == "saved-claude-chats-await-orca-restart" and (.consequence | test("left to orca restart")))
  and any(.steps[]; .id == "codex-defaults" and .decision == "skip" and (.consequence | test("saved Claude chats")))' \
  "$TMP/chat-sync-plan.json" >/dev/null || fail "sync plan hid the pending saved Claude chat restart: $(cat "$TMP/chat-sync-plan.json")"
SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" restart >"$TMP/chat-restart-plan.json"
jq -e 'any(.steps[]; .id == "chat-permissions" and .decision == "apply"
  and .observed == "saved-claude-chats-await-orca-restart")' "$TMP/chat-restart-plan.json" >/dev/null \
  || fail "restart plan did not declare the saved Claude chat reset: $(cat "$TMP/chat-restart-plan.json")"
# Sync cannot restart Orca: it retries the reset, warns and still verifies.
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
run_orca sync --yes >"$TMP/chat-sync.out" 2>&1 || fail "sync failed while a chat restart is pending: $(cat "$TMP/chat-sync.out")"
grep -Fq "until Orca restarts; run 'yard orca restart' or 'yard orca up'" "$TMP/chat-sync.out" \
  || fail "sync hid the pending saved Claude chat restart: $(cat "$TMP/chat-sync.out")"
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] || fail 'sync restarted Orca'
[ -e "$TMP/chat-dirty" ] || fail 'sync completed a reset that needs an Orca restart'
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
run_orca up --yes >"$TMP/chat-up.out" || fail 'up did not finish the saved Claude chat reset'
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq $((restart_count + 1)) ] \
  || fail 'up did not restart Orca exactly once for saved Claude chats'
grep -Fq 'Orca restarted; reset Claude chats leave Full access with their next message' "$TMP/chat-up.out" \
  || fail 'up hid the chat restart'
[ ! -e "$TMP/chat-dirty" ] || fail 'the pass after the restart did not complete the saved Claude chat reset'
chat_status
chat_status_lacks 'saved Claude chat' 'a completed saved Claude chat reset still warned'

# A reset found again after the restart warns; up still finishes after one restart.
cp "$TMP/invocation" "$TMP/chat-dirty"
touch "$TMP/chat-reset-needed" "$TMP/chat-reset-recurs"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/chat-plan.json"
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=apply \
  SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=orca-handler-test \
  SUBYARD_RESOURCE_BINDING="$(jq -r .binding "$TMP/chat-plan.json")" SUBYARD_RESOURCE_STEPS="$(jq -c .steps "$TMP/chat-plan.json")" \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >/dev/null \
  || fail 'a saved Claude chat reset pending again after the restart wedged up'
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq $((restart_count + 1)) ] \
  || fail 'up restarted Orca more than once for saved Claude chats'
chat_status
chat_status_has 'until Orca restarts' 'status hid a saved Claude chat reset pending again after the restart'
rm -f "$TMP/chat-reset-needed" "$TMP/chat-reset-recurs"
run_orca restart --yes >/dev/null
[ ! -e "$TMP/chat-dirty" ] || fail 'restart did not complete the saved Claude chat reset'

# A chat still needing a reset is reset before the restart, so one restart finishes it.
touch "$TMP/chat-reset-needed"
SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" restart >"$TMP/chat-restart-plan.json"
jq -e 'any(.steps[]; .id == "chat-permissions" and .decision == "apply"
  and .observed == "saved-claude-chat-reset-incomplete")' "$TMP/chat-restart-plan.json" >/dev/null \
  || fail "restart plan hid an incomplete saved Claude chat reset: $(cat "$TMP/chat-restart-plan.json")"
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
run_orca restart --yes >/dev/null || fail 'restart did not finish a pending saved Claude chat reset'
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq $((restart_count + 1)) ] \
  || fail 'restart needed more than one Orca restart for saved Claude chats'
[ ! -e "$TMP/chat-reset-needed" ] && [ ! -e "$TMP/chat-dirty" ] \
  || fail 'one restart did not finish the saved Claude chat reset'
SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" restart >"$TMP/chat-restart-plan.json"
jq -e 'any(.steps[]; .id == "chat-permissions" and .decision == "skip")' "$TMP/chat-restart-plan.json" >/dev/null \
  || fail 'a completed saved Claude chat reset still planned work'

# Up runs an approved chat step even when everything else is converged, and recovers corrupt state.
for chat_state in chat-reset-needed chat-state-unreadable; do
  touch "$TMP/$chat_state"
  ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/chat-plan.json"
  jq -e '[.steps[]|select(.decision != "skip")|.id] == ["chat-permissions"]' "$TMP/chat-plan.json" >/dev/null \
    || fail "up plan for $chat_state did not isolate the chat step: $(cat "$TMP/chat-plan.json")"
  restart_count="$(count_log 'systemctl restart subyard-orca.service')"
  run_orca up --yes >"$TMP/chat-up.out" || fail "up did not finish the saved Claude chat reset for $chat_state"
  if grep -Fq 'already converged' "$TMP/chat-up.out"; then fail "up skipped the approved chat step for $chat_state"; fi
  [ "$(count_log 'systemctl restart subyard-orca.service')" -eq $((restart_count + 1)) ] \
    || fail "up did not restart Orca exactly once for $chat_state"
  [ ! -e "$TMP/$chat_state" ] && [ ! -e "$TMP/chat-dirty" ] || fail "up did not complete the reset for $chat_state"
done

# A chat restart outside the approved plan is never performed.
chat_up_apply() {
  ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=apply \
    SUBYARD_RESOURCE_ACTION=up SUBYARD_OPERATION_ID=orca-handler-test \
    SUBYARD_RESOURCE_BINDING="$(jq -r .binding "$TMP/chat-plan.json")" SUBYARD_RESOURCE_STEPS="$(jq -c .steps "$TMP/chat-plan.json")" \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/chat-up.out" 2>&1
}
touch "$TMP/codex-defaults-drift"
ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/chat-plan.json"
jq -e 'any(.steps[]; .id == "chat-permissions" and .decision == "skip")
  and any(.steps[]; .id == "codex-defaults" and .decision == "apply")' "$TMP/chat-plan.json" >/dev/null \
  || fail "unexpected launch-default plan: $(cat "$TMP/chat-plan.json")"
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
# A change before the native guard makes the plan stale.
cp "$TMP/invocation" "$TMP/chat-dirty"
if chat_up_apply; then fail 'up applied a plan whose chat reset state changed'; fi
grep -Fq 'changed while the command ran' "$TMP/chat-up.out" || fail "stale chat state was not refused as stale: $(cat "$TMP/chat-up.out")"
rm -f "$TMP/chat-dirty"
# A reset during the approved launch-default repair is left pending with a warning.
touch "$TMP/chat-reset-during-apply"
chat_up_apply || fail "up failed on an unapproved chat restart: $(cat "$TMP/chat-up.out")"
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] \
  || fail 'up restarted Orca outside its approved plan'
grep -Fq "saved Claude chats await an Orca restart; run 'yard orca restart'" "$TMP/chat-up.out" \
  || fail "up hid an unapproved pending chat restart: $(cat "$TMP/chat-up.out")"
[ -e "$TMP/chat-dirty" ] && [ ! -e "$TMP/codex-defaults-drift" ] || fail 'up dropped a pending chat restart'
run_orca restart --yes >/dev/null
[ ! -e "$TMP/chat-dirty" ] || fail 'restart did not complete the pending chat reset'

# A helper that cannot report the reset state leaves the Git-approval risk visible.
touch "$TMP/chat-check-silent"
chat_status
chat_status_has "saved Claude chat reset state is unknown; they may still run Git without approval; run 'yard init' or 'yard orca up'" \
  'status hid an unknown saved Claude chat reset state'
rm -f "$TMP/chat-check-silent"

# An incomplete reset warns without making launch defaults look unready.
touch "$TMP/chat-reset-incomplete"
chat_status
chat_status_has 'Codex and Claude stock YOLO launch defaults disabled' 'an incomplete chat reset hid ready launch defaults'
chat_status_has 'saved Claude chat reset from Full access is incomplete' 'status hid an incomplete saved Claude chat reset'
chat_status_has 'if a chat still has Full access, switch it to Ask in an Orca client' \
  'status did not say how to finish an incomplete saved Claude chat reset'
chat_status_lacks 'until Orca restarts' 'an incomplete chat reset asked for a restart'
rm -f "$TMP/chat-reset-incomplete"

touch "$TMP/missing-dispatcher"
if run_orca up --yes >"$TMP/missing-dispatcher.out" 2>&1; then
  fail 'up reported full readiness with a missing automatic dispatcher'
fi
grep -Fq 'init' "$TMP/missing-dispatcher.out" || fail "missing dispatcher recovery was not actionable: $(cat "$TMP/missing-dispatcher.out")"
rm -f "$TMP/missing-dispatcher"

touch "$TMP/project-sync-fail"
if run_orca sync >"$TMP/sync-failure.out" 2>&1; then
  fail 'explicit sync skipped the hook and concealed its failure'
fi
rm -f "$TMP/project-sync-fail"

pairing_field_read_count="$(count_log '.pairing.url')"
ENVIRONMENT_PROFILES=orca run_orca status >"$TMP/status.out"
grep -Fq 'Orca profile selected for yard init' "$TMP/status.out" \
  || fail 'status did not confirm the selected Orca profile'
grep -Fq 'automatic project hook ready' "$TMP/status.out" \
  || fail 'status did not report automatic project hook readiness'
grep -Fq 'checkouts registered: 2/2' "$TMP/status.out" \
  || fail 'status did not report bounded project registration counts'
if grep -Fq 'orca://pair?' "$TMP/status.out"; then
  fail 'status exposed a pairing capability'
fi

# yard status asks readiness: silent JSON findings, each with a declared repair.
orca_verbs="$(sed -n 's/^ACTION="[^ ]* \([^ ]*\) .*/\1/p' "$ROOT/config/profiles/orca/resources/orca.res" | sort -u)"
orca_readiness() { # <expected finding ids> [<id>=<repair>...]
  local output pair
  output="$(ORCA_ADVERTISE_HOST=owner.example-tailnet.ts.net ORCA_HOST_PORT=17678 \
    "$ROOT/config/profiles/orca/resources/orca/handler.sh" readiness 2>"$TMP/readiness.err")" \
    || fail "readiness failed: $(cat "$TMP/readiness.err")"
  [ ! -s "$TMP/readiness.err" ] || fail "readiness was not silent: $(cat "$TMP/readiness.err")"
  [ "$(jq -r '[.findings[]?.id] | join(" ")' <<<"$output")" = "$1" ] || fail "readiness findings: $output"
  if [ -z "$1" ]; then
    [ "$output" = '{"state":"ready"}' ] || fail "converged readiness: $output"
    return
  fi
  jq -e '.state == "drift" and (keys == ["findings", "state"]) and all(.findings[]; keys == ["id", "reason", "repair"])' <<<"$output" >/dev/null \
    || fail "readiness response shape: $output"
  while IFS= read -r repair; do
    case "$repair" in
      init|migrate) ;;
      'orca '*) grep -Fxq "${repair#orca }" <<<"$orca_verbs" || fail "readiness repair names an undeclared verb: $repair" ;;
      *) fail "readiness repair is not a resource command: $repair" ;;
    esac
  done < <(jq -r '.findings[].repair' <<<"$output")
  for pair in "${@:2}"; do
    jq -e --arg id "${pair%%=*}" --arg repair "${pair#*=}" 'any(.findings[]; .id == $id and .repair == $repair)' <<<"$output" >/dev/null \
      || fail "readiness finding ${pair%%=*} lacks repair ${pair#*=}: $output"
  done
}
orca_readiness ''
touch "$TMP/codex-defaults-drift" "$TMP/project-counts-drift" "$TMP/missing-dispatcher"
rm -f "$TMP/discovery-active"
orca_readiness 'discovery-timer project-dispatcher launch-settings registration'
touch "$TMP/service-disabled"
orca_readiness ''
touch "$TMP/service-absent"
[ "$("$ROOT/config/profiles/orca/resources/orca/handler.sh" readiness)" = '{"state":"absent"}' ] ||
  fail 'readiness did not report a missing service as absent'
rm -f "$TMP/service-absent"
rm -f "$TMP/service-disabled" "$TMP/codex-defaults-drift" "$TMP/project-counts-drift" "$TMP/missing-dispatcher"
touch "$TMP/discovery-active"
cp "$TMP/invocation" "$TMP/chat-dirty"
orca_readiness 'chat-reset' 'chat-reset=orca restart'
rm -f "$TMP/chat-dirty"
touch "$TMP/chat-reset-incomplete"
orca_readiness 'chat-reset' 'chat-reset=orca sync'
rm -f "$TMP/chat-reset-incomplete"
touch "$TMP/yard-stopped"
if "$ROOT/config/profiles/orca/resources/orca/handler.sh" readiness >"$TMP/readiness-stopped.out" 2>&1; then
  fail 'readiness answered for a stopped yard'
fi
rm -f "$TMP/yard-stopped"
survival_status() { ENVIRONMENT_PROFILES=orca run_orca status >"$TMP/survival.out"; }
survival_has() { grep -Fq "$1" "$TMP/survival.out" || fail "$2: $(cat "$TMP/survival.out")"; }
survival_lacks() { if grep -Fq "$1" "$TMP/survival.out"; then fail "$2: $(cat "$TMP/survival.out")"; fi; }
survival_status
survival_has 'agents will survive logout and restart' 'status did not confirm protection without a daemon'
touch "$TMP/daemon-scope"
survival_status
survival_has 'agents survive logout and restart' 'status did not confirm a daemon in its scope'
rm -f "$TMP/linger"
touch "$TMP/legacy-unit-ordering" "$TMP/daemon-in-service"
survival_status
survival_has 'lingering disabled' 'status hid disabled lingering next to other gaps'
survival_has 'service ordering pending' 'status hid a legacy unit next to other gaps'
survival_has 'agents run inside the service' 'status hid agents inside the service next to other gaps'
survival_lacks 'survive logout and restart' 'status confirmed protection despite gaps'
touch "$TMP/linger"
rm -f "$TMP/legacy-unit-ordering" "$TMP/daemon-in-service"
# Each gap alone must withhold both confirmations.
for daemon in present absent; do
  if [ "$daemon" = present ]; then touch "$TMP/daemon-scope"; else rm -f "$TMP/daemon-scope"; fi
  for gap in no-linger legacy-unit-ordering daemon-in-service; do
    if [ "$gap" = no-linger ]; then rm -f "$TMP/linger"; else touch "$TMP/$gap"; fi
    survival_status
    survival_lacks 'survive logout and restart' "status confirmed protection with $gap and daemon $daemon"
    touch "$TMP/linger"
    rm -f "$TMP/legacy-unit-ordering" "$TMP/daemon-in-service"
  done
done
for fault in fail-service-scan fail-manager-state no-user-manager fail-user-bus; do
  touch "$TMP/$fault"
  survival_status
  survival_has 'agent survival unknown' "status hid $fault"
  survival_lacks 'survive logout and restart' "status confirmed protection under $fault"
  rm -f "$TMP/$fault"
done
touch "$TMP/fail-service-scan"
survival_status
survival_has 'service processes unreadable' 'status mislabeled a failed service read'
survival_lacks 'user manager unavailable' 'status blamed the user manager for a failed service read'
rm -f "$TMP/fail-service-scan"
touch "$TMP/daemon-in-service" "$TMP/fail-manager-state"
survival_status
survival_has 'agents run inside the service' 'status hid agents inside the service next to an unreadable manager'
survival_has 'user manager unavailable' 'status hid an unreadable manager next to agents inside the service'
rm -f "$TMP/daemon-in-service" "$TMP/fail-manager-state"
# The real service scan, over live processes.
scan_with() { printf '%s\n' "$@" >"$TMP/service-pids"; survival_status; }
# A failed assertion must not leave these fixtures holding the caller's output open.
scan_fixtures=()
trap 'kill "${scan_fixtures[@]}" 2>/dev/null || true; rm -rf "$TMP"' EXIT
/bin/sleep 300 &
scan_plain=$!
scan_fixtures+=("$scan_plain")
(exec -a /srv/agents/orca/daemon-entry.js /bin/sleep 300) &
scan_daemon=$!
scan_fixtures+=("$scan_daemon")
script -qfc 'exec /bin/sleep 300' /dev/null </dev/null >/dev/null &
scan_script=$!
scan_fixtures+=("$scan_script")
scan_deadline=$((SECONDS + 10))
until scan_terminal="$(pgrep -P "$scan_script" -x sleep)"; do
  [ "$SECONDS" -lt "$scan_deadline" ] || fail 'scan fixture terminal did not start'
  sleep 0.1
done
scan_fixtures+=("$scan_terminal")
until grep -Fq 'daemon-entry' "/proc/$scan_daemon/cmdline" 2>/dev/null; do
  [ "$SECONDS" -lt "$scan_deadline" ] || fail 'scan fixture daemon did not start'
  sleep 0.1
done
scan_with "$scan_plain"
survival_has 'agents will survive logout and restart' 'scan flagged a process without a daemon or terminal'
scan_with "$scan_plain" 999999999
survival_has 'agents will survive logout and restart' 'scan failed on a process that exited'
scan_with "$scan_plain" "$scan_daemon"
survival_has 'agents run inside the service' 'scan missed a daemon inside the service'
survival_lacks 'survive logout and restart' 'scan confirmed protection with a daemon inside the service'
scan_with "$scan_plain" "$scan_terminal"
survival_has 'agents run inside the service' 'scan missed a local terminal inside the service'
survival_lacks 'survive logout and restart' 'scan confirmed protection with a local terminal inside the service'
touch "$TMP/fail-service-read"
scan_with "$scan_daemon"
survival_has 'service processes unreadable' 'scan treated a failed read as an empty service'
survival_lacks 'survive logout and restart' 'scan confirmed protection after a failed read'
kill "${scan_fixtures[@]}" 2>/dev/null || true
wait "$scan_plain" "$scan_daemon" "$scan_script" 2>/dev/null || true
trap 'rm -rf "$TMP"' EXIT
rm -f "$TMP/fail-service-read" "$TMP/service-pids"
touch "$TMP/no-orca-unit"
survival_status
survival_lacks 'survive' 'status reported agent survival without an Orca unit'
survival_lacks 'lingering disabled' 'status warned about lingering without an Orca unit'
rm -f "$TMP/no-orca-unit"
ENVIRONMENT_PROFILES='' run_orca status >"$TMP/status-unselected.out"
grep -Fq 'Orca profile is not selected in ENVIRONMENT_PROFILES' "$TMP/status-unselected.out" \
  || fail 'status did not warn that yard init will omit the Orca profile'
[ "$(count_log '.pairing.url')" -eq "$pairing_field_read_count" ] \
  || fail 'status read a pairing capability from readiness state'
touch "$TMP/project-counts-fail"
ENVIRONMENT_PROFILES=orca run_orca status >"$TMP/status-counts-fail.out"
grep -Fq 'project registration status unavailable' "$TMP/status-counts-fail.out" \
  || fail 'status did not report unavailable project registration counts'
if grep -Fq 'while service is not ready' "$TMP/status-counts-fail.out"; then
  fail 'status blamed service readiness for an independent project count failure'
fi
rm -f "$TMP/project-counts-fail"

restart_count="$(count_log 'systemctl restart subyard-orca.service')"
run_orca restart --yes >"$TMP/restart.out"
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq $((restart_count + 1)) ] \
  || fail 'restart did not restart the existing Orca service'
grep -Fq 'Orca service restarted' "$TMP/restart.out" \
  || fail 'restart did not confirm recovery'
if grep -Fq 'orca://pair?' "$TMP/restart.out"; then
  fail 'restart exposed a pairing capability'
fi
[ "$(count_log '.pairing.url')" -eq "$pairing_field_read_count" ] \
  || fail 'restart read a pairing capability from readiness state'

run_orca logs >"$TMP/logs.out"
grep -Fq 'journalctl --no-pager -u subyard-orca.service -n 18000' "$ORCA_TEST_LOG" \
  || fail 'logs did not bound journal output to the latest 18000 lines'
run_orca logs --follow >"$TMP/logs-follow.out"
grep -Fq 'journalctl --no-pager -u subyard-orca.service -n 18000 --follow' \
  "$ORCA_TEST_LOG" \
  || fail 'logs --follow did not request bounded history followed by live output'
if run_orca logs --tail >"$TMP/logs-invalid.out" 2>&1; then
  fail 'logs accepted an unsupported option'
fi

touch "$TMP/project-counts-drift"
if run_orca pair --yes >"$TMP/pair-drift.out" 2>&1; then
  fail 'pair returned a link while canonical project registration was incomplete'
fi
if grep -Fq 'orca://pair?' "$TMP/pair-drift.out"; then
  fail 'pair exposed a capability before project registration converged'
fi
rm -f "$TMP/project-counts-drift"

# A client update writes a second ready record to the same descriptor. Up
# must leave the service alone and pair must restart it for a fresh link.
newer="${ORCA_VERSION%.*}.$((${ORCA_VERSION##*.} + 1))"
activation="${ready_file%/*}/config/orca/.orca-remote/orcad-active.json"
mkdir -p "${activation%/*}"
printf '{"schemaVersion":1,"active":"0.1.0+aaaaaaaaaaaa","activeAppVersion":"%s"}\n' "$newer" >"$activation"
printf '%s\n' '{"type":"orca_server_ready","schemaVersion":1,"health":{"buildVersion":"0.1.0+aaaaaaaaaaaa"},"pairing":{"available":false,"reason":"disabled_by_operator"}}' >>"$ready_file"
run_orca status >"$TMP/updated-status.out"
grep -Fq "server $newer is newer than the pinned package $ORCA_VERSION" "$TMP/updated-status.out" \
  || fail 'status hid the client-updated server version'
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
run_orca up --yes >/dev/null
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] \
  || fail 'up restarted a ready client-updated server'

sync_count="$(count_log 'env SUBYARD_ORCA_REGISTRATION_SCOPE=conditional /usr/local/libexec/subyard/projects-changed.d/orca')"
mobile_pairing="$(run_orca pair --mobile --yes | tail -n1)"
[ "$mobile_pairing" = 'orca://pair?code=mobile-fixture' ] \
  || fail 'mobile pair did not return the stock mobile startup link'
[ ! -e "$mobile_request" ] || fail 'mobile pairing request survived a successful restart'
[ "$(count_log 'orca-ide mobile=1')" -eq 1 ] \
  || fail 'capture wrapper did not add mobile pairing exactly once'
[ "$(stat -c %a "$ready_file")" = 600 ] || fail 'mobile capture changed readiness mode'
[ "$(count_log 'env SUBYARD_ORCA_REGISTRATION_SCOPE=conditional /usr/local/libexec/subyard/projects-changed.d/orca')" \
  -eq $((sync_count + 1)) ] \
  || fail 'mobile pair did not reconcile canonical project roots before returning the link'

pairing="$(run_orca pair --yes | tail -n1)"
[ "$pairing" = 'orca://pair?code=runtime-fixture' ] \
  || fail 'ordinary pair did not return the stock runtime startup link after mobile pairing'
[ "$(count_log 'orca-ide mobile=1')" -eq 1 ] \
  || fail 'ordinary pairing reused the mobile one-shot request'
grep -Fq 'systemctl restart subyard-orca.service' "$ORCA_TEST_LOG" \
  || fail 'pair did not mint a fresh startup offer'
[ "$(count_log 'env SUBYARD_ORCA_REGISTRATION_SCOPE=conditional /usr/local/libexec/subyard/projects-changed.d/orca')" \
  -eq $((sync_count + 2)) ] \
  || fail 'pair did not reconcile canonical project roots before returning the link'

# The engine returns the link to another program through its own descriptor.
exec 7>"$TMP/pair-link"
SUBYARD_RESOURCE_OUTPUT_FD=7 run_orca pair --yes >"$TMP/pair-fd.out" 2>&1
exec 7>&-
[ "$(cat "$TMP/pair-link")" = 'orca://pair?code=runtime-fixture' ] || fail 'pair did not return the link through the engine descriptor'
if grep -Fq 'orca://pair?' "$TMP/pair-fd.out"; then
  fail 'pair printed a link that the engine returns itself'
fi

touch "$TMP/wrong-pairing-scope"
if run_orca pair --mobile --yes >"$TMP/pair-wrong-scope.out" 2>&1; then
  fail 'mobile pair accepted a runtime-scope readiness result'
fi
if grep -Fq 'orca://pair?' "$TMP/pair-wrong-scope.out"; then
  fail 'wrong-scope mobile pairing exposed a capability'
fi
[ ! -e "$mobile_request" ] || fail 'wrong-scope pairing retained a request'
rm -f "$TMP/wrong-pairing-scope"

touch "$TMP/fail-restart"
if run_orca pair --mobile --yes >"$TMP/pair-restart-failure.out" 2>&1; then
  fail 'mobile pair accepted a failed restart'
fi
if grep -Fq 'orca://pair?' "$TMP/pair-restart-failure.out"; then
  fail 'failed restart exposed a pairing capability'
fi
[ ! -e "$mobile_request" ] || fail 'failed restart retained a request'
rm -f "$TMP/fail-restart"

touch "$TMP/fail-orca-cli"
if run_orca pair --mobile --yes >"$TMP/pair-cli-failure.out" 2>&1; then
  fail 'mobile pair accepted a failed stock CLI'
fi
[ ! -e "$mobile_request" ] || fail 'failed stock CLI retained a request'
rm -f "$TMP/fail-orca-cli"
run_orca restart --yes >/dev/null

touch "$TMP/unready-orca"
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
if run_orca pair --mobile --yes >"$TMP/pair-unready.out" 2>&1; then
  fail 'mobile pair accepted an unready restart'
fi
if grep -Fq 'orca://pair?' "$TMP/pair-unready.out"; then
  fail 'unready mobile pairing exposed a capability'
fi
[ ! -e "$mobile_request" ] || fail 'unready restart retained a request'
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq $((restart_count + 1)) ] \
  || fail 'unready mobile pairing did not reach the restart path'
rm -f "$TMP/unready-orca"
run_orca restart --yes >/dev/null

touch "$TMP/fail-mobile-request"
if run_orca pair --mobile --yes >"$TMP/pair-request-failure.out" 2>&1; then
  fail 'mobile pair accepted a failed request installation'
fi
[ ! -e "$mobile_request" ] || fail 'failed request installation retained a request'
rm -f "$TMP/fail-mobile-request"

touch "$TMP/fail-after-mobile-request"
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
if run_orca pair --mobile --yes >"$TMP/pair-request-after-failure.out" 2>&1; then
  fail 'mobile pair accepted a request transport failure after creation'
fi
if grep -Fq 'orca://pair?' "$TMP/pair-request-after-failure.out"; then
  fail 'request transport failure exposed a pairing capability'
fi
[ ! -e "$mobile_request" ] || fail 'request transport failure retained a request'
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] \
  || fail 'request transport failure restarted the service'
rm -f "$TMP/fail-after-mobile-request"

pairing="$(run_orca pair --yes | tail -n1)"
[ "$pairing" = 'orca://pair?code=runtime-fixture' ] \
  || fail 'ordinary pair did not recover after request transport failure'

touch "$TMP/signal-mobile-request"
restart_count="$(count_log 'systemctl restart subyard-orca.service')"
signal_status=0
if run_orca pair --mobile --yes >"$TMP/pair-request-signal.out" 2>&1; then
  fail 'mobile pair ignored a signal after request creation'
else
  signal_status=$?
fi
[ "$signal_status" -eq 143 ] || fail 'mobile pair did not return TERM status after request creation'
if grep -Fq 'orca://pair?' "$TMP/pair-request-signal.out"; then
  fail 'signaled mobile pairing exposed a capability'
fi
[ ! -e "$mobile_request" ] || fail 'signaled mobile pairing retained a request'
[ "$(count_log 'systemctl restart subyard-orca.service')" -eq "$restart_count" ] \
  || fail 'signaled mobile pairing restarted the service'
rm -f "$TMP/signal-mobile-request"

pairing="$(run_orca pair --yes | tail -n1)"
[ "$pairing" = 'orca://pair?code=runtime-fixture' ] \
  || fail 'ordinary pair did not recover after a signaled mobile request'

: >"$mobile_request"
if run_orca pair --mobile --yes >"$TMP/pair-request-pending.out" 2>&1; then
  fail 'mobile pair overwrote an existing request'
fi
[ -e "$mobile_request" ] || fail 'failed noclobber request installation removed the pending request'
rm -f "$mobile_request"

pairing="$(run_orca pair --yes | tail -n1)"
[ "$pairing" = 'orca://pair?code=runtime-fixture' ] \
  || fail 'ordinary pair did not recover after failed mobile pairing'
run_orca sync >/dev/null
grep -Eq 'runuser -u dev -- env SUBYARD_ORCA_REGISTRATION_SCOPE=[0-9a-f]{64} /usr/local/libexec/subyard/projects-changed\.d/orca' "$ORCA_TEST_LOG" \
  || fail 'sync did not invoke the resource-owned project hook as dev'

mkdir -p "$ORCA_TEST_GUEST/srv/agents/orca/state"
touch "$ORCA_TEST_GUEST/srv/agents/orca/state/persisted-grant"
run_orca down --yes >/dev/null
assert_down 'down'
grep -Fq 'systemctl disable --now subyard-orca.service' "$ORCA_TEST_LOG" \
  || fail 'down did not stop the profile-owned service'

ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
grep -Fxq 'tcp:127.0.0.1:17678' "$ORCA_TEST_ROUTE" \
  || fail 'SSH mode was not limited to owner loopback'
[ -f "$ORCA_TEST_GUEST/srv/agents/orca/state/persisted-grant" ] \
  || fail 'down/up removed persistent Orca state'
assert_guest_staging_clean 'successful up'

pairing="$(ORCA_TEST_ADVERTISE=127.0.0.1 run_orca pair --yes | tail -n1)"
[ "$pairing" = 'orca://pair?code=runtime-fixture' ] \
  || fail 'repeated pair did not return the stock startup link'

run_orca down --yes >/dev/null
assert_down 'second down'

touch "$TMP/fail-cleanup-once"
if ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >"$TMP/cleanup-failure.out" 2>&1; then
  fail 'guest staging cleanup failure was accepted'
fi
rm -f "$TMP/fail-cleanup-once"
assert_down 'cleanup failure'
assert_guest_staging_clean 'cleanup failure retry'

touch "$TMP/fail-push"
if ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >"$TMP/push-failure.out" 2>&1; then
  fail 'injected guest push failure was accepted'
fi
rm -f "$TMP/fail-push"
assert_down 'push failure'
assert_guest_staging_clean 'push failure'

touch "$TMP/fail-route"
if ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >"$TMP/route-failure.out" 2>&1; then
  fail 'injected owner route failure was accepted'
fi
rm -f "$TMP/fail-route"
assert_down 'route failure rollback'
assert_guest_staging_clean 'route failure rollback'

touch "$TMP/fail-service-ready"
if ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >"$TMP/readiness-failure.out" 2>&1; then
  fail 'injected service readiness failure was accepted'
fi
rm -f "$TMP/fail-service-ready"
assert_down 'readiness failure rollback'
assert_guest_staging_clean 'readiness failure rollback'

# A device read that fails once the service runs, in the publication or in the rollback, does not
# end the rollback: the service still stops and the closing message names the unread route.
for fault in '' fail-service-ready; do
  touch "$TMP/fail-device-list-started" ${fault:+"$TMP/$fault"}
  if ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >"$TMP/rollback-read.out" 2>&1; then
    fail "up accepted a failed device read ($fault)"
  fi
  rm -f "$TMP/fail-device-list-started" ${fault:+"$TMP/$fault"}
  assert_down "rollback with a failed read ($fault)"
  grep -Fq "the owner route may still be published, run 'yard orca down'" "$TMP/rollback-read.out" \
    || { cat "$TMP/rollback-read.out" >&2; fail "the rollback did not report the unread route ($fault)"; }
done

if ORCA_ADVERTISE_HOST='https://bad/path' ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE=prepare \
  "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/invalid.out" 2>&1; then
  fail 'unsafe advertised hostname was accepted'
fi
grep -Fq 'without scheme, path or port' "$TMP/invalid.out" \
  || fail 'unsafe hostname failure was not actionable'

# `orca remove` takes Orca out of this yard by fixed paths: success means the
# native verifier holds and the runtime observer reports absent. State, the
# orca-ide package and lingering stay; `orca up` installs Orca again.
# The profile's one fixed-path list.
mapfile -t orca_remove_paths < <(awk '$1 ~ /^(unit|unit-helper|path)$/ {print $2}' "$ROOT/config/profiles/orca/resources/orca/fixed-paths")
[ "${#orca_remove_paths[@]}" -ge 14 ] || fail 'the Orca fixed-path list is incomplete'
# Unit entries must name each Orca unit's file in the units' order; a swapped
# or foreign entry makes the handler refuse to start.
fixed_check="$TMP/fixed-paths-check"
mkdir -p "$fixed_check/config/profiles"
cp -a "$ROOT/config/profiles/orca" "$fixed_check/config/profiles/orca"
# The copied handler resolves the dispatcher and shared scripts from its source root.
ln -s "$ROOT/scripts" "$fixed_check/scripts"
ln -s "$ROOT/config/projects-changed.sh" "$fixed_check/config/projects-changed.sh"
for change in swap foreign; do
  listing="$fixed_check/config/profiles/orca/resources/orca/fixed-paths"
  cp "$ROOT/config/profiles/orca/resources/orca/fixed-paths" "$listing"
  case "$change" in
    swap) sed -i 's#^unit /etc/systemd/system/subyard-orca-discovery.timer$#unit /etc/systemd/system/subyard-orca-discovery.TMP#;
      s#^unit /etc/systemd/system/subyard-orca-discovery.service$#unit /etc/systemd/system/subyard-orca-discovery.timer#;
      s#^unit /etc/systemd/system/subyard-orca-discovery.TMP$#unit /etc/systemd/system/subyard-orca-discovery.service#' "$listing" ;;
    foreign) sed -i 's#^unit /etc/systemd/system/subyard-orca-discovery.timer$#unit /etc/systemd/system/cron.service#' "$listing" ;;
  esac
  if SUBYARD_RESOURCE_MODE=prepare "$fixed_check/config/profiles/orca/resources/orca/handler.sh" is-up >"$TMP/fixed-$change.out" 2>&1; then
    fail "a $change unit entry in the fixed-path list was accepted"
  fi
  grep -Fq 'invalid Orca fixed unit file list' "$TMP/fixed-$change.out" || { cat "$TMP/fixed-$change.out" >&2; fail "a $change unit entry was not refused as an invalid unit list"; }
done
assert_orca_removed() {
  local path
  for path in "${orca_remove_paths[@]}"; do
    [ ! -e "$ORCA_TEST_GUEST$path" ] && [ ! -L "$ORCA_TEST_GUEST$path" ] || fail "$1 left $path"
  done
  assert_down "$1"
  [ ! -e "$TMP/discovery-active" ] && [ ! -e "$TMP/discovery-enabled" ] || fail "$1 left discovery scheduled"
  [ -f "$ORCA_TEST_GUEST/srv/agents/orca/state/persisted-grant" ] || fail "$1 removed Orca state"
  ! grep -Eq 'apt-get (remove|purge)|dpkg (-r|-P|--remove|--purge)|disable-linger' "$ORCA_TEST_LOG" \
    || fail "$1 removed the Orca package or lingering"
  jq -e '.state == "absent" and .actual == "" and .desired == ""' \
    <<<"$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe </dev/null)" >/dev/null \
    || fail "$1 left an installed Orca contract"
}
mkdir -p "$ORCA_TEST_GUEST/srv/agents/orca/state"
touch "$ORCA_TEST_GUEST/srv/agents/orca/state/persisted-grant"
# A newly declared path must participate in observation, apply refusal and removal.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
(
  profile_copy="$fixed_check/config/profiles/orca/resources/orca"
  resource_path=/usr/local/libexec/subyard/orca-test-fixed-path
  cp "$ROOT/config/profiles/orca/resources/orca/fixed-paths" "$profile_copy/fixed-paths"
  printf '\npath %s\n' "$resource_path" >>"$profile_copy/fixed-paths"
  ROOT="$fixed_check"
  observer="$profile_copy/handler.sh"
  "$observer" _runtime-contract observe </dev/null | jq -e '.state == "current"' >/dev/null \
    || fail 'an absent additional fixed path changed readiness'
  printf 'retained\n' >"$TMP/fixed-path-target"
  ln -s "$TMP/fixed-path-target" "$ORCA_TEST_GUEST$resource_path"
  observation="$("$observer" _runtime-contract observe </dev/null)"
  jq -e '.state == "stale" and .actual != .desired' <<<"$observation" >/dev/null \
    || fail 'observation ignored the newly declared symbolic link'
  nonce=00112233445566778899aabbccddeeff
  if SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE="$nonce" "$observer" _runtime-contract apply orca-fixed-path \
    "$(jq -r .actual <<<"$observation")" "$(jq -r .desired <<<"$observation")" >"$TMP/fixed-apply.out" 2>&1 </dev/null; then
    fail 'apply accepted the newly declared symbolic link'
  fi
  grep -Fxq "subyard-profile-runtime-diagnostic-v1 $nonce apply yard-local" "$TMP/fixed-apply.out" \
    || fail 'apply did not report a yard-local refusal'
  run_orca remove --yes >/dev/null
  [ ! -L "$ORCA_TEST_GUEST$resource_path" ] && [ ! -e "$ORCA_TEST_GUEST$resource_path" ] \
    || fail 'remove left the newly declared path'
  [ "$(cat "$TMP/fixed-path-target")" = retained ] || fail 'remove followed the symbolic link'
)
find "$fixed_check" -depth -delete
for installation in full half-applied symlinked; do
  ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
  case "$installation" in
    half-applied)
      # An interrupted older apply: no marker, an older hook and discovery helper.
      rm -f "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration.sha256" \
        "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration/main.py"
      printf '#!/bin/sh\nexit 1\n' >"$ORCA_TEST_GUEST/usr/local/libexec/subyard/projects-changed.d/orca"
      printf '#!/bin/sh\nexit 1\n' >"$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration/discover"
      ;;
    symlinked)
      # A symbolic link at a fixed path is removed itself; its target stays.
      rm -f "$ORCA_TEST_GUEST/etc/profile.d/subyard-orca-codex.sh"
      ln -s "$ORCA_TEST_GUEST/tmp/unrelated" "$ORCA_TEST_GUEST/etc/profile.d/subyard-orca-codex.sh"
      ;;
  esac
  hook_runs="$(( $(count_log 'runuser -u dev -- /usr/local/libexec/subyard/projects-changed.d/orca') + $(count_log ' -- /usr/local/libexec/subyard/orca-ingress down') + $(count_log ' -- /usr/local/libexec/subyard/orca-registration/discover') ))"
  run_orca remove --yes >"$TMP/remove-$installation.out" 2>&1 || { cat "$TMP/remove-$installation.out" >&2; fail "orca remove of a $installation Orca failed"; }
  # The only guest helper that may run is the unit's own ExecStopPost while the
  # unit stops; remove itself never invokes an installed helper.
  [ "$(( $(count_log 'runuser -u dev -- /usr/local/libexec/subyard/projects-changed.d/orca') + $(count_log ' -- /usr/local/libexec/subyard/orca-ingress down') + $(count_log ' -- /usr/local/libexec/subyard/orca-registration/discover') ))" -eq "$hook_runs" ] \
    || fail "orca remove of a $installation Orca invoked an installed helper directly (only the unit's own ExecStopPost may run one)"
  assert_orca_removed "orca remove of a $installation Orca"
  [ -f "$ORCA_TEST_GUEST/tmp/unrelated" ] || fail 'orca remove followed a symbolic link'
done
# Observe-time faults of an installed Orca are explicit stale states: the
# release apply ends in the typed yard-local failure, so the yard waits for its
# init and `orca remove` takes Orca out.
export SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE=00112233445566778899aabbccddeeff
for fault in native-catalog unsafe-link linked-codex-dir linked-discover; do
  ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
  case "$fault" in
    native-catalog) touch "$TMP/project-counts-fail"; phase=verify ;;
    unsafe-link)
      printf 'kept\n' >"$TMP/link-target"
      rm -f "$ORCA_TEST_GUEST/usr/local/libexec/subyard/projects-changed.d/orca"
      ln -s "$TMP/link-target" "$ORCA_TEST_GUEST/usr/local/libexec/subyard/projects-changed.d/orca"
      phase=apply ;;
    linked-codex-dir)
      # The fixed path is the orca-codex directory itself.
      mkdir -p "$TMP/link-dir"
      printf 'kept\n' >"$TMP/link-dir/codex"
      cp "$TMP/link-dir/codex" "$TMP/link-target"
      rm -rf "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-codex"
      ln -s "$TMP/link-dir" "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-codex"
      phase=apply ;;
    linked-discover)
      printf 'kept\n' >"$TMP/link-target"
      rm -f "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration/discover"
      ln -s "$TMP/link-target" "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration/discover"
      phase=apply ;;
  esac
  observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe </dev/null)" \
    || fail "a $fault fault failed observation instead of reporting stale"
  jq -e '.state == "stale" and .actual != .desired' <<<"$observation" >/dev/null || fail "a $fault fault was not observed as stale"
  if "$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract apply orca-fault \
    "$(jq -r .actual <<<"$observation")" "$(jq -r .desired <<<"$observation")" >"$TMP/fault-$fault.out" 2>&1 </dev/null; then
    fail "the apply of a $fault fault succeeded"
  fi
  grep -Fxq "subyard-profile-runtime-diagnostic-v1 $SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE $phase yard-local" "$TMP/fault-$fault.out" \
    || { cat "$TMP/fault-$fault.out" >&2; fail "the apply of a $fault fault was not a typed yard-local failure"; }
  [ "$fault" = native-catalog ] || [ "$(cat "$TMP/link-target")" = kept ] || fail "an apply wrote through an unsafe symbolic link ($fault)"
  [ "$fault" != linked-codex-dir ] || [ "$(cat "$TMP/link-dir/codex")" = kept ] || fail 'an apply wrote through a linked orca-codex directory'
  run_orca remove --yes >"$TMP/remove-$fault.out" 2>&1 || { cat "$TMP/remove-$fault.out" >&2; fail "orca remove after a $fault fault failed"; }
  assert_orca_removed "orca remove after a $fault fault"
  [ "$fault" = native-catalog ] || [ "$(cat "$TMP/link-target")" = kept ] || fail "orca remove followed an unsafe symbolic link ($fault)"
  [ "$fault" != linked-codex-dir ] || [ "$(cat "$TMP/link-dir/codex")" = kept ] || fail 'orca remove followed a linked orca-codex directory'
  rm -f "$TMP/project-counts-fail"
done
# A native catalog read that Incus cannot complete is a blocking failure in
# observe and in the apply's verify, with no yard-local record; only a guest
# that ran and failed (above) makes the runtime stale.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
printf '1\n' >"$TMP/transport-owner-host-calls"
rm -f "$TMP/owner-host-count"
if "$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe >"$TMP/catalog-transport.out" 2>&1 </dev/null; then
  fail 'observe concealed a native catalog transport failure'
fi
! grep -Fq 'subyard-profile-runtime-diagnostic-v1' "$TMP/catalog-transport.out" || fail 'observe classified a catalog transport failure'
rm -f "$TMP/transport-owner-host-calls" "$TMP/owner-host-count"
rm -f "$ORCA_TEST_GUEST/usr/local/libexec/subyard/orca-registration.sha256"
observation="$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe </dev/null)"
jq -e '.state == "stale"' <<<"$observation" >/dev/null || fail 'a missing marker was not stale before the verify transport case'
# The apply's own first read succeeds; the verify read fails in the transport.
printf '2\n' >"$TMP/transport-owner-host-calls"
rm -f "$TMP/owner-host-count"
if "$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract apply orca-catalog \
  "$(jq -r .actual <<<"$observation")" "$(jq -r .desired <<<"$observation")" >"$TMP/catalog-verify-transport.out" 2>&1 </dev/null; then
  fail 'the apply concealed a verify catalog transport failure'
fi
[ "$(cat "$TMP/owner-host-count")" -ge 2 ] || fail 'the verify catalog read did not run'
! grep -Fq 'subyard-profile-runtime-diagnostic-v1' "$TMP/catalog-verify-transport.out" \
  || { cat "$TMP/catalog-verify-transport.out" >&2; fail 'a verify catalog transport failure was reported as yard-local'; }
rm -f "$TMP/transport-owner-host-calls" "$TMP/owner-host-count"
run_orca remove --yes >/dev/null || fail 'orca remove after the catalog transport cases failed'
unset SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE
# A second remove is a no-op.
assessment="$(SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" remove)"
jq -e '.action == "remove" and .changed == false and all(.steps[]; .decision == "skip")' <<<"$assessment" >/dev/null \
  || fail "orca remove of a removed Orca planned changes: $assessment"
run_orca remove --yes >/dev/null || fail 'a repeated orca remove failed'
# A main unit that does not stop keeps its guard, unit and helper files; the
# remove fails and lists every unmet item, and a rerun after the fix converges.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
touch "$TMP/fail-remove-stop"
if run_orca remove --yes >"$TMP/remove-stop.out" 2>&1; then fail 'orca remove concealed a unit that did not stop'; fi
grep -Fq 'subyard-orca.service: active/' "$TMP/remove-stop.out" &&
  grep -Fq '/etc/systemd/system/subyard-orca.service: present' "$TMP/remove-stop.out" &&
  grep -Fq '/usr/local/libexec/subyard/orca-ingress: present' "$TMP/remove-stop.out" \
  || { cat "$TMP/remove-stop.out" >&2; fail 'orca remove did not list every unmet item'; }
[ -e "$ORCA_TEST_INGRESS" ] && [ -e "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service" ] &&
  [ -e "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca-discovery.timer" ] &&
  [ -e "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca-discovery.service" ] \
  || fail 'orca remove dropped the guard or a unit file of a running Orca'
[ ! -e "$ORCA_TEST_GUEST/usr/local/libexec/subyard/projects-changed.d/orca" ] || fail 'a running unit stopped the other removal steps'
rm -f "$TMP/fail-remove-stop"
run_orca remove --yes >/dev/null || fail 'orca remove did not converge on rerun after a failed stop'
assert_orca_removed 'orca remove after a failed stop'
# A unit whose file an earlier partial remove deleted still stops: stop and
# disable are separate.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
rm -f "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service"
run_orca remove --yes >/dev/null || fail 'orca remove of a running unit without its file failed'
assert_orca_removed 'orca remove of a running unit without its file'
# A unit path that is a symbolic link to another unit is removed as a link; the
# unit it names is never stopped or disabled.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
printf '[Unit]\nDescription=not Orca\n' >"$ORCA_TEST_GUEST/etc/systemd/system/cron.service"
rm -f "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca-discovery.service"
ln -s "$ORCA_TEST_GUEST/etc/systemd/system/cron.service" "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca-discovery.service"
run_orca remove --yes >"$TMP/remove-alias.out" 2>&1 || { cat "$TMP/remove-alias.out" >&2; fail 'orca remove of an aliased unit path failed'; }
! grep -Eq 'remove systemctl (stop|disable) (cron|subyard-orca-discovery)\.service' "$ORCA_TEST_LOG" \
  || fail 'orca remove stopped or disabled the unit an aliased unit path names'
[ -f "$ORCA_TEST_GUEST/etc/systemd/system/cron.service" ] || fail 'orca remove followed an aliased unit path'
assert_orca_removed 'orca remove of an aliased unit path'
rm -f "$ORCA_TEST_GUEST/etc/systemd/system/cron.service"
# A failed Incus read never looks like absence, and the receipt that proves the
# device is Orca's stays until the device is confirmed gone.
for calls in '2 3' 4; do
  ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
  printf '%s\n' $calls >"$TMP/fail-device-list-calls"
  rm -f "$TMP/device-list-count"
  if run_orca remove --yes >"$TMP/remove-list.out" 2>&1; then fail "orca remove concealed a failed device list ($calls)"; fi
  [ -n "$(cat "$TMP/config-user.subyard.resource.orca-server" 2>/dev/null)" ] \
    || fail "orca remove cleared the route receipt after a failed device list ($calls)"
  rm -f "$TMP/fail-device-list-calls" "$TMP/device-list-count"
  run_orca remove --yes >/dev/null || fail "orca remove did not converge after a failed device list ($calls)"
  assert_orca_removed "orca remove after a failed device list ($calls)"
done
# A same-name link at the main unit path is the Orca unit itself, with or
# without a daemon-reload: the plan shows its stop, the unit stops before its
# guard and helpers go, and the link is removed.
for reload in no-daemon-reload daemon-reload; do
  ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
  mkdir -p "$ORCA_TEST_GUEST/opt/units"
  mv "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service" "$ORCA_TEST_GUEST/opt/units/subyard-orca.service"
  ln -s "$ORCA_TEST_GUEST/opt/units/subyard-orca.service" "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca.service"
  [ "$reload" = no-daemon-reload ] || printf 'systemctl daemon-reload\n' >>"$ORCA_TEST_LOG"
  plan="$(SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" remove)"
  jq -e '.steps[] | select(.id == "unit-subyard-orca-service") | .decision == "apply" and (.observed | startswith("active/"))' <<<"$plan" >/dev/null \
    || fail "a same-name main unit link hid the stop from the remove plan ($reload): $plan"
  run_orca remove --yes >"$TMP/remove-same-name.out" 2>&1 || { cat "$TMP/remove-same-name.out" >&2; fail "orca remove of a same-name unit link failed ($reload)"; }
  grep -Fq 'remove systemctl stop subyard-orca.service' "$ORCA_TEST_LOG" || fail "orca remove did not stop a same-name linked main unit ($reload)"
  [ -f "$ORCA_TEST_GUEST/opt/units/subyard-orca.service" ] || fail 'orca remove followed a same-name unit link'
  assert_orca_removed "orca remove of a same-name unit link ($reload)"
  rm -rf "$ORCA_TEST_GUEST/opt/units"
done
# A table without the Orca input chain is foreign: untouched, with a warning.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
touch "$TMP/keep-ingress-on-stop" "$TMP/nft-no-chain"
run_orca remove --yes >"$TMP/remove-no-chain.out" 2>&1 || { cat "$TMP/remove-no-chain.out" >&2; fail 'orca remove with a chainless table failed'; }
grep -Fq 'without the Orca input chain untouched' "$TMP/remove-no-chain.out" || fail 'a chainless nft table was not reported'
[ -e "$ORCA_TEST_INGRESS" ] || fail 'orca remove deleted a chainless nft table'
rm -f "$TMP/keep-ingress-on-stop" "$TMP/nft-no-chain" "$TMP/ingress"
# A failed confirmation read and an unreachable yard while stopping scopes are
# non-zero, but the guest removal still runs and every unmet item is listed.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
printf '4\n' >"$TMP/fail-device-list-calls"
rm -f "$TMP/device-list-count"
touch "$TMP/fail-guest-transport"
if run_orca remove --yes >"$TMP/remove-continue.out" 2>&1; then fail 'orca remove concealed a failed confirmation read'; fi
grep -Fq "cannot confirm that route 'orca-server' is detached" "$TMP/remove-continue.out" &&
  grep -Fq 'could not reach the yard to stop the Orca daemon scopes' "$TMP/remove-continue.out" &&
  grep -Fq 'Orca removal is incomplete' "$TMP/remove-continue.out" \
  || { cat "$TMP/remove-continue.out" >&2; fail 'orca remove stopped before its final listing'; }
[ ! -e "$ORCA_TEST_GUEST/usr/local/libexec/subyard/projects-changed.d/orca" ] || fail 'a failed confirmation read skipped the guest removal'
rm -f "$TMP/fail-device-list-calls" "$TMP/device-list-count" "$TMP/fail-guest-transport"
run_orca remove --yes >/dev/null || fail 'orca remove did not converge after a failed confirmation read'
assert_orca_removed 'orca remove after a failed confirmation read'
# A failed first route read is a non-zero remove even when everything else is
# removed and a later read succeeds; the rerun is the retry.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
rm -f "$ORCA_TEST_ROUTE" "$TMP/config-user.subyard.resource.orca-server" "$TMP/config-user.subyard.deferred_publication.orca-server"
printf '3\n' >"$TMP/fail-device-list-calls"
rm -f "$TMP/device-list-count"
if run_orca remove --yes >"$TMP/remove-first-read.out" 2>&1; then fail 'orca remove concealed a failed first route read'; fi
grep -Fq 'cannot read the owner route' "$TMP/remove-first-read.out" || { cat "$TMP/remove-first-read.out" >&2; fail 'a failed first route read was not reported'; }
rm -f "$TMP/fail-device-list-calls" "$TMP/device-list-count"
run_orca remove --yes >/dev/null || fail 'orca remove did not converge after a failed first route read'
assert_orca_removed 'orca remove after a failed first route read'
# With no device or receipt but a saved deferred publication, a failed read of
# the ownership marker during the cleanup clears nothing and is non-zero.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
rm -f "$ORCA_TEST_ROUTE" "$TMP/config-user.subyard.resource.orca-server"
printf '{"saved":"fixture"}' >"$TMP/config-user.subyard.deferred_publication.orca-server"
# Marker reads: the plan (1), the native guard (2), remove's route read (3), its cleanup (4).
printf '4\n' >"$TMP/fail-config-get-user.subyard.resource.orca-server"
rm -f "$TMP/config-get-count-user.subyard.resource.orca-server"
if run_orca remove --yes >"$TMP/remove-cleanup-read.out" 2>&1; then fail 'orca remove concealed a failed cleanup read'; fi
[ -s "$TMP/config-user.subyard.deferred_publication.orca-server" ] || fail 'orca remove cleared the saved publication after a failed read'
rm -f "$TMP/fail-config-get-user.subyard.resource.orca-server" "$TMP/config-get-count-user.subyard.resource.orca-server"
run_orca remove --yes >/dev/null || fail 'orca remove did not converge after a failed cleanup read'
[ ! -e "$TMP/config-user.subyard.deferred_publication.orca-server" ] || fail 'orca remove left the saved publication on rerun'
assert_orca_removed 'orca remove after a failed cleanup read'
# A yard Incus cannot reach while stopping Orca scopes is a non-zero result.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
touch "$TMP/fail-guest-transport"
if run_orca remove --yes >"$TMP/remove-scope-transport.out" 2>&1; then fail 'orca remove concealed an unreachable yard while stopping scopes'; fi
grep -Fq 'could not reach the yard to stop the Orca daemon scopes' "$TMP/remove-scope-transport.out" \
  || { cat "$TMP/remove-scope-transport.out" >&2; fail 'an unreachable yard was not reported'; }
rm -f "$TMP/fail-guest-transport"
run_orca remove --yes >/dev/null || fail 'orca remove did not converge after an unreachable yard'
assert_orca_removed 'orca remove after an unreachable yard'
# One failed systemd query does not hide the other unmet items.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
printf 'subyard-orca-discovery.timer\n' >"$TMP/fail-remove-active-query"
if SUBYARD_RESOURCE_MODE=verify "$ROOT/config/profiles/orca/resources/orca/handler.sh" remove >"$TMP/remove-query.json" 2>"$TMP/remove-query.err"; then
  jq -e '[.steps[] | select(.decision != "skip") | .target] as $unmet |
    ($unmet | any(endswith("/subyard-orca-discovery.timer"))) and ($unmet | any(endswith("/orca-server"))) and
    ($unmet | any(endswith("projects-changed.d/orca")))' "$TMP/remove-query.json" >/dev/null \
    || { cat "$TMP/remove-query.json" >&2; fail 'a failed systemd query hid the route or path items'; }
else
  cat "$TMP/remove-query.err" >&2; fail 'a failed systemd query aborted the remove assessment'
fi
rm -f "$TMP/fail-remove-active-query"
run_orca remove --yes >/dev/null || fail 'orca remove did not converge after a failed systemd query'
assert_orca_removed 'orca remove after a failed systemd query'
# A unit whose disable failed keeps its unit file, so a rerun can disable it.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
touch "$TMP/fail-remove-disable"
if run_orca remove --yes >"$TMP/remove-disable.out" 2>&1; then fail 'orca remove concealed a failed disable'; fi
grep -Fq 'subyard-orca-discovery.timer: inactive/enabled' "$TMP/remove-disable.out" \
  || { cat "$TMP/remove-disable.out" >&2; fail 'a failed disable was not listed'; }
[ -e "$ORCA_TEST_GUEST/etc/systemd/system/subyard-orca-discovery.timer" ] || fail 'orca remove dropped the unit file of a unit it could not disable'
rm -f "$TMP/fail-remove-disable"
run_orca remove --yes >/dev/null || fail 'orca remove did not converge after a failed disable'
assert_orca_removed 'orca remove after a failed disable'
# A failed removal of the owned ingress table is an unmet item.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
touch "$TMP/keep-ingress-on-stop" "$TMP/fail-nft-delete"
if run_orca remove --yes >"$TMP/remove-nft.out" 2>&1; then fail 'orca remove concealed a failed removal of its ingress table'; fi
grep -Fq 'inet/subyard_orca: owned' "$TMP/remove-nft.out" || { cat "$TMP/remove-nft.out" >&2; fail 'the owned ingress table was not listed'; }
rm -f "$TMP/fail-nft-delete"
run_orca remove --yes >/dev/null || fail 'orca remove did not converge after a failed ingress table removal'
rm -f "$TMP/keep-ingress-on-stop"
assert_orca_removed 'orca remove after a failed ingress table removal'
# An unowned nft table is left untouched with a warning; it is not Orca's to remove.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
printf foreign >"$TMP/nft-mode"
run_orca remove --yes >"$TMP/remove-foreign.out" 2>&1 || { cat "$TMP/remove-foreign.out" >&2; fail 'orca remove with an unowned nft table failed'; }
grep -Fq 'left the unowned nft table inet subyard_orca untouched' "$TMP/remove-foreign.out" || fail 'an unowned nft table was not reported'
[ -e "$ORCA_TEST_INGRESS" ] || fail 'orca remove deleted an unowned nft table'
rm -f "$TMP/nft-mode" "$TMP/ingress"
# A device without a receipt goes when it has exactly Orca's shape: an earlier release's down
# could drop the receipt and leave the route published. Any other device is not Orca's: the plan
# does not announce its removal, it stays with a warning that names the command which removes it,
# and Orca's own work still succeeds.
foreign_text="device 'orca-server' of another owner stays attached to yard 'yard'; its port may still be published. If it is not needed, remove it: incus config device remove yard orca-server --project subyard"
for verb in down remove; do
  printf 'tcp:127.0.0.1:17678\ntcp:127.0.0.1:6768\n' >"$ORCA_TEST_ROUTE"
  run_orca "$verb" --yes >"$TMP/device.out" 2>&1 || { cat "$TMP/device.out" >&2; fail "orca $verb refused a leftover route of its own shape"; }
  [ ! -e "$ORCA_TEST_ROUTE" ] || fail "orca $verb left the leftover route published"
  for shape in 'tcp:127.0.0.1:17678 tcp:127.0.0.1:22' 'tcp:0.0.0.0:17678 tcp:127.0.0.1:6768'; do
    ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
    rm -f "$TMP/config-user.subyard.resource.orca-server"
    printf '%s\n' $shape >"$ORCA_TEST_ROUTE"
    SUBYARD_RESOURCE_MODE=prepare "$ROOT/config/profiles/orca/resources/orca/handler.sh" "$verb" 2>/dev/null |
      jq -e '.steps[] | select(.id == "route") | .decision == "skip"' >/dev/null || fail "the orca $verb plan announced the removal of a foreign device ($shape)"
    run_orca "$verb" --yes >"$TMP/device.out" 2>&1 || { cat "$TMP/device.out" >&2; fail "orca $verb failed on a foreign device ($shape)"; }
    grep -Fq "$foreign_text" "$TMP/device.out" \
      || { cat "$TMP/device.out" >&2; fail "orca $verb did not report a foreign device"; }
    ! grep -Fq 'unpublished' "$TMP/device.out" || fail "orca $verb claimed that a foreign route is closed"
    [ -e "$ORCA_TEST_ROUTE" ] || fail "orca $verb deleted a foreign device"
    [ ! -e "$ORCA_TEST_SERVICE" ] || fail "orca $verb left the service running beside a foreign device"
    rm -f "$ORCA_TEST_ROUTE"
  done
done
# Up refuses a foreign device before its first change, in the plan and in the apply, whether the
# service runs or not and even when that device holds Orca's port. That is its only message.
for service in stopped running; do
  if [ "$service" = running ]; then
    rm -f "$ORCA_TEST_ROUTE" "$TMP/port-occupied"
    ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
  fi
  rm -f "$TMP/config-user.subyard.resource.orca-server"
  printf 'tcp:127.0.0.1:17678\ntcp:127.0.0.1:22\n' >"$ORCA_TEST_ROUTE"
  touch "$TMP/port-occupied"
  for mode in prepare apply; do
    : >"$ORCA_TEST_LOG"
    if ORCA_ADVERTISE_HOST=127.0.0.1 ORCA_HOST_PORT=17678 SUBYARD_RESOURCE_MODE="$mode" SUBYARD_RESOURCE_ACTION=up \
      SUBYARD_OPERATION_ID=orca-foreign-up "$ROOT/config/profiles/orca/resources/orca/handler.sh" up >"$TMP/device.out" 2>&1; then
      fail "orca up $mode accepted a foreign device ($service)"
    fi
    [ "$(wc -l <"$TMP/device.out")" -eq 1 ] && grep -Fq "$foreign_text" "$TMP/device.out" \
      || { cat "$TMP/device.out" >&2; fail "orca up $mode did not report only the foreign device ($service)"; }
    ! grep -Eq 'systemctl (start|stop|restart|enable|disable)|apt-get|config (set|unset|device (add|remove))|subyard-install-file' "$ORCA_TEST_LOG" \
      || { cat "$ORCA_TEST_LOG" >&2; fail "orca up $mode changed the yard beside a foreign device ($service)"; }
    [ "$service" = stopped ] || [ -e "$ORCA_TEST_SERVICE" ] || fail "orca up $mode stopped the service beside a foreign device"
  done
done
rm -f "$ORCA_TEST_ROUTE" "$TMP/port-occupied"
run_orca down --yes >/dev/null
# Up replaces a leftover of its own shape, for example after the port changed.
printf 'tcp:127.0.0.1:17000\ntcp:127.0.0.1:6768\n' >"$ORCA_TEST_ROUTE"
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >"$TMP/device.out" 2>&1 || { cat "$TMP/device.out" >&2; fail 'orca up refused a leftover route of its own shape'; }
grep -Fxq 'tcp:127.0.0.1:17678' "$ORCA_TEST_ROUTE" || fail 'orca up kept the leftover route'
# Down and remove report success only when a read shows that the route is gone.
for verb in down remove; do
  ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
  touch "$TMP/ignore-remove"
  if run_orca "$verb" --yes >"$TMP/stuck.out" 2>&1; then fail "orca $verb reported success while the route was attached"; fi
  grep -Fq 'its port is still published' "$TMP/stuck.out" || { cat "$TMP/stuck.out" >&2; fail "orca $verb did not report the published port"; }
  [ -s "$TMP/config-user.subyard.resource.orca-server" ] || fail "orca $verb dropped the receipt of an attached route"
  rm -f "$TMP/ignore-remove"
  run_orca "$verb" --yes >/dev/null || fail "orca $verb did not converge on rerun"
  [ ! -e "$ORCA_TEST_ROUTE" ] || fail "orca $verb left the route published"
done
# An Incus failure is a non-zero result without classification.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
touch "$TMP/fail-device-list"
# An unread route is unknown: status goes on with its report, and readiness gives no answer.
run_orca status >"$TMP/status-unread.out" 2>&1 || { cat "$TMP/status-unread.out" >&2; fail 'a failed device read ended orca status'; }
grep -Fq 'owner route unreadable' "$TMP/status-unread.out" && grep -Fq 'automatic project hook' "$TMP/status-unread.out" \
  || { cat "$TMP/status-unread.out" >&2; fail 'orca status did not report an unread route as unknown'; }
if "$ROOT/config/profiles/orca/resources/orca/handler.sh" readiness >"$TMP/readiness-unread.json"; then fail 'orca readiness answered without the route'; fi
[ ! -s "$TMP/readiness-unread.json" ] || fail 'orca readiness printed a state for an unread route'
if run_orca remove --yes >"$TMP/remove-incus.out" 2>&1; then fail 'orca remove concealed an Incus failure'; fi
! grep -Fq 'subyard-profile-runtime-diagnostic-v1' "$TMP/remove-incus.out" || fail 'orca remove classified an Incus failure'
rm -f "$TMP/fail-device-list"
run_orca remove --yes >/dev/null || fail 'orca remove did not converge after an Incus failure'
assert_orca_removed 'orca remove after an Incus failure'
# `orca up` installs Orca again.
ORCA_TEST_ADVERTISE=127.0.0.1 run_orca up --yes >/dev/null
jq -e '.state == "current"' <<<"$("$ROOT/config/profiles/orca/resources/orca/handler.sh" _runtime-contract observe </dev/null)" >/dev/null \
  || fail 'orca up after orca remove did not reinstall Orca'
run_orca down --yes >/dev/null

# Run the profile component's filesystem, wire and reconciliation contract tests in the core gate.
python3 -B -m unittest discover -s "$ROOT/config/profiles/orca/tests/orca_registration"

printf 'ok: Orca repeatably stages, pairs, rolls back and preserves state across exact routes\n'
