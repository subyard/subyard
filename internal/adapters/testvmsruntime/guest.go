package testvmsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	guestDependencyRevision = "subyard-test-vms-dependencies-v5"
	guestToolchainTimeout   = 30 * time.Minute
	guestToolchainKillAfter = 10 * time.Second
)

func guestToolchainCommand(script string, deadline, killAfter time.Duration) []string {
	return []string{
		"timeout", "--signal=TERM",
		fmt.Sprintf("--kill-after=%.0f", killAfter.Seconds()),
		fmt.Sprintf("%.0f", deadline.Seconds()),
		"sh", "-eu", "-c", script,
	}
}

func (runtime *Runtime) cloudConfig() string {
	publicKey, _ := os.ReadFile(runtime.Config.keyPath() + ".pub")
	workerKey, _ := normalizedPublicKey(string(publicKey))
	var agentLine string
	if runtime.Config.AgentPublicKey != "" {
		agentKey, _ := normalizedPublicKey(runtime.Config.AgentPublicKey)
		agentLine = "      - " + agentKey + " " + agentKeyMarker + "\n"
	}
	// The base already has dev. Leave account activation to configureGuestSSH;
	// cloud-init warns when passwd is supplied for an existing user.
	return `#cloud-config
users:
  - default
  - name: dev
    groups: [sudo]
    shell: /bin/bash
    sudo: ALL=(ALL) NOPASSWD:ALL
    lock_passwd: true
    ssh_authorized_keys:
      - ` + workerKey + "\n" + agentLine + `ssh_pwauth: false
`
}

// A guest reboot that Incus serves with a new QEMU process passes through STOPPED for
// about two seconds. Only STOPPED held across this window means no boot is in progress,
// as in scripts/lib/host.sh incus_wait_instance_agent.
const vmStoppedWindow = 30 * time.Second

// vmStoppedError ends an agent wait: nothing restarts a VM that stopped during boot.
type vmStoppedError struct{ held time.Duration }

func (err *vmStoppedError) Error() string {
	return fmt.Sprintf("error_kind=vm_stopped status=STOPPED held=%s", err.held)
}

// consoleWatch keeps the newest console log of one VM. Incus copies the console ring buffer
// to its log file only when it is read, and rotates that file when it starts the VM again.
// A rotated log is kept as the earlier one.
type consoleWatch struct {
	mu              sync.Mutex
	earlier, latest string
	paused          bool
	// reading is held during a read, so pause can wait for one in flight.
	reading sync.Mutex
	stop    func() string
}

// consoleLogRotated says whether a console read starts a new log rather than continuing the
// previous read. An uncut log only grows, so it keeps the previous uncut read as its prefix;
// a log past the tail limit is never new, and a new log is uncut.
func consoleLogRotated(previous, value string) bool {
	if previous == "" || strings.HasPrefix(value, consoleTailOmitted) {
		return false
	}
	return strings.HasPrefix(previous, consoleTailOmitted) || !strings.HasPrefix(value, previous)
}

// Poll independently of the serial agent waits. QEMU may discard the console
// ring of one VM while the broker is preparing another.
func (runtime *Runtime) watchConsole(ctx context.Context, vm string, interval time.Duration) *consoleWatch {
	watch := &consoleWatch{}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			watch.read(ctx, runtime, vm)
			select {
			case <-ctx.Done():
			case <-ticker.C:
			}
		}
	}()
	watch.stop = sync.OnceValue(func() string {
		cancel()
		<-done
		return watch.peek()
	})
	return watch
}

func (watch *consoleWatch) read(ctx context.Context, runtime *Runtime, vm string) {
	watch.reading.Lock()
	defer watch.reading.Unlock()
	watch.mu.Lock()
	paused := watch.paused
	watch.mu.Unlock()
	if paused {
		return
	}
	value, err := runtime.readBootLog(ctx, "console", vm, "--show-log", "--project", runtime.Config.Project)
	if err != nil || value == "" {
		return
	}
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if consoleLogRotated(watch.latest, value) {
		watch.earlier = watch.latest
	}
	watch.latest = value
}

