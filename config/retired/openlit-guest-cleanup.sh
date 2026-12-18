#!/bin/sh
# Remove what the removed OpenLIT profile (v0.19.0-v0.29.0) left in a guest.
# Only items carrying that profile's own markers are touched; every step is
# idempotent, so an interrupted cleanup resumes by running it again.
# It runs as guest root. assess: exit 0 when nothing is left, 10 when cleanup is pending.
set -eu

root=${SUBYARD_GUEST_TEST_ROOT-}
state=$root/var/lib/subyard/openlit
units=$root/etc/systemd/system
project=subyard-openlit
unit_header='# Managed by Subyard OpenLIT profile.'
images='clickhouse/clickhouse-server:24.4.1@sha256:2e6587b81a267c6152cf2112c3532516424d3eaa36f1b150d5b8847c0e3d5b01
ghcr.io/openlit/openlit:2.1.0@sha256:94552ccd09379b5e2fec3c51c4fec1b41d88d6b56b0a5ccc895c116673884fa8
otel/opentelemetry-collector-contrib:0.162.0@sha256:39923a8e431bd1f57be82411999d389fcfe40857492e4365456d97a4c1f74be6'

owned_state() {
  [ -d "$state" ] && [ ! -L "$state" ] && [ "$(stat -c '%u:%a' "$state")" = "$(id -u):700" ] \
    && [ -f "$state/marker" ] && [ ! -L "$state/marker" ] \
    && [ "$(cat "$state/marker")" = subyard-openlit-v1 ]
}

owned_units() {
  for name in subyard-openlit.service subyard-openlit-trace-cutover.service subyard-openlit-trace-cutover.timer; do
    file=$units/$name
    if [ -f "$file" ] && [ ! -L "$file" ] && [ "$(head -n 1 "$file")" = "$unit_header" ]; then
      echo "$name"
    fi
  done
}

# A guest without the Docker CLI has nothing of the recipe's left in Docker. A
# CLI whose daemon does not answer cannot prove that, so cleanup stays pending.
has_docker() {
  command -v docker >/dev/null 2>&1 || return 1
  bounded docker info >/dev/null 2>&1 && return 0
  echo 'openlit-guest-cleanup: the Docker daemon does not answer' >&2
  exit 3
}

bounded() {
  if command -v timeout >/dev/null 2>&1; then timeout 30 "$@"; else "$@"; fi
}

failed=
fail() {
  echo "openlit-guest-cleanup: $*" >&2
  failed=1
}

# Containers of the recipe's own project, directory and services only.
owned_containers() {
  docker ps -a --filter "label=com.docker.compose.project=$project" \
    --format '{{.ID}} {{.Label "com.docker.compose.project.working_dir"}} {{.Label "com.docker.compose.service"}}' |
    while read -r id directory service; do
      case "$directory:$service" in
        /var/lib/subyard/openlit:clickhouse | /var/lib/subyard/openlit:openlit | /var/lib/subyard/openlit:collector) echo "$id" ;;
      esac
    done
}

owned_volumes() {
  docker volume ls -q --filter "label=com.docker.compose.project=$project" |
    while read -r volume; do
      case "$volume" in "$project"_clickhouse-data | "$project"_openlit-data) echo "$volume" ;; esac
    done
}

# A pinned image stays while any container still uses it.
removable_images() {
  printf '%s\n' "$images" | while read -r reference; do
    id=$(docker image inspect --format '{{.Id}}' "$reference" 2>/dev/null) || continue
    [ -z "$(docker ps -a -q --filter "ancestor=$id")" ] && echo "$reference"
  done
}

pending() {
  if owned_state || [ -n "$(owned_units)" ]; then
    return 0
  fi
  has_docker || return 1
  [ -n "$(owned_containers)$(owned_volumes)$(removable_images)" ]
}

apply() {
  # Check the daemon before touching anything, so a refusal changes nothing.
  docker=
  if has_docker; then docker=1; fi
  for name in $(owned_units); do
    systemctl disable --now "$name" >/dev/null 2>&1 || true
  done
  if [ -n "$docker" ]; then
    for id in $(owned_containers); do docker rm -f "$id" >/dev/null || fail "cannot remove container $id"; done
    for volume in $(owned_volumes); do docker volume rm "$volume" >/dev/null || fail "cannot remove volume $volume"; done
    for reference in $(removable_images); do
      id=$(docker image inspect --format '{{.Id}}' "$reference") || continue
      # The recipe's tag goes too, but only while it names the same image.
      tag=${reference%@*}
      for name in "$reference" "$tag"; do
        [ "$(docker image inspect --format '{{.Id}}' "$name" 2>/dev/null)" = "$id" ] || continue
        docker image rm "$name" >/dev/null 2>&1 || ! docker image inspect "$name" >/dev/null 2>&1 \
          || fail "cannot remove image $name"
      done
    done
  fi
  removed=
  for name in $(owned_units); do
    rm -f -- "$units/$name"
    removed=1
  done
  [ -z "$removed" ] || systemctl daemon-reload
  if owned_state; then rm -rf -- "$state"; fi
  # The host keeps its evidence while anything failed, so the next update retries.
  [ -z "$failed" ]
}

case "${1-}" in
  assess) if pending; then exit 10; fi ;;
  apply) apply ;;
  *) echo 'openlit-guest-cleanup: expected assess or apply' >&2; exit 2 ;;
esac
