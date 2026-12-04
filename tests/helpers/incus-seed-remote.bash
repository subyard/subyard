# Serve a broker-seeded image to an isolated project on an exclusive E2E lease.
# Call in the fixture shell and close before discarding its state or client home.

e2e_seed_open() {
  local state="$1" alias="$2" pid listener port
  shift 2
  local -a as_root=()
  [ "$EUID" = 0 ] || as_root=(sudo -n)
  seed_client=("$@")
  [ "$#" != 0 ] || seed_client=(incus)
  pid="$(systemctl show incus.service --property=MainPID --value)" || return
  if ! [[ "$pid" =~ ^[1-9][0-9]*$ ]] ||
    ! "${as_root[@]}" grep -zFx 'INCUS_SKIP_INSTANCE_TYPES=true' "/proc/$pid/environ" >/dev/null; then
    printf 'Incus base has not disabled instance-type downloads\n' >&2
    return 1
  fi
  listener="$(incus config get core.https_address)" || return
  [ -z "$listener" ] || { printf 'Incus already has an HTTPS listener\n' >&2; return 1; }
  "${seed_client[@]}" remote list --format=json | jq -e 'has("fixture-seed") | not' >/dev/null || return
  incus image show "local:$alias" --project default > "$state/seed-image.yaml" || return
  grep -Fxq 'public: false' "$state/seed-image.yaml" || return
  port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')" || return
  seed_listener="127.0.0.1:$port"
  seed_snapshot="$state/seed-image.yaml"
  seed_local="local:$alias"
  seed_image="fixture-seed:$alias"
  sed 's/^public: false$/public: true/' "$seed_snapshot" |
    incus image edit "$seed_local" --project default || return
  incus config set core.https_address "$seed_listener" || return
  "${seed_client[@]}" remote add fixture-seed "https://$seed_listener" --public --accept-certificate </dev/null || return
  seed_remote_added=1
  "${seed_client[@]}" image info "$seed_image" >/dev/null
}

e2e_seed_close() {
  local rc=0 listener
  [ -n "${seed_listener:-}" ] || return 0
  if [ "${seed_remote_added:-0}" = 1 ]; then
    "${seed_client[@]}" remote remove fixture-seed || rc=1
  fi
  if ! listener="$(incus config get core.https_address)"; then
    rc=1
  elif [ "$listener" = "$seed_listener" ]; then
    incus config unset core.https_address || rc=1
  elif [ -n "$listener" ]; then
    printf 'Refusing to change an unexpected Incus HTTPS listener\n' >&2
    rc=1
  fi
  incus image edit "$seed_local" --project default < "$seed_snapshot" || rc=1
  return "$rc"
}