// pause stops the reads until resume and waits for a read in flight. A console read holds
// Incus's instance operation lock, which makes a concurrent start or stop fail as busy.
func (watch *consoleWatch) pause() {
	if watch == nil {
		return
	}
	watch.mu.Lock()
	watch.paused = true
	watch.mu.Unlock()
	watch.reading.Lock()
	watch.reading.Unlock() //nolint:staticcheck // Waits for the read in flight.
}

func (watch *consoleWatch) resume() {
	if watch == nil {
		return
	}
	watch.mu.Lock()
	watch.paused = false
	watch.mu.Unlock()
}

// peek returns the newest console log read so far without ending the watch.
func (watch *consoleWatch) peek() string {
	if watch == nil {
		return ""
	}
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if watch.earlier != "" {
		return watch.earlier + "\n[console log restarted]\n" + watch.latest
	}
	return watch.latest
}

// end stops the watch; a nil watch has nothing to stop.
func (watch *consoleWatch) end() {
	if watch != nil {
		watch.stop()
	}
}

func (runtime *Runtime) watchBootConsole(ctx context.Context, vm string) func() string {
	return runtime.watchConsole(ctx, vm, time.Second).stop
}

func (runtime *Runtime) waitAgentReachable(ctx context.Context, vm, label string, stopConsole func() string, restartBootReset bool) error {
	var stoppedSince time.Time
	var lastConsole string
	isVM := !runtime.Config.systemContainer()
	restarts := 0
	err := runtime.waitFor(ctx, label, func(ctx context.Context) error {
		_, err := runtime.guest(ctx, vm, nil, "true")
		if err == nil {
			return nil
		}
		// An unreadable state is not evidence of a stop; keep waiting on the agent.
		state, stateErr := instanceColumn(ctx, runtime.incus, runtime.Config.Project, vm, "s")
		if stateErr != nil || strings.TrimSpace(state) != "STOPPED" {
			// Incus can discard a VM's console ring when QEMU exits.
			if isVM && stopConsole == nil && stateErr == nil && strings.TrimSpace(state) == "RUNNING" {
				if value, err := runtime.readBootLog(ctx, "console", vm, "--show-log", "--project", runtime.Config.Project); err == nil && value != "" {
					lastConsole = value
				}
			}
			stoppedSince = time.Time{}
			return err
		}
		// The QMP log is complete once Incus reports STOPPED; read it once per stop.
		if isVM && restartBootReset && restarts < bootResetRestarts && stoppedSince.IsZero() {
			attempted, restartErr := runtime.restartAfterBootReset(ctx, vm, restarts+1)
			if attempted {
				restarts++
				stoppedSince = time.Time{}
				if restartErr != nil {
					return restartErr
				}
				return err
			}
		}
		now := runtime.Now()
		if stoppedSince.IsZero() {
			stoppedSince = now
		}
		if held := now.Sub(stoppedSince); held >= vmStoppedWindow {
			return &vmStoppedError{held: held.Round(time.Second)}
		}
		return err
	})
	if stopConsole != nil {
		lastConsole = stopConsole()
	}
	if err != nil {
		var failure *readinessFailure
		if isVM && errors.As(err, &failure) && failure.stoppedDuringBoot() {
			failure.bootDiagnostics = runtime.stoppedVMLogs(ctx, vm, lastConsole)
		}
		return guestReadinessFailure(err, vm, "incus-agent")
	}
	return nil
}

