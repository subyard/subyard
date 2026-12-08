# shellcheck shell=bash
# Install the exact Android acceptance candidate through the supported bootstrap.
android_candidate_command() {
  # Enrollment changes account membership without updating the current shell.
  if ! id -nG | tr ' ' '\n' | grep -Fx >/dev/null incus-admin \
    && id -nG "$(id -un)" | tr ' ' '\n' | grep -Fx >/dev/null incus-admin; then
    local command
    printf -v command '%q ' "$@"
    sg incus-admin -c "exec $command"
  else
    "$@"
  fi
}

android_candidate_platform() {
  local root="$1" state="$2" runtime_source="$3" candidate_engine="$4"
  if ! android_candidate_command /usr/bin/incus storage show default --project default >/dev/null 2>&1; then
    (
      # Reuse the product initializer; immutable bases only install the packages.
      # shellcheck source=tests/helpers/test-context.sh
      . "$root/tests/helpers/test-context.sh"
      setup_test_context "$state/platform"
      export SUBYARD_USER SUBYARD_OPERATOR_HOME="$HOME" SUBYARD_CONFIG_DIR="$runtime_source/config"
      SUBYARD_USER="$(id -un)"
      export STORAGE_PATH="$HOME/.cache/subyard-e2e-platform/incus/incus/storage"
      set -a
      # shellcheck source=config/host.env
      . "$runtime_source/config/host.env"
      set +a
      if [ -n "$candidate_engine" ]; then
        export SUBYARD_DISPATCHER_PATH="$candidate_engine"
      else
        prepare_test_incus_dispatcher "$root" || exit
      fi
      bash "$runtime_source/scripts/01-install-incus.sh" --yes
    ) >&2 || return
  fi
  # Probe the API as the same operator/session used by migration and yard actions.
  android_candidate_command /usr/bin/incus list --project default --format=json >/dev/null || return
  android_candidate_command /usr/bin/incus storage show default --project default >/dev/null || return
  android_candidate_command /usr/bin/incus network show incusbr0 --project default >/dev/null || return
}

# Select the one release every fixture side installs: the frozen candidate, or the
# development package in the owner's STATE. The remote controller reuses it, so a second
# release never replaces the host-wide components the owner activated.
android_candidate_release() {
  local root="$1" state="$2" candidate_rc runtime_file arch
  # shellcheck source=tests/helpers/release-candidate.sh
  . "$root/tests/helpers/release-candidate.sh"
  if android_candidate_engine="$(release_candidate_prepare "$root")"; then
    android_release_root="$root/.subyard-acceptance/release"
    read -r android_release_version runtime_file < <(jq -er '[.version, .runtime_file] |
      select(all(.[]; type == "string")) | @tsv' "$root/.subyard-acceptance/candidate.json") \
      || { printf 'Android release candidate identity is invalid\n' >&2; return 2; }
    case "$android_release_version" in ''|*[!A-Za-z0-9._+-]*)
      printf 'Android release candidate version is invalid\n' >&2; return 2 ;;
    esac
    case "$(uname -s)/$(uname -m)" in
      Linux/x86_64) arch=amd64 ;;
      Linux/aarch64|Linux/arm64) arch=arm64 ;;
      *) printf 'Android release candidate platform is unsupported\n' >&2; return 2 ;;
    esac
    [ "$runtime_file" = "subyard-$android_release_version-linux-$arch.tar.gz" ] \
      || { printf 'Android release candidate archive differs from the host bootstrap selection\n' >&2; return 2; }
  else
    candidate_rc=$?
    [ "$candidate_rc" = 1 ] || return "$candidate_rc"
    android_candidate_engine=''
    android_release_root="$state/release"
    android_release_version=1.0.0-android.e2e
  fi
}

# Install the selected release through its public bootstrap into TARGET.
android_candidate_bootstrap() {
  local target="$1"
  android_candidate_command env YARD_RELEASE_BASE_URL="file://$android_release_root" YARD_RELEASE_CACHE="$target/releases" \
    YARD_RUNTIME_ROOT="$target/runtime" YARD_BIN_DIR="$target/bin" \
    YARD_SHELL_RC="$target/bashrc" YARD_LOGIN_RC="$target/profile" \
    bash "$android_release_root/subyard-install.sh" --version "$android_release_version" --yes >&2 || return
  printf '%s\n' "$target/runtime/current/bin/yard"
}

android_candidate_install() {
  local root="$1" state="$2" runtime_source="$1"
  android_candidate_release "$root" "$state" || return
  if [ -n "$android_candidate_engine" ]; then
    runtime_source="$(dirname "$(dirname "$android_candidate_engine")")"
  else
    # Packaging builds the engine and every declared profile/integration executable.
    "$root/dev/package-engine.sh" --version "$android_release_version" --output-dir "$android_release_root" >&2 || return
  fi
  android_candidate_platform "$root" "$state" "$runtime_source" "$android_candidate_engine" || return
  android_candidate_bootstrap "$state"
}

# The remote controller installs the owner's release into its own TARGET; it never packages.
android_candidate_controller_install() {
  local root="$1" state="$2" target="$3" launcher
  android_candidate_release "$root" "$state" || return
  [ -f "$android_release_root/subyard-install.sh" ] \
    || { printf 'Android controller release is not the installed owner release\n' >&2; return 2; }
  launcher="$(android_candidate_bootstrap "$target")" || return
  env YARD_RUNTIME_ROOT="$target/runtime" "$launcher" migrate --check --json \
    | jq -e '.outcome.status == "ready"' >/dev/null || return
  printf '%s\n' "$launcher"
}

# The yard executable of the retained owner: the frozen candidate engine, or the
# development runtime android_candidate_install placed in STATE.
android_candidate_owner() {
  local root="$1" state="$2" engine candidate_rc=0
  # shellcheck source=tests/helpers/release-candidate.sh
  . "$root/tests/helpers/release-candidate.sh"
  engine="$(release_candidate_prepare "$root")" || candidate_rc=$?
  case "$candidate_rc" in
    0) printf '%s\n' "$engine" ;;
    1) printf '%s\n' "$state/runtime/current/bin/yard" ;;
    *) return "$candidate_rc" ;;
  esac
}
