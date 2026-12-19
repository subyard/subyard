#!/usr/bin/env bash
set -euo pipefail
test_root=$(mktemp -d "${TMPDIR:-/tmp}/subyard-herdr-policy.XXXXXX")
trap 'rm -rf -- "$test_root"' EXIT
mkdir "$test_root/bin"
export PATH="$test_root/bin:$PATH" DEV_USER=dev HERDR_TEST_CALLS="$test_root/calls"
export HERDR_TEST_POLICY="$test_root/00-subyard-herdr.conf"
cat > "$test_root/bin/sshd" <<'SSHD'
#!/bin/sh
case "$*" in
  -t) printf 'check syntax\n' >> "$HERDR_TEST_CALLS" ;;
  '-T -C user=dev,addr=127.0.0.1,host=localhost,laddr=127.0.0.1,lport=22')
    printf 'check effective configuration\n' >> "$HERDR_TEST_CALLS"
    # A Match block for the development user overrides only the connection-specific result.
    printf 'passwordauthentication %s\nkbdinteractiveauthentication %s\n' \
      "${HERDR_TEST_MATCH_PASSWORD:-${HERDR_TEST_PASSWORD:-no}}" "${HERDR_TEST_INTERACTIVE:-no}"
    # OpenSSH 9.8 and later always print their per-source penalties.
    if [ "${HERDR_TEST_PENALTIES:-yes}" != no ]; then
      printf 'persourcepenalties crash:90 authfail:5\npersourcepenaltyexemptlist %s\n' \
        "${HERDR_TEST_EXEMPT:-$(sed -n 's/^PerSourcePenaltyExemptList //p' "$HERDR_TEST_POLICY" 2>/dev/null)}"
    fi ;;
  -T)
    printf 'passwordauthentication %s\nkbdinteractiveauthentication %s\n' \
      "${HERDR_TEST_PASSWORD:-no}" "${HERDR_TEST_INTERACTIVE:-no}" ;;
  *) exit 1 ;;
esac
SSHD
cat > "$test_root/bin/systemctl" <<'SYSTEMCTL'
#!/bin/sh
[ "$*" = 'reload ssh.service' ] || exit 1
printf 'reload\n' >> "$HERDR_TEST_CALLS"
SYSTEMCTL
chmod 0755 "$test_root/bin/"*
policy="$test_root/00-subyard-herdr.conf"
sed -e "s|^policy=.*|policy=$policy|" -e "s|/usr/sbin/sshd|$test_root/bin/sshd|" \
    -e "s/ = 0:644 / = $(id -u):644 /" -e "s/ = 0: ] / = $(id -u): ] /" scripts/lib/sshd.sh config/profiles/herdr/guest-ssh.sh > "$test_root/guest-ssh.sh"
printf 'check effective configuration\ncheck syntax\ncheck effective configuration\nreload\n' > "$test_root/install-calls"
printf '# Managed by the Subyard Herdr profile\nPasswordAuthentication no\nKbdInteractiveAuthentication no\n' > "$test_root/legacy-policy"
{ cat "$test_root/legacy-policy"; printf 'PerSourcePenaltyExemptList 127.0.0.1,::1\n'; } > "$test_root/expected-policy"
sh "$test_root/guest-ssh.sh" ensure dev
cmp "$HERDR_TEST_CALLS" "$test_root/install-calls"
cmp "$test_root/expected-policy" "$policy"
[ "$(stat -c %a "$policy")" = 644 ]
: > "$HERDR_TEST_CALLS"
sh "$test_root/guest-ssh.sh" check dev
# A current drop-in is only validated, not rewritten or reloaded.
sh "$test_root/guest-ssh.sh" ensure dev
if grep -Exq 'check syntax|reload' "$HERDR_TEST_CALLS"; then exit 1; fi
# sshd without per-source penalties gets no exemption; the previous policy is
# stale on a newer sshd and ensure upgrades it.
rm -f -- "$policy"
HERDR_TEST_PENALTIES=no sh "$test_root/guest-ssh.sh" ensure dev
cmp "$test_root/legacy-policy" "$policy"
HERDR_TEST_PENALTIES=no sh "$test_root/guest-ssh.sh" check dev
if sh "$test_root/guest-ssh.sh" check dev; then exit 1; fi
sh "$test_root/guest-ssh.sh" ensure dev
cmp "$test_root/expected-policy" "$policy"
: > "$HERDR_TEST_CALLS"
sh "$test_root/guest-ssh.sh" remove
sh "$test_root/guest-ssh.sh" absent
sh "$test_root/guest-ssh.sh" remove
printf 'check syntax\nreload\n' | cmp - "$HERDR_TEST_CALLS"