// restartBootReset allows restarts after Incus's boot reset race, which only a first boot hits.
func (runtime *Runtime) waitAgent(ctx context.Context, vm string, stopConsole func() string, restartBootReset bool) error {
	if err := runtime.waitAgentReachable(ctx, vm, "waiting for "+vm+" Incus agent", stopConsole, restartBootReset); err != nil {
		var failure *readinessFailure
		if !runtime.Config.systemContainer() && errors.As(err, &failure) && failure.Expired {
			failure.bootDiagnostics = map[string]string{"boot_qemu_process": runtime.bootQEMUProcess(ctx, vm)}
		}
		return err
	}
	fmt.Fprintf(runtime.Stdout, "  [ ok ] %s Incus agent is ready\n", vm)
	// Reap the native command before returning: diagnostics must not compete
	// with an active instance operation. The parent remains usable for recovery.
	started := runtime.Now()
	cloudCtx, cancel := context.WithTimeout(ctx, runtime.Config.BootTimeout)
	defer cancel()
	fmt.Fprintf(runtime.Stdout, "  [ .. ] waiting for %s cloud-init\n", vm)
	body, err := runtime.guest(cloudCtx, vm, nil, "timeout", "--kill-after=10",
		fmt.Sprint(max(1, int((runtime.Config.BootTimeout+time.Second-1)/time.Second))),
		"cloud-init", "status", "--wait", "--format", "json")
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	probeErr := err
	if err != nil {
		// Preserve native exit and cancellation identity without command output.
		var native *CommandError
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// Context errors are safe to retain as the readiness cause.
		} else if errors.As(err, &native) {
			err = &CommandError{Name: "cloud-init", ExitCode: native.ExitCode,
				Duration: native.Duration, Message: "status command failed"}
		} else {
			err = fmt.Errorf("%s cloud-init command failed", vm)
		}
	} else {
		// A disabled datasource can exit zero. Require positive completion
		// before any guest package installation or post-upgrade publication.
		var status struct {
			Status         string `json:"status"`
			ExtendedStatus string `json:"extended_status"`
		}
		if len(body) > 64<<10 || json.Unmarshal([]byte(body), &status) != nil {
			err = fmt.Errorf("%s cloud-init status is invalid", vm)
		} else if status.Status != "done" || (status.ExtendedStatus != "" && status.ExtendedStatus != "done") {
			err = fmt.Errorf("%s cloud-init did not complete successfully", vm)
		}
	}
	expired := cloudCtx.Err() != nil || !runtime.Now().Before(started.Add(runtime.Config.BootTimeout))
	if err != nil || expired {
		if err == nil {
			err = context.DeadlineExceeded
		}
		return errors.Join(&readinessFailure{Label: "waiting for " + vm + " cloud-init", VM: vm, Phase: "cloud-init",
			Budget: runtime.Config.BootTimeout, StartedAt: started, ObservedAt: runtime.Now(), LastProbe: readinessProbeMetadata(err),
			Expired: expired, probeError: probeErr}, err)
	}
	return nil
}

// Reserve exit 255 for Incus. A command in the guest can also exit 255, so report
// its status on stderr and return a different failure code to the exec client.
const guestExecStatus = `"$@"
status=$?
if [ "$status" -eq 255 ]; then
  printf 'guest command exited with status 255\n' >&2
  exit 254
fi
exit "$status"`

func (runtime *Runtime) guestWithExecStatus(ctx context.Context, vm string, environment []string, arguments ...string) (string, error) {
	command := append([]string{"sh", "-c", guestExecStatus, "sh"}, arguments...)
	return runtime.guest(ctx, vm, environment, command...)
}

