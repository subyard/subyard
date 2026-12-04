#!/usr/bin/env bash
# Host-free contract for the disposable lease's loopback seed remote.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=tests/helpers/incus-seed-remote.bash
. "$ROOT/tests/helpers/incus-seed-remote.bash"

tmp="$(mktemp -d)"
trap 'find "$tmp" -depth -delete' EXIT
for scenario in ready missing-catalog foreign-listener foreign-remote failed-copy; do
  (
    state="$tmp/$scenario"
    mkdir "$state"
    printf 'false\n' > "$state/public"
    : > "$state/listener"
    remote=0
    [ "$scenario" != foreign-listener ] || printf 'other\n' > "$state/listener"
    sudo() { [ "$1" = -n ]; shift; "$@"; }
    systemctl() {
      [ "$*" = 'show incus.service --property=MainPID --value' ] || exit 99
      printf '42\n'
    }
    grep() {
      if [ "$*" = '-zFx INCUS_SKIP_INSTANCE_TYPES=true /proc/42/environ' ]; then
        [ "$scenario" != missing-catalog ]
      else
        command grep "$@"
      fi
    }
    incus() {
      case "$*" in
        'config get core.https_address') cat "$state/listener" ;;
        'config set core.https_address 127.0.0.1:'*)
          [ "$(<"$state/public")" = true ]
          printf '%s\n' "$4" > "$state/listener" ;;
        'config unset core.https_address') : > "$state/listener" ;;
        'image show local:seed --project default') printf 'public: %s\n' "$(<"$state/public")" ;;
        'image edit local:seed --project default')
          read -r _ public
          printf '%s\n' "$public" > "$state/public" ;;
        *) exit 99 ;;
      esac
    }
    client() {
      case "$*" in
        'remote list --format=json')
          if [ "$scenario" = foreign-remote ]; then printf '{"fixture-seed":{}}\n'
          else printf '{}\n'; fi ;;
        "remote add fixture-seed https://$(cat "$state/listener") --public --accept-certificate")
          [ "$(<"$state/public")" = true ] && [[ "$(<"$state/listener")" = 127.0.0.1:* ]] || exit 99
          remote=1 ;;
        'image info fixture-seed:seed') [ "$remote" = 1 ] && [ "$scenario" != failed-copy ] ;;
        'remote remove fixture-seed') remote=0 ;;
        *) exit 99 ;;
      esac
    }

    original_listener="$(cat "$state/listener")"
    case "$scenario" in
      ready)
        e2e_seed_open "$state" seed client
        [ "$seed_image" = fixture-seed:seed ]
        [ "$remote" = 1 ] && [ "$(<"$state/public")" = true ] ;;
      *)
        if e2e_seed_open "$state" seed client; then exit 1; fi ;;
    esac
    e2e_seed_close
    [ "$(<"$state/listener")" = "$original_listener" ]
    [ "$(<"$state/public")" = false ] && [ "$remote" = 0 ]
  )
done
printf 'ok: loopback seed needs the base catalog setting and restores the image, listener and client\n'
