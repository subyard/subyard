#!/bin/sh
# Shared guest-only leaf of instance creation, base provisioning and readiness.
# Masking never stops a live tmpfs: existing workloads keep their files until reboot.
set -eu

policy_files='/etc/subyard-guest-tmpfiles.conf
/usr/local/lib/subyard-guest-tmp
/etc/systemd/system/subyard-tmp-shutdown.service
/etc/systemd/system/subyard-tmp-boot.service
/etc/systemd/system/subyard-tmp-clean.service
/etc/systemd/system/subyard-tmp-clean.timer
/etc/subyard-guest-tmp-age.conf
/usr/local/lib/subyard-guest-tmp-age-v2
/etc/systemd/system/subyard-tmp-age-v2.service
/etc/systemd/system/subyard-tmp-age-v2.timer'
policy_units='subyard-tmp-shutdown.service subyard-tmp-boot.service subyard-tmp-clean.service subyard-tmp-clean.timer subyard-tmp-age-v2.service subyard-tmp-age-v2.timer'
policy_links='subyard-tmp-shutdown.service subyard-tmp-boot.service subyard-tmp-clean.timer subyard-tmp-age-v2.timer'
# Releases 0.33.0 to 0.40.1 refuse any other content at these paths, so the
# v2 ageing policy lives beside them. Apply removes only this exact content; a
# rollback reinstalls it and re-enables its timer.
retired_files='/usr/local/lib/subyard-guest-tmp-age 2db824bdd8773f8484a52a31394a49172d09b0b6c6c50407533b4bded90805f4
/etc/systemd/system/subyard-tmp-age.service e9e127bece50fdbafc98521b6a6d4bac06baf4f1784849f452ada8533fcec6a8
/etc/systemd/system/subyard-tmp-age.timer 8fd47f221d743b75db156af5313b5d42fc7cebf1033e539bc9da01dce7bb9e2a'
retired_link=/etc/systemd/system/timers.target.wants/subyard-tmp-age.timer

# The host shows only these prefixed lines to the operator.
refuse() { echo "guest-disk-tmp: $*" >&2; }

safe_directory() {
  if [ -d "$1" ] && [ ! -L "$1" ] && [ "$(stat -c '%u:%g' "$1")" = 0:0 ] \
    && [ $((0$(stat -c '%a' "$1") & 022)) = 0 ]; then
    return 0
  fi
  refuse "unsafe guest temporary policy directory: $1 owner $(stat -c '%u:%g' "$1" 2>/dev/null || echo unknown) mode $(stat -c '%a' "$1" 2>/dev/null || echo unknown)"
  return 1
}

not_mountpoint() {
  result=0
  mountpoint -q "$1" || result=$?
  [ "$result" = 32 ]
}

tmp_mount_guard() {
  if [ -e /etc/systemd/system/tmp.mount ] || [ -L /etc/systemd/system/tmp.mount ]; then
    [ -L /etc/systemd/system/tmp.mount ] \
      && [ "$(readlink /etc/systemd/system/tmp.mount)" = /dev/null ] \
      && [ "$(stat -c '%u:%g' /etc/systemd/system/tmp.mount)" = 0:0 ] \
      || { refuse 'foreign or unsafe guest tmp.mount policy'; return 1; }
  fi
}

policy_content() {
  case "$1" in
    /etc/subyard-guest-tmpfiles.conf) cat <<'EOF'
# Subyard guest temporary storage policy v1. Invoked explicitly, never globally.
D! /tmp 1777 root root -
D /tmp/subyard-disposable 1777 root root mM:1d
EOF
      ;;
    /usr/local/lib/subyard-guest-tmp) cat <<'EOF'