func (runtime *Runtime) configureGuestSSH(ctx context.Context, vm string) error {
	if _, err := runtime.guestWithExecStatus(ctx, vm, nil, "usermod", "--password", "x", "dev"); err != nil {
		return err
	}
	account, err := runtime.guestWithExecStatus(ctx, vm, nil, "passwd", "--status", "dev")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(account, "dev P ") {
		return fmt.Errorf("%s dev account did not become key-login capable", vm)
	}
	const sudoPolicy = `target=/etc/sudoers.d/90-subyard-e2e-dev
temp="$(mktemp /etc/sudoers.d/.subyard-e2e-dev.XXXXXX)"
printf "dev ALL=(ALL) NOPASSWD:ALL\n" > "$temp"
chmod 0440 "$temp"
visudo -cf "$temp"
mv -f "$temp" "$target"`
	if _, err := runtime.guestWithExecStatus(ctx, vm, nil, "sh", "-eu", "-c", sudoPolicy); err != nil {
		return err
	}
	if _, err := runtime.guestWithExecStatus(ctx, vm, nil,
		"runuser", "-u", "dev", "--", "sudo", "-n", "true"); err != nil {
		return fmt.Errorf("%s passwordless sudo is not available: %w", vm, err)
	}
	const sshPolicy = `directory=/etc/ssh/sshd_config.d
target="$directory/00-subyard-e2e.conf"
main=/etc/ssh/sshd_config
install -d -m 0755 "$directory"
test -f "$main"
test ! -L "$main"
temp="$(mktemp "$directory/.subyard-e2e.XXXXXX")"
body="$(mktemp /etc/ssh/.sshd-config-body.XXXXXX)"
main_temp="$(mktemp /etc/ssh/.sshd-config.XXXXXX)"
trap 'rm -f "$temp" "$body" "$main_temp"' EXIT
printf "PasswordAuthentication no\nKbdInteractiveAuthentication no\n" > "$temp"
chmod 0644 "$temp"
mv -f "$temp" "$target"
awk '
  /^# subyard-e2e-begin$/ { managed=1; next }
  /^# subyard-e2e-end$/ { managed=0; next }
  !managed { print }
' "$main" > "$body"
{
  printf "# subyard-e2e-begin\n"
  printf "PasswordAuthentication no\nKbdInteractiveAuthentication no\n"
  printf "# subyard-e2e-end\n"
  cat "$body"
} > "$main_temp"
chmod 0600 "$main_temp"
mv -f "$main_temp" "$main"
rm -f "$body"
trap - EXIT
ssh-keygen -A
install -d -m 0755 /run/sshd
sshd -t
# Socket-activated installations can have no running sshd yet.
systemctl reload-or-restart ssh.service`
	if _, err := runtime.guestWithExecStatus(ctx, vm, nil, "sh", "-eu", "-c", sshPolicy); err != nil {
		return err
	}
	sshdConfig, err := runtime.guestWithExecStatus(ctx, vm, nil, "sshd", "-T")
	if err != nil {
		return err
	}
	if !linePresent(sshdConfig, "passwordauthentication no") {
		return fmt.Errorf("%s SSH password authentication is not disabled", vm)
	}
	if _, err := runtime.guestWithExecStatus(ctx, vm, nil, "systemctl", "is-active", "--quiet", "ssh"); err != nil {
		return err
	}
	fmt.Fprintf(runtime.Stdout, "  [ ok ] %s cloud-init and SSH service are ready\n", vm)
	return nil
}

const guestToolchainCheck = `test "$(cat /var/lib/subyard/e2e-dependencies.revision 2>/dev/null)" = "$DEPENDENCY_REVISION" &&
command -v git >/dev/null &&
command -v curl >/dev/null &&
command -v jq >/dev/null &&
command -v rg >/dev/null &&
command -v go >/dev/null &&
command -v make >/dev/null &&
command -v shellcheck >/dev/null &&
command -v sshd >/dev/null &&
command -v sudo >/dev/null &&
command -v sg >/dev/null &&
command -v zsh >/dev/null`

func (runtime *Runtime) checkGuestTools(ctx context.Context, vm string) error {
	_, err := runtime.guestWithExecStatus(ctx, vm, []string{"DEPENDENCY_REVISION=" + guestDependencyRevision}, "sh", "-c", guestToolchainCheck)
	return err
}

type guestToolchainError struct {
	cause  error
	output string
}

func (err *guestToolchainError) Error() string { return err.cause.Error() }
func (err *guestToolchainError) Unwrap() error { return err.cause }

const guestRepairPackages = "dpkg --force-confdef --force-confold --configure -a"

// A security.ubuntu.com backend can serve an index that lists files it does
// not have yet, which fails the install with 404. archive.ubuntu.com carries the
// same pool, and apt fetches a file one URI misses from the next URI of the entry.
const guestUbuntuSecurityFallback = `ubuntu_sources=/etc/apt/sources.list.d/ubuntu.sources
# Only a regular file that still has the stock line is edited; sed -i would replace a symlink.
if [ -f "$ubuntu_sources" ] && [ ! -L "$ubuntu_sources" ] &&
  grep -Eqx 'URIs: http://security\.ubuntu\.com/ubuntu/?' "$ubuntu_sources"; then
  sed -i 's#^URIs: http://security\.ubuntu\.com/ubuntu/\{0,1\}$#URIs: http://security.ubuntu.com/ubuntu/ http://archive.ubuntu.com/ubuntu/#' "$ubuntu_sources"
fi`

