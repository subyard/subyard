package migration

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/ports"
)

// retiredGuestPending is the assess exit status while cleanup work remains.
const retiredGuestPending = 10

// Guest calls are bounded so an unresponsive guest cannot hold an update.
const (
	retiredGuestAssessLimit = 2 * time.Minute
	retiredGuestApplyLimit  = 10 * time.Minute
)

// retiredGuestGroups are the closed plan lines a cleanup may report pending.
var retiredGuestGroups = map[string]string{
	"containers":     "remove the %s containers",
	"running":        "stop the running %s containers; the containers and their data stay",
	"networks":       "remove the %s networks",
	"volumes":        "remove the %s volumes",
	"images":         "remove the %s images no container uses",
	"directories":    "remove the %s state directories",
	"units":          "remove the %s systemd units",
	"agent-settings": "remove agent telemetry exporters that point to the removed %s collector",
}

// retiredGuestProgram is the cleanup with the bundled TOML writer loaded as
// tomli_w, so it runs from stdin with the guest's own python3.
func retiredGuestProgram(repositoryRoot, script string) ([]byte, error) {
	program, err := os.ReadFile(filepath.Join(repositoryRoot, "config", script))
	if err != nil {
		return nil, err
	}
	writer, err := os.ReadFile(filepath.Join(repositoryRoot, "internal/adapters/configmaterial/tomli_w.py"))
	if err != nil {
		return nil, err
	}
	bootstrap := fmt.Sprintf("import base64, sys, types\n_writer = types.ModuleType('tomli_w')\nexec(compile(base64.b64decode('%s'), 'tomli_w.py', 'exec'), _writer.__dict__)\nsys.modules['tomli_w'] = _writer\ndel _writer\n", base64.StdEncoding.EncodeToString(writer))
	return append([]byte(bootstrap), program...), nil
}

// The guest reports a recorded setting someone changed as "kept AGENT KEY" and
// an agent directory it would not follow as "refused AGENT". What it keeps for
// the operator to delete is "left container NAME", "left data PATH" or "left service NAME".
var (
	retiredKeptSetting = regexp.MustCompile(`^kept (claude|codex) ([A-Za-z0-9_.-]{1,64})$`)
	retiredRefusedHome = regexp.MustCompile(`^refused (claude|codex)$`)
	retiredLeft        = regexp.MustCompile(`^left (container|data|service) ([A-Za-z0-9/][A-Za-z0-9/._-]{0,127})$`)
	retiredUser        = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

// retiredGuestReport is what a guest cleanup found.
type retiredGuestReport struct {
	Groups  []string // pending groups; after apply, the groups left outside the approved ones
	Kept    []string // "agent key" of recorded settings someone changed
	Refused []string // agents whose settings sit behind a symbolic link
	// Left is what the cleanup keeps for the operator, by kind.
	Left map[string][]string
}

// runRetiredGuestCleanup runs one removed component's declared guest cleanup as
// guest root: "assess" reports the pending groups; "apply" removes only the
// approved groups and reports the groups left outside them.
func runRetiredGuestCleanup(ctx context.Context, executor ports.InstanceExecutor, repositoryRoot, script, project, instance, user, action string, approved ...string) (retiredGuestReport, error) {
	var report retiredGuestReport
	if executor == nil {
		return report, errors.New("Incus executor is required")
	}
	if !retiredUser.MatchString(user) {
		return report, fmt.Errorf("invalid yard user %q", user)
	}
	command := []string{"python3", "-", action, user}
	if action == "apply" {
		for _, group := range approved {
			if _, known := retiredGuestGroups[group]; !known {
				return report, fmt.Errorf("unknown guest cleanup group %q", group)
			}
		}
		command = append(command, strings.Join(approved, ","))
	}
	program, err := retiredGuestProgram(repositoryRoot, script)
	if err != nil {
		return report, err
	}
	limit := retiredGuestAssessLimit
	if action == "apply" {
		limit = retiredGuestApplyLimit
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	result, err := executor.Exec(ctx, project, instance, ports.InstanceExecRequest{Command: command, Stdin: program})
	var exit *ports.GuestExitError
	guestExit := err == nil || errors.As(err, &exit) && exit.Code == result.ExitCode && ctx.Err() == nil
	pending := action == "assess" && result.ExitCode == retiredGuestPending
	if guestExit && (result.ExitCode == 0 || pending) {
		for _, line := range strings.Split(string(result.Stdout), "\n") {
			if _, known := retiredGuestGroups[line]; known && (pending || action == "apply") && !slices.Contains(report.Groups, line) {
				report.Groups = append(report.Groups, line)
			}
			if match := retiredKeptSetting.FindStringSubmatch(line); match != nil && !slices.Contains(report.Kept, match[1]+" "+match[2]) {
				report.Kept = append(report.Kept, match[1]+" "+match[2])
			}
			if match := retiredRefusedHome.FindStringSubmatch(line); match != nil && !slices.Contains(report.Refused, match[1]) {
				report.Refused = append(report.Refused, match[1])
			}
			if match := retiredLeft.FindStringSubmatch(line); match != nil && !slices.Contains(report.Left[match[1]], match[2]) {
				if report.Left == nil {
					report.Left = map[string][]string{}
				}
				report.Left[match[1]] = append(report.Left[match[1]], match[2])
			}
		}
		if pending && len(report.Groups) == 0 {
			return retiredGuestReport{}, errors.New("guest cleanup reported pending work without a known group")
		}
		return report, nil
	}
	detail := strings.TrimSpace(string(bytes.ToValidUTF8(result.Stderr, nil)))
	if len(detail) > 300 {
		detail = strings.ToValidUTF8(detail[:300], "") + "..."
	}
	return retiredGuestReport{}, errors.Join(fmt.Errorf("%s %s: exit %d: %s", filepath.Base(script), action, result.ExitCode, detail), err)
}