#!/bin/sh
# Subyard guest temporary storage policy v1.
set -eu
fail() { echo "guest temporary cleanup refused: $*" >&2; exit 1; }
directory() {
  [ -d "$1" ] && [ ! -L "$1" ] && [ "$(stat -c '%u:%g' "$1")" = 0:0 ] \
    && [ $((0$(stat -c '%a' "$1") & 022)) = 0 ] || fail 'unsafe policy ancestor'
}
for parent in / /etc /usr /usr/local /usr/local/lib; do directory "$parent"; done
config=/etc/subyard-guest-tmpfiles.conf
[ -f "$config" ] && [ ! -L "$config" ] \
  && [ "$(stat -c '%a:%u:%g' "$config")" = 644:0:0 ] || fail 'unsafe policy file'
cmp -s "$config" - <<'POLICY' || fail 'foreign policy content'
# Subyard guest temporary storage policy v1. Invoked explicitly, never globally.
D! /tmp 1777 root root -
D /tmp/subyard-disposable 1777 root root mM:1d
POLICY
case "${1:-}" in
  clean|boot) ;;
  shutdown)
    state=$(systemctl is-system-running 2>/dev/null) || true
    [ "$state" = stopping ] || fail 'shutdown cleanup skipped outside native shutdown'
    ;;
  *) exit 2 ;;
esac
# A configured root is not protected by tmpfiles descendant-mount detection.
traversal_root() {
  [ -d "$1" ] && [ ! -L "$1" ] \
    && [ "$(stat -c '%a:%u:%g' "$1")" = 1777:0:0 ] || fail 'unsafe cleanup root'
  result=0
  mountpoint -q "$1" || result=$?
  [ "$result" = 32 ] || fail 'cleanup root is mounted or cannot be inspected'
}
traversal_root /tmp
if [ "$1" = clean ] || [ -e /tmp/subyard-disposable ] || [ -L /tmp/subyard-disposable ]; then
  traversal_root /tmp/subyard-disposable
fi
case "$1" in
  clean) exec systemd-tmpfiles --clean --prefix=/tmp/subyard-disposable "$config" ;;
  boot) exec systemd-tmpfiles --remove --create --boot "$config" ;;
  shutdown) exec systemd-tmpfiles --remove --boot "$config" ;;
esac
EOF
      ;;
    /etc/systemd/system/subyard-tmp-shutdown.service) cat <<'EOF'
# Subyard guest temporary storage policy v1.
[Unit]
Description=Clear yard temporary data after workloads stop
DefaultDependencies=no
After=local-fs.target
Before=sysinit.target shutdown.target umount.target
Conflicts=shutdown.target umount.target
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/true
ExecStop=/usr/local/lib/subyard-guest-tmp shutdown
TimeoutStopSec=30s
TimeoutStopFailureMode=kill
[Install]
WantedBy=sysinit.target
EOF
      ;;
    /etc/systemd/system/subyard-tmp-boot.service) cat <<'EOF'
# Subyard guest temporary storage policy v1.
[Unit]
Description=Recover yard temporary storage before workloads start
DefaultDependencies=no
After=local-fs.target
Before=systemd-tmpfiles-setup.service sysinit.target subyard-tmp-shutdown.service shutdown.target
Conflicts=shutdown.target
[Service]
Type=oneshot
ExecStart=/usr/local/lib/subyard-guest-tmp boot
TimeoutStartSec=30s
TimeoutStartFailureMode=kill
[Install]
WantedBy=sysinit.target
EOF
      ;;
    /etc/systemd/system/subyard-tmp-clean.service) cat <<'EOF'
# Subyard guest temporary storage policy v1.
[Unit]
Description=Age explicitly disposable yard temporary data
[Service]
Type=oneshot
ExecStart=/usr/local/lib/subyard-guest-tmp clean
TimeoutStartSec=30s
TimeoutStartFailureMode=kill
EOF
      ;;
    /etc/systemd/system/subyard-tmp-clean.timer) cat <<'EOF'