// The previous exec can leave apt running. Its descendants inherit the lock,
// and the revision marker becomes valid only once the install finishes.
const guestToolchainInstall = `install -d -m 0755 /var/lib/subyard
exec 9>/var/lib/subyard/.e2e-toolchain.lock
flock 9
if ` + guestToolchainCheck + `; then exit 0; fi
rm -f -- /var/lib/subyard/e2e-dependencies.revision
export DEBIAN_FRONTEND=noninteractive
# APT refuses to proceed while the dpkg journal has a numeric entry.
for update in /var/lib/dpkg/updates/[0-9]*; do
  case "${update##*/}" in *[!0-9]*) continue ;; esac
  ` + guestRepairPackages + `
  break
done
` + guestUbuntuSecurityFallback + `
apt_options='Acquire::Retries=5'
group_tools=''
if ! command -v sg >/dev/null 2>&1; then group_tools=util-linux-extra; fi
apt-get -o "$apt_options" -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 update -qq
apt-get -o "$apt_options" -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30 install -y -qq --no-install-recommends \
  build-essential ca-certificates curl expect git golang-go jq make openssh-client openssh-server ripgrep shellcheck sudo tar xz-utils zsh $group_tools
temp="$(mktemp /var/lib/subyard/.e2e-dependencies.XXXXXX)"
trap 'rm -f "$temp"' EXIT
printf '%s\n' "$DEPENDENCY_REVISION" > "$temp"
chmod 0644 "$temp"
mv -f "$temp" /var/lib/subyard/e2e-dependencies.revision
trap - EXIT`

func (runtime *Runtime) ensureGuestTools(ctx context.Context, vm string, returnProbeDisconnect bool) error {
	dependencyEnvironment := []string{"DEPENDENCY_REVISION=" + guestDependencyRevision}
	if err := runtime.checkGuestTools(ctx, vm); err != nil {
		if returnProbeDisconnect && incusExecDisconnected(err) {
			return &guestToolchainError{cause: err}
		}
		var failedOutput string
		if err := runtime.progress(ctx, "installing test toolchain in "+vm, func() error {
			command := guestToolchainCommand(
				guestToolchainInstall, guestToolchainTimeout, guestToolchainKillAfter,
			)
			output, err := runtime.guestWithExecStatus(ctx, vm, dependencyEnvironment, command...)
			if err != nil {
				var native *CommandError
				if errors.As(err, &native) && native.Message != strings.TrimSpace(output) {
					output += "\n" + native.Message
				}
				failedOutput = redactBrokerLogTail(output)
			}
			return err
		}); err != nil {
			return &guestToolchainError{cause: err, output: failedOutput}
		}
		fmt.Fprintf(runtime.Stdout, "  [ ok ] %s test toolchain is ready\n", vm)
	}
	if runtime.Config.systemContainer() && runtime.allocation != nil {
		const seed = `set -eu
for variant in minimal cloud; do
  cd "/var/lib/subyard/product-image/$variant"
  fingerprint=$(cat fingerprint)
  alias=subyard-e2e-debian-13-$variant-container
  if ! incus image info "$alias" --project default >/dev/null 2>&1; then
    incus image import yard* --project default --alias "$alias"
  fi
  incus image list "$alias" --project default --format json | jq -e --arg fp "$fingerprint" \
    'length == 1 and .[0].fingerprint == $fp and .[0].type == "container"' >/dev/null
done`
		if _, err := runtime.guestWithExecStatus(ctx, vm, nil, "sh", "-c", seed); err != nil {
			return err
		}
	}
	return runtime.configureGuestSSH(ctx, vm)
}