: > "$HERDR_TEST_CALLS"
printf 'PasswordAuthentication yes\nKbdInteractiveAuthentication yes\n' > "$test_root/00-operator.conf"
if HERDR_TEST_PASSWORD=yes HERDR_TEST_INTERACTIVE=yes sh "$test_root/guest-ssh.sh" ensure dev 2> "$test_root/error"; then exit 1; fi
grep -Fq 'Remove the overriding PasswordAuthentication directive' "$test_root/error"
grep -Fq 'Remove the overriding KbdInteractiveAuthentication directive' "$test_root/error"
sh "$test_root/guest-ssh.sh" absent
printf 'check effective configuration\ncheck syntax\ncheck effective configuration\n' | cmp - "$HERDR_TEST_CALLS"
printf 'PasswordAuthentication yes\nKbdInteractiveAuthentication yes\n' | cmp - "$test_root/00-operator.conf"

tail -n +2 "$test_root/legacy-policy" > "$test_root/original-policy"
install -m 0644 "$test_root/original-policy" "$policy"
if sh "$test_root/guest-ssh.sh" check dev; then exit 1; fi
if HERDR_TEST_PASSWORD=yes sh "$test_root/guest-ssh.sh" ensure dev 2>/dev/null; then exit 1; fi
cmp "$test_root/original-policy" "$policy"
sh "$test_root/guest-ssh.sh" ensure dev
cmp "$test_root/expected-policy" "$policy"
sh "$test_root/guest-ssh.sh" check dev
# An owned drop-in with only a drifted mode is rewritten; a group-writable one is refused.
chmod 0600 "$policy"
if sh "$test_root/guest-ssh.sh" check dev; then exit 1; fi
sh "$test_root/guest-ssh.sh" ensure dev
[ "$(stat -c %a "$policy")" = 644 ]
chmod 0664 "$policy"
if sh "$test_root/guest-ssh.sh" ensure dev 2>/dev/null; then exit 1; fi
chmod 0644 "$policy"

printf 'PasswordAuthentication yes\n' > "$policy"
if sh "$test_root/guest-ssh.sh" remove 2>/dev/null; then exit 1; fi
grep -Fxq 'PasswordAuthentication yes' "$policy"

: > "$HERDR_TEST_CALLS"
rm -f -- "$policy" "$test_root/00-operator.conf"
# A Match block that enables passwords for the development user is a refusal.
if HERDR_TEST_MATCH_PASSWORD=yes sh "$test_root/guest-ssh.sh" ensure dev 2> "$test_root/error"; then exit 1; fi
grep -Fq 'Remove the overriding PasswordAuthentication directive' "$test_root/error"
sh "$test_root/guest-ssh.sh" absent
# An earlier exempt list without the proxy source makes ours inert.
if HERDR_TEST_EXEMPT=10.0.0.1 sh "$test_root/guest-ssh.sh" ensure dev 2> "$test_root/error"; then exit 1; fi
grep -Fq 'Remove the overriding PerSourcePenaltyExemptList directive' "$test_root/error"
sh "$test_root/guest-ssh.sh" absent
if sh "$test_root/guest-ssh.sh" ensure 2>/dev/null; then exit 1; fi
