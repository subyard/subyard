package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestTeardownSessionGuardAllowsUnfinishedAndUnavailableGuestsProtectsActive(t *testing.T) {
	helper, err := filepath.Abs("../../scripts/lib/teardown-session.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"absent", "unavailable", "uninstalled", "idle", "active", "unsupported", "malformed", "fence-failed", "pause-failed", "probe-unavailable", "paused-active", "paused-cleared", "late-failure", "vanished", "stopped", "unreadable", "project-absent", "late-unreadable", "late-unreadable-exit-zero"} {
		t.Run(state, func(t *testing.T) {
			fixture := newFixture(t, withCommands("scripts/profile-services.sh"))
			root := filepath.Join(fixture.Root, "scripts")
			for _, name := range []string{"lib/ssh-listener.sh", "lib-power.sh", "vscode-remote-maintenance.sh"} {
				content, err := os.ReadFile(filepath.Join("../../scripts", name))
				if err != nil {
					t.Fatal(err)
				}
				fixture.Write(filepath.Join(root, name), string(content))
			}
			fixture.Exec().On(testkit.Match{Tool: "scripts/profile-services.sh", Args: []string{"--pause"}}, testkit.Reply{Script: `
printf '%s\n' "$1" >> "$GUARD_LOG"
[ "$GUARD_STATE" != pause-failed ] || exit 9
case "$GUARD_STATE" in paused-*|late-*|vanished|stopped) printf 'fixture\n' ;; esac
`}).On(testkit.Match{Tool: "scripts/profile-services.sh", Args: []string{"--resume", "fixture"}}, testkit.Reply{Script: `printf '%s\n' "$1" >> "$GUARD_LOG"`})
			log := filepath.Join(root, "events")
			script := `set -euo pipefail
have_incus=1; INCUS_PROJECT=selected; PROJ=(--project selected); SCRIPT_DIR="$1"; DEV_USER=missing-user
die() { printf '%s\n' "$*" >&2; exit 1; }
yard_cmd_hint() { printf 'yard -Y fixture'; }
timeout() { [ "$1" = 5s ] || exit 9; shift; "$@"; }
incus_unread() { die "could not read $1"; }
sleep() { :; }
incus() {
  if [ "$1" = query ]; then
    [ "$GUARD_STATE" != project-absent ] || { printf '["/1.0/projects/default"]\n'; return; }
    return 1
  fi
  [ "$2" = selected ] && [ "$4" = selected ] || exit 9
  if [ "$1" = list ]; then
    case "$GUARD_STATE" in unreadable|project-absent) return 1 ;; esac
    if [[ "$GUARD_STATE" = late-unreadable* ]] && [ -e "$GUARD_LOG.power" ]; then return 1; fi
    if [ ! -e "$GUARD_LOG.power" ] && [ "$GUARD_STATE" != absent ]; then printf 'yard-selected-neighbour,STOPPED\nselected,RUNNING\n'; fi
    if [ -e "$GUARD_LOG.power" ] && [ "$GUARD_STATE" = stopped ]; then printf 'selected,STOPPED\n'; fi
    return 0
  fi
  [ "$GUARD_STATE" != unavailable ] || return 1
  case "$*" in
    *'systemctl show'*)
      case "$GUARD_STATE" in
        unsupported) printf 'unsupported\n' ;;
        malformed) printf 'invalid\n' ;;
        uninstalled) printf 'snapshot:0:0\n' ;;
        fence-failed) printf 'snapshot:1:1\n' ;;
        *) printf 'snapshot:1:0\n' ;;
      esac ;;
    *'systemctl start'*)
      if [ "$GUARD_STATE" = fence-failed ]; then
        case "$*" in *'--env SERVICE=1 --env SOCKET=1'*) ;; *) exit 9 ;; esac
      fi
      printf 'restore\n' >> "$GUARD_LOG"
      ;;
    *'systemctl stop'*) printf 'fence\n' >> "$GUARD_LOG"; [ "$GUARD_STATE" != fence-failed ] ;;
    *'check-ssh'*)
      [ "$GUARD_STATE" != probe-unavailable ] || return 1
      if [ "$GUARD_STATE" = paused-cleared ] && [ -e "$GUARD_LOG.probed" ]; then
        printf 'idle\n'
      else
        case "$GUARD_STATE" in active|paused-*) printf 'active\n' ;; *) printf 'idle\n' ;; esac
      fi
      : > "$GUARD_LOG.probed"
      printf 'probe\n' >> "$GUARD_LOG"
      ;;
  esac
}
. "$2"
teardown_session_guard selected
case "$GUARD_STATE" in
  late-*|vanished|stopped)
    PROJ=(--project replacement); YARD_INSTANCE_NAME=replacement
    [ "$GUARD_STATE" = late-failure ] || : > "$GUARD_LOG.power"
    [ "$GUARD_STATE" != late-unreadable-exit-zero ] || exit 0
    die 'later cleanup failed'
    ;;
esac
printf 'delete\n' >> "$GUARD_LOG"
trap - EXIT
`
			child := exec.Command("bash", "-c", script, "guard", root, helper)
			child.Env = append(os.Environ(), "GUARD_STATE="+state, "GUARD_LOG="+log)
			output, err := child.CombinedOutput()
			blocked := state == "active" || state == "unsupported" || state == "malformed" || state == "fence-failed" || state == "pause-failed" || state == "paused-active" || state == "late-failure" || state == "vanished" || state == "stopped" || state == "unreadable" || state == "late-unreadable"
			// The EXIT trap restores the yard also after a successful last command.
			lateUnread := strings.HasPrefix(state, "late-unreadable")
			if state == "late-unreadable-exit-zero" {
				if err != nil {
					t.Fatalf("state=%s err=%v output=%s", state, err, output)
				}
				blocked = true
			} else if blocked && err == nil || !blocked && err != nil {
				t.Fatalf("state=%s err=%v output=%s", state, err, output)
			}
			expected := []testkit.Call{}
			if state != "absent" && state != "unavailable" && state != "unsupported" && state != "malformed" && state != "fence-failed" && state != "unreadable" && state != "project-absent" {
				expected = append(expected, testkit.Call{Tool: "scripts/profile-services.sh", Args: []string{"--pause"}})
				if state == "paused-active" || state == "late-failure" || lateUnread {
					expected = append(expected, testkit.Call{Tool: "scripts/profile-services.sh", Args: []string{"--resume", "fixture"}})
				}
			}
			fixture.Exec().AssertCalls(expected...)
			content, _ := os.ReadFile(log)
			if strings.Contains(string(content), "delete") == blocked {
				t.Fatalf("wrong deletion decision for %s: %s", state, content)
			}
			if (state == "active" || state == "paused-active") && !strings.Contains(string(output), "yard instance 'selected'") ||
				(state == "active" || state == "paused-active") && !strings.Contains(string(output), "'yard -Y fixture ssh-agent lock'") ||
				(state == "active" || state == "paused-active") && !strings.Contains(string(output), "idle multiplexed connection of a 'yard remote add' controller closes itself within 60 s") {
				t.Fatalf("active refusal does not name the cause and repair: %s", output)
			}
			if (state == "active" || state == "fence-failed" || state == "pause-failed" || state == "paused-active" || state == "late-failure" || lateUnread) && !strings.Contains(string(content), "restore") {
				t.Fatalf("active refusal did not restore SSH: %s", content)
			}
			if !blocked && strings.Contains(string(content), "--resume") {
				t.Fatal("success resumed removed profile service")
			}
			if (state == "vanished" || state == "stopped" || state == "uninstalled") && (strings.Contains(string(content), "restore") || strings.Contains(string(content), "--resume")) {
				t.Fatalf("restored unavailable target or originally inactive listeners: %s", content)
			}
			if (state == "paused-active" || state == "late-failure" || lateUnread) && !strings.Contains(string(content), "--resume") {
				t.Fatalf("failed teardown stranded paused owner service: %s", content)
			}
			if state == "paused-cleared" && strings.Count(string(content), "probe\n") != 2 {
				t.Fatalf("retry did not use the same SSH probe: %s", content)
			}
		})
	}
}