func (runtime *Runtime) installManagedGuestKeys(ctx context.Context, vm string) error {
	workerPayload, err := os.ReadFile(runtime.Config.keyPath() + ".pub")
	if err != nil {
		return err
	}
	workerKey, err := normalizedPublicKey(string(workerPayload))
	if err != nil {
		return fmt.Errorf("%s worker identity is invalid", vm)
	}
	agentKey := ""
	if runtime.Config.AgentPublicKey != "" {
		agentKey, err = normalizedPublicKey(runtime.Config.AgentPublicKey)
		if err != nil {
			return err
		}
	}
	revokedKey := ""
	if payload, readErr := os.ReadFile(runtime.Config.revokedKey()); readErr == nil {
		revokedKey, _ = normalizedPublicKey(string(payload))
	}
	const reconcile = `home=/home/dev
ssh_dir="$home/.ssh"
authorized="$ssh_dir/authorized_keys"
install -d -m 0700 -o dev -g dev "$ssh_dir"
touch "$authorized"
temp="$(mktemp "$ssh_dir/.authorized-keys.XXXXXX")"
revoked_type="${REVOKED_WORKER_KEY%% *}"
revoked_blob="${REVOKED_WORKER_KEY#* }"
awk -v agent_marker="$AGENT_KEY_MARKER" \
    -v revoked_type="$revoked_type" -v revoked_blob="$revoked_blob" '
  $NF == "subyard-test-vms" || $NF == "subyard-managed-e2e-worker" || $NF == agent_marker { next }
  {
    drop = 0
    if (revoked_type != "" && revoked_blob != "") {
      for (i = 1; i < NF; i++) {
        if ($i == revoked_type && $(i + 1) == revoked_blob) drop = 1
      }
    }
    if (!drop) print
  }
' "$authorized" > "$temp"
printf "%s subyard-managed-e2e-worker\n" "$WORKER_KEY" >> "$temp"
[ -z "$AGENT_KEY" ] || printf "%s %s\n" "$AGENT_KEY" "$AGENT_KEY_MARKER" >> "$temp"
chmod 0600 "$temp"
chown dev:dev "$temp"
mv -f "$temp" "$authorized"`
	_, err = runtime.guest(ctx, vm, []string{
		"WORKER_KEY=" + workerKey,
		"AGENT_KEY=" + agentKey,
		"REVOKED_WORKER_KEY=" + revokedKey,
		"AGENT_KEY_MARKER=" + agentKeyMarker,
	}, "sh", "-eu", "-c", reconcile)
	if err != nil {
		return err
	}
	const reconcileRoot = `ssh_dir=/root/.ssh
authorized="$ssh_dir/authorized_keys"
install -d -m 0700 "$ssh_dir"
touch "$authorized"
temp="$(mktemp "$ssh_dir/.authorized-keys.XXXXXX")"
awk -v marker="$AGENT_KEY_MARKER" '$NF != marker { print }' "$authorized" > "$temp"
[ -z "$AGENT_KEY" ] || printf "%s %s\n" "$AGENT_KEY" "$AGENT_KEY_MARKER" >> "$temp"
chmod 0600 "$temp"
mv -f "$temp" "$authorized"`
	_, err = runtime.guest(ctx, vm, []string{
		"AGENT_KEY=" + agentKey, "AGENT_KEY_MARKER=" + agentKeyMarker,
	}, "sh", "-eu", "-c", reconcileRoot)
	return err
}

func (runtime *Runtime) installLeaseContext(
	ctx context.Context, vm string, grant LeaseGrant,
) error {
	context := LeaseContext{
		SchemaVersion: LeaseAttributionSchemaVersion,
		Yard:          "unknown",
		Project:       "legacy",
		Run:           "unknown",
		Purpose:       "agent-e2e",
	}
	if grant.Context != nil {
		context = *grant.Context
	}
	payload, err := json.Marshal(struct {
		SchemaVersion int    `json:"schema_version"`
		Yard          string `json:"yard,omitempty"`
		Project       string `json:"project"`
		Checkout      string `json:"checkout,omitempty"`
		Run           string `json:"run"`
		Purpose       string `json:"purpose"`
		Slot          string `json:"slot"`
	}{
		SchemaVersion: context.SchemaVersion,
		Yard:          context.Yard,
		Project:       context.Project,
		Checkout:      context.Checkout,
		Run:           context.Run,
		Purpose:       context.Purpose,
		Slot:          grant.SlotID,
	})
	if err != nil {
		return err
	}
	const install = `state=/var/lib/subyard/e2e-lease-context.json
target=/run/subyard-e2e-lease.json
unit=/etc/systemd/system/subyard-e2e-lease-context.service
install -d -m 0755 /var/lib/subyard
temp="$(mktemp /var/lib/subyard/.e2e-lease-context.XXXXXX)"
unit_temp="$(mktemp /etc/systemd/system/.subyard-e2e-lease-context.XXXXXX)"
trap 'rm -f "$temp" "$unit_temp"' EXIT
printf "%s\n" "$LEASE_CONTEXT" > "$temp"
chmod 0600 "$temp"
mv -f "$temp" "$state"
cat > "$unit_temp" <<'EOF'
[Unit]
Description=Restore active Subyard E2E lease context after guest reboot
Before=ssh.service
ConditionPathExists=/var/lib/subyard/e2e-lease-context.json

[Service]
Type=oneshot
ExecStart=/usr/bin/install -m 0444 -o root -g root /var/lib/subyard/e2e-lease-context.json /run/subyard-e2e-lease.json

[Install]
WantedBy=multi-user.target
EOF
chmod 0644 "$unit_temp"
if ! cmp -s "$unit_temp" "$unit"; then
  mv -f "$unit_temp" "$unit"
  systemctl daemon-reload
else
  rm -f "$unit_temp"
fi
systemctl enable subyard-e2e-lease-context.service >/dev/null
systemctl restart subyard-e2e-lease-context.service
cmp -s "$state" "$target"
trap - EXIT`
	if _, err := runtime.guest(ctx, vm, []string{
		"LEASE_CONTEXT=" + string(payload),
	}, "sh", "-eu", "-c", install); err != nil {
		return fmt.Errorf("%s lease context: %w", vm, err)
	}
	return nil
}