# Subyard guest temporary storage policy v1.
[Unit]
Description=Check explicitly disposable yard temporary data hourly
[Timer]
OnBootSec=15min
OnUnitActiveSec=1h
Unit=subyard-tmp-clean.service
[Install]
WantedBy=timers.target
EOF
      ;;
    /etc/subyard-guest-tmp-age.conf) cat <<'EOF'
# Subyard guest temporary ageing policy v1. Invoked explicitly, never globally.
e /tmp - - - 2d
x /tmp/subyard-disposable
x /tmp/systemd-private-%b-*
X /tmp/systemd-private-%b-*/tmp
x /tmp/sshauth.*
x /tmp/ssh-*
x /tmp/.X[0-9]*-lock
X /tmp/.X11-unix
X /tmp/.ICE-unix
X /tmp/.XIM-unix
X /tmp/.font-unix
EOF
      ;;
    /usr/local/lib/subyard-guest-tmp-age-v2) cat <<'EOF'
#!/bin/sh
# Subyard guest temporary ageing policy v1.
set -eu
# Names are bytes: tmpfiles matches globs byte by byte.
LC_ALL=C
export LC_ALL
fail() { echo "guest temporary ageing refused: $*" >&2; exit 1; }
directory() {
  [ -d "$1" ] && [ ! -L "$1" ] && [ "$(stat -c '%u:%g' "$1")" = 0:0 ] \
    && [ $((0$(stat -c '%a' "$1") & 022)) = 0 ] || fail 'unsafe policy ancestor'
}
for parent in / /etc /usr /usr/local /usr/local/lib; do directory "$parent"; done
config=/etc/subyard-guest-tmp-age.conf
[ -f "$config" ] && [ ! -L "$config" ] \
  && [ "$(stat -c '%a:%u:%g' "$config")" = 644:0:0 ] || fail 'unsafe policy file'
cmp -s "$config" - <<'POLICY' || fail 'foreign policy content'
# Subyard guest temporary ageing policy v1. Invoked explicitly, never globally.
e /tmp - - - 2d
x /tmp/subyard-disposable
x /tmp/systemd-private-%b-*
X /tmp/systemd-private-%b-*/tmp
x /tmp/sshauth.*
x /tmp/ssh-*
x /tmp/.X[0-9]*-lock
X /tmp/.X11-unix
X /tmp/.ICE-unix
X /tmp/.XIM-unix
X /tmp/.font-unix
POLICY
# A configured root is not protected by tmpfiles descendant-mount detection.
[ -d /tmp ] && [ ! -L /tmp ] \
  && [ "$(stat -c '%a:%u:%g' /tmp)" = 1777:0:0 ] || fail 'unsafe cleanup root'
result=0
mountpoint -q /tmp || result=$?
[ "$result" = 32 ] || fail 'cleanup root is mounted or cannot be inspected'
runtime=${RUNTIME_DIRECTORY:-}
[ -n "$runtime" ] && [ -d "$runtime" ] && [ ! -L "$runtime" ] \
  && [ "$(stat -c '%a:%u:%g' "$runtime")" = 700:0:0 ] || fail 'unsafe runtime directory'
# tmpfiles ignores open files, working directories and mappings. Exclude each
# top-level entry a live process references; without that view nothing ages.
# Only a process that exits during the scan may fail to be read.
# Inside a user namespace even root cannot read the entries of a zombie, which
# no longer holds files or mappings; any other unreadable process refuses.
exited() {
  [ -e "/proc/$1" ] || return 0
  state=$(sed -n 's/.*) \(.\).*/\1/p' "/proc/$1/stat" 2>/dev/null) || return 1
  case "$state" in Z|X) return 0 ;; esac
  return 1
}
readlink /proc/1/cwd >/dev/null || fail 'cannot inspect process references'
scan=0
find /proc/ -mindepth 1 -maxdepth 3 -ignore_readdir_race -regextype posix-extended \
  -regex '/proc/[0-9]+/(cwd|root|exe|fd/[0-9]+)' -lname '/tmp/*' -printf '%l\0' \
  -o -regex '/proc/[0-9]+(/fd)?' -o -prune >"$runtime/links" 2>"$runtime/errors" || scan=1