// `incus list NAME` also lists every instance whose name starts with NAME; the
// yard-running check reads exactly its own instance.
func TestIncusCLIYardRunningReadsTheExactInstance(t *testing.T) {
	fixture := newFixture(t, withCommands("incus"))
	bin := fixture.Bin
	fixture.Exec().On(testkit.Match{Tool: "incus", Args: []string{"list", "yard", "--project", "subyard", "-f", "csv", "-c", "ns"}}, testkit.Reply{Script: `
printf 'yard-neighbour,RUNNING\n'
if [ -e "$0.present" ]; then
  IFS= read -r state < "$0.present" || :
  printf 'yard,%s\n' "$state"
fi
`})
	cli := &CLI{env: map[string]string{"PATH": os.Getenv("PATH")}}
	yard := domain.Context{YardInstanceName: "yard", IncusProject: "subyard"}
	for _, state := range []string{"", "STOPPED", "RUNNING"} {
		if state != "" {
			testkit.WriteFile(t, filepath.Join(bin, "incus.present"), []byte(state), 0o600)
		}
		if running := cli.sessions().Running(context.Background(), yard); running != (state == "RUNNING") {
			t.Fatalf("yard %q: running=%v", state, running)
		}
	}
	fixture.Exec().AssertCalls(
		testkit.Call{Tool: "incus", Args: []string{"list", "yard", "--project", "subyard", "-f", "csv", "-c", "ns"}},
		testkit.Call{Tool: "incus", Args: []string{"list", "yard", "--project", "subyard", "-f", "csv", "-c", "ns"}},
		testkit.Call{Tool: "incus", Args: []string{"list", "yard", "--project", "subyard", "-f", "csv", "-c", "ns"}},
	)
}