func (runtime *Runtime) removeLeaseContext(ctx context.Context, vm string) error {
	_, err := runtime.guest(ctx, vm, nil, "rm", "-f",
		"/run/subyard-e2e-lease.json", "/var/lib/subyard/e2e-lease-context.json")
	return err
}

func (runtime *Runtime) recordHostKey(ctx context.Context, vm string) error {
	address, err := runtime.vmIP(ctx, vm)
	if err != nil {
		return fmt.Errorf("%s has no IPv4 address on its default-route interface: %w", vm, err)
	}
	var scanned string
	if err := runtime.waitFor(ctx, "waiting for "+vm+" SSH host key ("+address+")", func(ctx context.Context) error {
		stdout, _, runErr := runtime.Runner.Run(ctx, "ssh-keyscan",
			[]string{"-T", "3", address}, nil, nil)
		if runErr == nil && len(strings.TrimSpace(string(stdout))) == 0 {
			runErr = fmt.Errorf("empty host key")
		}
		if runErr == nil {
			scanned = string(stdout)
		}
		return runErr
	}); err != nil {
		return guestReadinessFailure(err, vm, "ssh-host-key")
	}
	file, err := os.OpenFile(runtime.Config.knownHosts(), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(file, strings.TrimSpace(scanned))
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	fmt.Fprintf(runtime.Stdout, "  [ ok ] %s SSH host key recorded\n", vm)
	return nil
}

func (runtime *Runtime) sshSmoke(ctx context.Context, vm string) error {
	address, err := runtime.vmIP(ctx, vm)
	if err != nil {
		return err
	}
	arguments := []string{
		"-i", runtime.Config.keyPath(), "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + runtime.Config.knownHosts(),
		"-o", "ConnectTimeout=8", "dev@" + address, "--", "sudo", "-n", "true",
	}
	if err := runtime.waitFor(ctx, "verifying "+vm+" SSH and passwordless sudo", func(ctx context.Context) error {
		_, _, runErr := runtime.Runner.Run(ctx, "ssh", arguments, nil, nil)
		return runErr
	}); err != nil {
		return guestReadinessFailure(err, vm, "ssh-sudo")
	}
	fmt.Fprintf(runtime.Stdout, "  [ ok ] %s SSH and passwordless sudo verified\n", vm)
	return nil
}

func (runtime *Runtime) guestPeerKey(ctx context.Context, vm string) (string, error) {
	const ensure = `install -d -m 0700 -o dev -g dev /home/dev/.ssh
if [ ! -s /home/dev/.ssh/id_ed25519 ] || [ ! -s /home/dev/.ssh/id_ed25519.pub ]; then
  rm -f /home/dev/.ssh/id_ed25519 /home/dev/.ssh/id_ed25519.pub
  runuser -u dev -- ssh-keygen -q -t ed25519 -N "" -C subyard-e2e-peer \
    -f /home/dev/.ssh/id_ed25519
fi
awk '$1 == "ssh-ed25519" && NF >= 2 { print $1 " " $2; exit }' \
  /home/dev/.ssh/id_ed25519.pub`
	value, err := runtime.guest(ctx, vm, nil, "sh", "-eu", "-c", ensure)
	if err != nil {
		return "", err
	}
	return validatePublicKey(vm+" peer identity", value)
}

func (runtime *Runtime) guestHostKey(ctx context.Context, vm string) (string, error) {
	value, err := runtime.guest(ctx, vm, nil, "awk",
		`$1 == "ssh-ed25519" && NF >= 2 { print $1 " " $2; exit }`,
		"/etc/ssh/ssh_host_ed25519_key.pub")
	if err != nil {
		return "", err
	}
	return validatePublicKey(vm+" host identity", value)
}

func (runtime *Runtime) installGuestPeerTrust(
	ctx context.Context,
	target, peerIP, peerKey, peerHostKey string,
) error {
	const install = `home=/home/dev
ssh_dir="$home/.ssh"
authorized="$ssh_dir/authorized_keys"
known="$ssh_dir/known_hosts"
temp="$(mktemp "$ssh_dir/.known-hosts.XXXXXX")"
install -d -m 0700 -o dev -g dev "$ssh_dir"
touch "$authorized" "$known"
grep -qxF "$PEER_PUBLIC_KEY" "$authorized" || printf "%s\n" "$PEER_PUBLIC_KEY" >> "$authorized"
awk -v ip="$PEER_IP" '$1 != ip { print }' "$known" > "$temp"
printf "%s %s\n" "$PEER_IP" "$PEER_HOST_KEY" >> "$temp"
chmod 0600 "$authorized" "$temp"
chown dev:dev "$authorized" "$temp"
mv -f "$temp" "$known"`
	_, err := runtime.guest(ctx, target, []string{
		"PEER_IP=" + peerIP, "PEER_PUBLIC_KEY=" + peerKey, "PEER_HOST_KEY=" + peerHostKey,
	}, "sh", "-eu", "-c", install)
	return err
}

func (runtime *Runtime) peerSSHSmoke(ctx context.Context, source, peerIP string) error {
	_, err := runtime.guest(ctx, source, nil, "runuser", "-u", "dev", "--",
		"ssh", "-n", "-i", "/home/dev/.ssh/id_ed25519",
		"-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=/home/dev/.ssh/known_hosts",
		"-o", "ConnectTimeout=8", "dev@"+peerIP, "--", "sudo", "-n", "true")
	return err
}

func (runtime *Runtime) ensurePeerTrust(ctx context.Context) error {
	cfg := runtime.Config
	if cfg.guestCount() != 2 {
		return nil
	}
	vm1, vm2 := cfg.vm(1), cfg.vm(2)
	ip1, err := runtime.vmIP(ctx, vm1)
	if err != nil {
		return err
	}
	ip2, err := runtime.vmIP(ctx, vm2)
	if err != nil {
		return err
	}
	key1, err := runtime.guestPeerKey(ctx, vm1)
	if err != nil {
		return err
	}
	key2, err := runtime.guestPeerKey(ctx, vm2)
	if err != nil {
		return err
	}
	host1, err := runtime.guestHostKey(ctx, vm1)
	if err != nil {
		return err
	}
	host2, err := runtime.guestHostKey(ctx, vm2)
	if err != nil {
		return err
	}
	if err := runtime.installGuestPeerTrust(ctx, vm1, ip2, key2, host2); err != nil {
		return err
	}
	if err := runtime.installGuestPeerTrust(ctx, vm2, ip1, key1, host1); err != nil {
		return err
	}
	fmt.Fprintln(runtime.Stdout, "  [ .. ] verifying mutual VM SSH trust")
	if err := runtime.peerSSHSmoke(ctx, vm1, ip2); err != nil {
		return err
	}
	if err := runtime.peerSSHSmoke(ctx, vm2, ip1); err != nil {
		return err
	}
	fmt.Fprintln(runtime.Stdout,
		"  [ ok ] both VMs trust each other's synthetic identity and pinned host key")
	return nil
}

func validatePublicKey(label, value string) (string, error) {
	key, err := normalizedPublicKey(value)
	if err != nil || !strings.HasPrefix(key, "ssh-ed25519 ") {
		return "", fmt.Errorf("%s did not expose one valid Ed25519 public key", label)
	}
	return key, nil
}