# Mapping paths escape newlines, so an escape widens the rest of the name to "*".
find /proc/ -mindepth 1 -maxdepth 2 -ignore_readdir_race -regextype posix-extended \
  -regex '/proc/[0-9]+/maps' -exec sed -n \
  's|^[^ ]* [^ ]* [^ ]* [^ ]* [^ ]*  */tmp/\([^/][^/]*\).*|\1|; T; s/\\.*/*/; s/[^A-Za-z0-9._*-]/?/g; p' {} + \
  -o -regex '/proc/[0-9]+' -o -prune >"$runtime/mapped" 2>>"$runtime/errors" || scan=1
# tmpfiles keeps only sockets bound in its own network namespace: read the
# socket table of every namespace once, through any process still in it.
find /proc/ -mindepth 1 -maxdepth 3 -ignore_readdir_race -regextype posix-extended \
  -regex '/proc/[0-9]+/ns/net' -printf '%l %h\n' \
  -o -regex '/proc/[0-9]+(/ns)?' -o -prune >"$runtime/namespaces" 2>>"$runtime/errors" || scan=1
sort -k1,1 -o "$runtime/namespaces" "$runtime/namespaces"
: >"$runtime/sockets"
read_namespace=
while read -r namespace directory; do
  [ -n "$directory" ] && [ "$namespace" != "$read_namespace" ] || continue
  if cat "${directory%/ns}/net/unix" >>"$runtime/sockets" 2>>"$runtime/errors"; then
    read_namespace=$namespace
  else
    scan=1
  fi
done <"$runtime/namespaces"
if [ "$scan" != 0 ]; then
  [ -s "$runtime/errors" ] || fail 'cannot inspect process references'
  while IFS= read -r error; do
    case "$error" in
      *': No such file or directory'|*': No such process') continue ;;
      *'/proc/'*': Permission denied')
        pid=${error#*/proc/}
        pid=${pid%%/*}
        case "$pid" in ''|*[!0-9]*) ;; *) if exited "$pid"; then continue; fi ;; esac
        ;;
    esac
    fail 'cannot inspect process references'
  done <"$runtime/errors"
fi
# Every byte outside the plain alphabet becomes "?", a glob matching a superset
# of the name: glob characters, specifiers and newlines only protect more.
sed -z -n 's|^/tmp/\([^/][^/]*\).*|\1|; T; s/[^A-Za-z0-9._-]/?/g; p' "$runtime/links" >"$runtime/names.z"
tr '\0' '\n' <"$runtime/names.z" >"$runtime/names"
cat "$runtime/mapped" >>"$runtime/names"
# Socket paths are not escaped: a name may continue past a newline.
sed -n 's|^[^ ]*:  *[^ ]*  *[^ ]*  *[^ ]*  *[^ ]*  *[^ ]*  *[^ ]*  */tmp/\([^/][^/]*\).*|\1|; T; s/[^A-Za-z0-9._-]/?/g; s/$/*/; p' \
  "$runtime/sockets" >>"$runtime/names"
sort -u -o "$runtime/names" "$runtime/names"
sed 's|^|x /tmp/|' "$runtime/names" >"$runtime/in-use.conf"
# Exclusions and directories other packages declare under /tmp are kept too.
systemd-tmpfiles --cat-config >"$runtime/vendor" || fail 'cannot read the tmpfiles configuration'
sed -n -e 's|^\([xX]\)[[:space:]][[:space:]]*\(/tmp/[^[:space:]][^[:space:]]*\).*|\1 \2|p' \
  -e 's|^[dDvqQ][!+=^-]*[[:space:]][[:space:]]*\(/tmp/[^[:space:]][^[:space:]]*\).*|x \1|p' \
  "$runtime/vendor" >>"$runtime/in-use.conf"
exec systemd-tmpfiles --clean "$config" "$runtime/in-use.conf"
EOF
      ;;
    /etc/systemd/system/subyard-tmp-age-v2.service) cat <<'EOF'
# Subyard guest temporary ageing policy v1.
[Unit]
Description=Age unused yard temporary data
[Service]
Type=oneshot
RuntimeDirectory=subyard-guest-tmp-age-v2
RuntimeDirectoryMode=0700
ExecStart=/usr/local/lib/subyard-guest-tmp-age-v2
Nice=19
IOSchedulingClass=idle
TimeoutStartSec=15min
TimeoutStartFailureMode=kill
EOF
      ;;
    /etc/systemd/system/subyard-tmp-age-v2.timer) cat <<'EOF'
# Subyard guest temporary ageing policy v1.
[Unit]
Description=Check unused yard temporary data every six hours
[Timer]
OnActiveSec=15min
OnBootSec=15min
OnUnitActiveSec=6h
Unit=subyard-tmp-age-v2.service
[Install]
WantedBy=timers.target
EOF
      ;;
    *) return 2 ;;
  esac
}

# Reports every independent problem before refusing; nothing here writes.
policy_guard() {
  guard_failed=0
  for parent in / /etc /usr /usr/local /usr/local/lib /etc/systemd /etc/systemd/system; do
    safe_directory "$parent" || guard_failed=1
  done
  for file in $policy_files; do
    mode=644
    case "$file" in /usr/local/lib/*) mode=755 ;; esac
    if [ -e "$file" ] || [ -L "$file" ]; then
      # Apply restores the mode of our own root-owned file with current content
      # unless group or other could have written it.
      if [ "$1" != check ] && actual=$(stat -c '%a' "$file" 2>/dev/null) \
        && [ $(( 0$actual & 07022 )) = 0 ]; then
        mode=$actual
      fi
      [ -f "$file" ] && [ ! -L "$file" ] \
        && [ "$(stat -c '%a:%u:%g' "$file")" = "$mode:0:0" ] \
        && policy_content "$file" | cmp -s - "$file" \
        || { refuse "foreign or unsafe guest temporary policy file: $file"; guard_failed=1; }
    elif [ "$1" = check ]; then
      refuse "guest temporary policy file missing: $file"; guard_failed=1
    fi
  done
  for unit in $policy_units; do
    overrides=$(systemctl show "$unit" -p DropInPaths --value) \
      || { refuse "cannot inspect guest temporary policy unit: $unit"; guard_failed=1; continue; }
    case "$overrides" in
      */subyard-*.d/*) refuse "foreign guest temporary policy unit override: $unit"; guard_failed=1 ;;
    esac
  done
  for target in sysinit.target timers.target; do
    directory=/etc/systemd/system/$target.wants
    if [ -e "$directory" ] || [ -L "$directory" ]; then safe_directory "$directory" || guard_failed=1; fi
  done
  for unit in $policy_links; do
    target=sysinit.target
    case "$unit" in *.timer) target=timers.target ;; esac
    link=/etc/systemd/system/$target.wants/$unit
    if [ -e "$link" ] || [ -L "$link" ]; then
      [ -L "$link" ] && [ "$(stat -c '%u:%g' "$link")" = 0:0 ] \
        && [ "$(readlink -f "$link")" = "/etc/systemd/system/$unit" ] \
        || { refuse "foreign guest temporary policy boot link: $unit"; guard_failed=1; }
    elif [ "$1" = check ]; then
      refuse "guest temporary policy boot link missing: $unit"; guard_failed=1
    fi
  done
  while read -r file digest; do
    [ -e "$file" ] || [ -L "$file" ] || continue
    if [ -f "$file" ] && [ ! -L "$file" ] && actual=$(stat -c '%a:%u:%g' "$file") \
      && [ "${actual#*:}" = 0:0 ] && [ $(( 0${actual%%:*} & 07022 )) = 0 ] \
      && [ "$(sha256sum <"$file")" = "$digest  -" ]; then
      [ "$1" != check ] || { refuse "retired guest temporary policy file present: $file"; guard_failed=1; }
    else
      refuse "foreign or unsafe guest temporary policy file: $file"; guard_failed=1
    fi
  done <<EOF
$retired_files
EOF
  if [ -e "$retired_link" ] || [ -L "$retired_link" ]; then
    if [ -L "$retired_link" ] && [ "$(stat -c '%u:%g' "$retired_link")" = 0:0 ] \
      && [ "$(readlink -f "$retired_link")" = /etc/systemd/system/subyard-tmp-age.timer ]; then
      [ "$1" != check ] || { refuse 'retired guest temporary policy boot link present: subyard-tmp-age.timer'; guard_failed=1; }
    else
      refuse 'foreign guest temporary policy boot link: subyard-tmp-age.timer'; guard_failed=1
    fi
  fi
  if [ -e /tmp/subyard-disposable ] || [ -L /tmp/subyard-disposable ]; then
    [ -d /tmp/subyard-disposable ] && [ ! -L /tmp/subyard-disposable ] \
      && [ "$(stat -c '%a:%u:%g' /tmp/subyard-disposable)" = 1777:0:0 ] \
      && not_mountpoint /tmp/subyard-disposable \
      || { refuse 'unsafe guest disposable temporary directory'; guard_failed=1; }
  fi
  return "$guard_failed"
}

# A unit that is not loaded is reported once, without its settings.
unit_loaded() {
  case " $missing_units " in *" $1 "*) return 1 ;; esac
  [ "$(systemctl show "$1" -p LoadState --value 2>/dev/null)" != not-found ] && return 0
  missing_units="$missing_units $1"
  refuse "guest temporary policy unit is not loaded: $1"
  return 1
}

unit_command() {
  unit_loaded "$1" || return 1
  value=$(systemctl show "$1" -p "$2" --value) \
    || { refuse "cannot inspect guest temporary policy unit: $1"; return 1; }
  executable=${3%% *}
  prefix="{ path=$executable ; argv[]=$3 ; ignore_errors=no ; "
  case "$value" in
    "$prefix"*) remainder=${value#"$prefix"} ;;
    *) refuse "guest temporary cleanup command is overridden: $1 $2"; return 1 ;;
  esac
  case "$remainder" in
    *'argv[]='*) refuse "extra guest temporary cleanup command: $1 $2"; return 1 ;;
  esac
}

unit_setting() {
  unit_loaded "$1" || return 1
  [ "$(systemctl show "$1" -p "$2" --value 2>/dev/null)" = "$3" ] \
    || { refuse "guest temporary policy unit setting differs: $1 $2"; return 1; }
}

# Reports every differing command and deadline; nothing here writes.
check_units() {
  units_failed=0 missing_units=
  unit_command subyard-tmp-shutdown.service ExecStart /usr/bin/true || units_failed=1
  unit_command subyard-tmp-shutdown.service ExecStop '/usr/local/lib/subyard-guest-tmp shutdown' || units_failed=1
  unit_command subyard-tmp-boot.service ExecStart '/usr/local/lib/subyard-guest-tmp boot' || units_failed=1
  unit_command subyard-tmp-clean.service ExecStart '/usr/local/lib/subyard-guest-tmp clean' || units_failed=1
  unit_command subyard-tmp-age-v2.service ExecStart /usr/local/lib/subyard-guest-tmp-age-v2 || units_failed=1
  unit_setting subyard-tmp-shutdown.service TimeoutStopUSec 30s || units_failed=1
  unit_setting subyard-tmp-shutdown.service TimeoutStopFailureMode kill || units_failed=1
  for unit in subyard-tmp-boot.service subyard-tmp-clean.service subyard-tmp-age-v2.service; do
    deadline=30s
    [ "$unit" != subyard-tmp-age-v2.service ] || deadline=15min
    unit_setting "$unit" TimeoutStartUSec "$deadline" || units_failed=1
    unit_setting "$unit" TimeoutStartFailureMode kill || units_failed=1
  done
  return "$units_failed"
}

# Runs after policy_guard verified every retired file present.
retire_policy() {
  if [ "$(systemctl show subyard-tmp-age.timer -p LoadState --value)" != not-found ]; then
    systemctl stop subyard-tmp-age.timer
  fi
  retired=0
  if [ -e "$retired_link" ] || [ -L "$retired_link" ]; then rm -- "$retired_link"; retired=1; fi
  while read -r file _; do
    if [ -e "$file" ]; then rm -- "$file"; retired=1; fi
  done <<EOF
$retired_files
EOF
  [ "$retired" = 0 ] || systemctl daemon-reload
}

apply_policy() {
  policy_guard apply
  for file in $policy_files; do
    mode=644
    case "$file" in /usr/local/lib/*) mode=755 ;; esac
    if [ -e "$file" ]; then
      [ "$(stat -c '%a' "$file")" = "$mode" ] || chmod "$mode" "$file"
      continue
    fi
    temporary=$(mktemp "${file%/*}/.subyard-tmp.XXXXXX")
    policy_content "$file" > "$temporary"
    chmod "$mode" "$temporary"
    mv -T "$temporary" "$file"
  done
  systemctl daemon-reload
  check_units
  # No --boot/--remove: installation never clears a running guest's /tmp.
  if [ ! -e /tmp/subyard-disposable ]; then mkdir -m 1777 /tmp/subyard-disposable; fi
  [ -d /tmp/subyard-disposable ] && [ ! -L /tmp/subyard-disposable ] \
    && [ "$(stat -c '%a:%u:%g' /tmp/subyard-disposable)" = 1777:0:0 ]
  systemd-tmpfiles --create /etc/subyard-guest-tmpfiles.conf
  systemctl enable subyard-tmp-shutdown.service subyard-tmp-boot.service subyard-tmp-clean.timer subyard-tmp-age-v2.timer
  # The ageing timer first runs 15 minutes after activation, never during apply.
  systemctl start subyard-tmp-shutdown.service subyard-tmp-clean.timer subyard-tmp-age-v2.timer
  retire_policy
}

wait_boot() {
  # Incus exec works before a new container's system bus and boot mounts are
  # ready. Finish boot before masking (which reloads the manager) or deciding
  # whether the active filesystem needs a restart. Degraded is a completed boot.
  # --wait returns when the manager finishes its boot jobs; poll only while the
  # manager cannot be reached yet. The budget only guards against a manager that
  # never answers or a boot job that never ends: the slowest observed nested boot
  # finished about 320 s after start, so 900 s is not a pacing deadline.
  timeout --kill-after=5 900 sh -c '
    while :; do
      rc=0
      state=$(systemctl is-system-running --wait 2>/dev/null) || rc=$?
      case "$state:$rc" in
        running:0|degraded:1) exit 0 ;;
        :1|unknown:1|offline:1) sleep 1 ;;
        *) echo "guest boot readiness failed: state=$state exit=$rc" >&2; exit 1 ;;
      esac
    done
  ' || { echo 'guest boot did not complete before temporary storage setup' >&2; exit 1; }
}

case "${1:-}" in
  wait-boot) wait_boot ;;
  assess)
    # Pre-consent observation: missing policy is eligible for installation.
    # Never mask, reload, clean or wait for a boot from this read-only leaf.
    # Exit 0 is disk-backed, 10 is memory-backed; 1 follows every reported finding.
    findings=0
    if [ -d /tmp ] && [ ! -L /tmp ]; then
      ownership=$(stat -c '%a:%u:%g' /tmp 2>/dev/null || echo unknown)
      [ "$ownership" = 1777:0:0 ] || { refuse "/tmp mode and owner are $ownership not 1777:0:0"; findings=1; }
      [ -w /tmp ] || { refuse '/tmp is not writable'; findings=1; }
    else
      refuse '/tmp is not a real directory'; findings=1
    fi
    tmp_mount_guard || findings=1
    policy_guard apply || findings=1
    memory=0
    # Ignore hidden over-mounted entries; classify only the visible filesystem.
    if filesystem=$(findmnt -n --uniq -T /tmp -o FSTYPE); then
      result=0
      mountpoint -q /tmp || result=$?
      case "$filesystem" in
        tmpfs|ramfs)
          memory=1
          case "$result" in
            0|32) ;;
            *) refuse "cannot inspect the /tmp mount: mountpoint exit $result"; findings=1 ;;
          esac
          ;;
        ext2|ext3|ext4|btrfs|xfs|zfs|overlay|virtiofs|9p)
          [ "$result" = 32 ] || { refuse "disk-backed /tmp is its own mount: mountpoint exit $result"; findings=1; }
          ;;
        *) refuse "unsupported /tmp filesystem: $filesystem"; findings=1 ;;
      esac
    else
      refuse 'cannot read the /tmp filesystem'; findings=1
    fi
    [ "$findings" = 0 ] || exit 1
    [ "$memory" = 0 ] || exit 10
    ;;
  apply)
    wait_boot
    [ -d /tmp ] && [ ! -L /tmp ]
    [ "$(stat -c '%a:%u:%g' /tmp)" = 1777:0:0 ]
    tmp_mount_guard
    policy_guard apply
    chmod 1777 /tmp
    systemctl mask tmp.mount
    apply_policy
    ;;
  check)
    # Readiness reports every unmet condition that provisioning can establish.
    # A previous boot's cleanup result is not one: no apply can change it, and
    # runtime ageing removes what an interrupted boot cleanup left behind.
    # Exit 0 is ready, 10 is memory-backed, 1 follows every reported finding.
    findings=0
    if [ -d /tmp ] && [ ! -L /tmp ]; then
      ownership=$(stat -c '%a:%u:%g' /tmp 2>/dev/null || echo unknown)
      [ "$ownership" = 1777:0:0 ] || { refuse "/tmp mode and owner are $ownership not 1777:0:0"; findings=1; }
      [ -w /tmp ] || { refuse '/tmp is not writable'; findings=1; }
    else
      refuse '/tmp is not a real directory'; findings=1
    fi
    [ "$(readlink /etc/systemd/system/tmp.mount 2>/dev/null)" = /dev/null ] \
      && [ "$(stat -c '%u:%g' /etc/systemd/system/tmp.mount 2>/dev/null)" = 0:0 ] \
      || { refuse 'guest tmp.mount is not masked'; findings=1; }
    policy_guard check || findings=1
    check_units || findings=1
    for unit in subyard-tmp-shutdown.service subyard-tmp-clean.timer subyard-tmp-age-v2.timer; do
      systemctl is-active --quiet "$unit" || { refuse "guest temporary policy unit is not active: $unit"; findings=1; }
    done
    memory=0
    if filesystem=$(findmnt -n --uniq -T /tmp -o FSTYPE); then
      case "$filesystem" in
        tmpfs|ramfs) memory=1 ;; # Installed policy needs the next native boot.
        ext2|ext3|ext4|btrfs|xfs|zfs|overlay|virtiofs|9p)
          not_mountpoint /tmp || { refuse 'disk-backed /tmp is its own mount'; findings=1; }
          ;;
        *) refuse "unsupported /tmp filesystem: $filesystem"; findings=1 ;;
      esac
    else
      refuse 'cannot read the /tmp filesystem'; findings=1
    fi
    if [ "$findings" != 0 ]; then
      [ "$memory" = 0 ] || refuse 'the active /tmp is memory-backed and needs a yard restart'
      exit 1
    fi
    [ "$memory" = 0 ] || exit 10
    ;;
  *) exit 2 ;;
esac
