package testvmsruntime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// A VM created from an image keeps volatile.vm.needs_reset for its whole first boot, so Incus
// serves a reset of that guest by quitting QEMU and starting the VM again from its stop hook.
// The guest's running commands die with the agent's vsock connection (exit 255), and the
// restart can itself end with the VM STOPPED. QEMU reports a triple fault and a requested
// reboot alike as guest-reset, so the step's evidence is kept before anything is restarted.
// Builder steps are idempotent: after a reset each one runs once more on a restarted VM.
const (
	guestResetReruns    = 1
	guestResetEventWait = 10 * time.Second
	guestResetEventPoll = 250 * time.Millisecond
	guestResetProbe     = 10 * time.Second
	guestResetRepair    = 10 * time.Minute
	guestResetSummary   = 1 << 10
	// Each section keeps its newest 16 KiB: two resets' seven sections stay far below the
	// incident size limit next to the other evidence.
	guestResetSection  = 16 << 10
	builderConsolePoll = 2 * time.Second
)

// guestResetEvidence is the native evidence of one guest reset, read before any restart.
// Its text only points at the incident sections that store the evidence.
type guestResetEvidence struct {
	vm, step string
	reset    int
	sections map[string]string
}

func (evidence *guestResetEvidence) prefix() string {
	return fmt.Sprintf("guest_reset_%d_", evidence.reset)
}

func (evidence *guestResetEvidence) Error() string {
	return fmt.Sprintf("%s was reset by its guest during %s: evidence in incident sections %s*",
		evidence.vm, evidence.step, evidence.prefix())
}

// tailText keeps the newest maximum bytes of value, starting at a whole character.
func tailText(value string, maximum int) string {
	if len(value) <= maximum {
		return value
	}
	start := len(value) - maximum
	for start < len(value) && !utf8.RuneStart(value[start]) {
		start++
	}
	return consoleTailOmitted + value[start:]
}

// summary keeps the newest part of each section within a broker event's error budget.
func (evidence *guestResetEvidence) summary() string {
	var text strings.Builder
	text.WriteString(evidence.Error())
	for _, name := range slices.Sorted(maps.Keys(evidence.sections)) {
		text.WriteString("\n== " + name + "\n" + tailText(evidence.sections[name], guestResetSummary))
	}
	return redactBrokerText(text.String(), 8<<10)
}

// guestResetSections collects the sections of every guest reset joined into err.
func guestResetSections(err error) map[string]string {
	sections := map[string]string{}
	var visit func(error)
	visit = func(err error) {
		switch value := err.(type) {
		case nil:
			return
		case *guestResetEvidence:
			for name, section := range value.sections {
				sections[name] = tailText(sanitizeBrokerText(section), guestResetSection)
			}
		case interface{ Unwrap() []error }:
			for _, inner := range value.Unwrap() {
				visit(inner)
			}
		case interface{ Unwrap() error }:
			visit(value.Unwrap())
		}
	}
	visit(err)
	return sections
}

// guestResetGuard runs the builder's idempotent steps with at most one recovery rerun per step.
type guestResetGuard struct {
	runtime *Runtime
	vm      string
	events  *vmEventLog
	console *consoleWatch
	resets  int
	// record stores the evidence of a reset the guard recovered from.
	record          func(*guestResetEvidence) error
	recordReconnect func(error) error
}

// Boot tracking also enables same-boot recovery; those operations must reserve
// exit 255 for Incus by using guestWithExecStatus.
func (guard *guestResetGuard) run(ctx context.Context, step string, trackBoot bool, operation func() error) error {
	var earlier []error
	for rerun := 0; ; rerun++ {
		before := guard.events.guestResetCount()
		var bootID string
		if trackBoot {
			bootID = guard.bootID(ctx)
		}
		err := operation()
		if err == nil {
			return nil
		}
		failed := append([]error{err}, earlier...)
		if !incusExecDisconnected(err) {
			return errors.Join(failed...)
		}
		reset := guard.waitGuestReset(ctx, before)
		var currentBootID string
		if !reset && bootID != "" && ctx.Err() == nil {
			currentBootID = guard.bootID(ctx)
			reset = guard.events.guestResetCount() != before || (currentBootID != "" && currentBootID != bootID)
		}
		if !reset {
			if currentBootID == "" || ctx.Err() != nil || rerun >= guestResetReruns {
				return errors.Join(failed...)
			}
			evidence := fmt.Errorf("%s Incus agent answered on the same boot (%s) after %s failed (%s)",
				guard.vm, bootID, step, readinessProbeMetadata(err))
			if err := guard.recordReconnect(evidence); err != nil {
				return errors.Join(append(failed, evidence, fmt.Errorf("record Incus agent reconnect: %w", err))...)
			}
			fmt.Fprintf(guard.runtime.Stdout, "  [warn] %s; running the step again\n", evidence)
			earlier = append(earlier, evidence)
			continue
		}
		guard.resets++
		evidence := guard.capture(ctx, step)
		if currentBootID != "" && currentBootID != bootID {
			evidence.sections[evidence.prefix()+"boot_id"] = bootID + " -> " + currentBootID
		}
		failed = append(failed, evidence)
		if rerun >= guestResetReruns {
			return errors.Join(failed...)
		}
		fmt.Fprintf(guard.runtime.Stdout,
			"  [warn] %s was reset by its guest during %s; restarting it and running the step again\n", guard.vm, step)
		if err := guard.recover(ctx, evidence); err != nil {
			return errors.Join(append(failed, err)...)
		}
		if err := guard.record(evidence); err != nil {
			return errors.Join(append(failed, fmt.Errorf("record guest reset of %s: %w", guard.vm, err))...)
		}
		earlier = append(earlier, evidence)
	}
}

func incusExecDisconnected(err error) bool {
	var native *CommandError
	return errors.As(err, &native) && native.ExitCode == 255
}

// The vsock failure can reach the exec before Incus's reset record reaches the event stream.
func (guard *guestResetGuard) waitGuestReset(ctx context.Context, before int) bool {
	if !guard.events.streaming() {
		return false
	}
	rt := guard.runtime
	deadline := rt.Now().Add(guestResetEventWait)
	for guard.events.guestResetCount() == before {
		if ctx.Err() != nil || !rt.Now().Before(deadline) || rt.Sleep(ctx, guestResetEventPoll) != nil {
			return false
		}
	}
	return true
}

var guestBootID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func (guard *guestResetGuard) bootID(ctx context.Context) string {
	probeCtx, cancel := context.WithTimeout(ctx, guestResetProbe)
	defer cancel()
	output, err := guard.runtime.guest(probeCtx, guard.vm, nil, "cat", "/proc/sys/kernel/random/boot_id")
	id := strings.TrimSpace(output)
	if err != nil || probeCtx.Err() != nil || !guestBootID.MatchString(id) {
		return ""
	}
	return id
}

// capture reads the VM's native state, QMP and QEMU logs and console before any restart.
func (guard *guestResetGuard) capture(ctx context.Context, step string) *guestResetEvidence {
	rt, vm := guard.runtime, guard.vm
	project := rt.Config.Project
	evidence := &guestResetEvidence{vm: vm, step: step, reset: guard.resets, sections: map[string]string{}}
	prefix := evidence.prefix()
	native := func(value string, err error) string {
		switch {
		case err != nil:
			return "unavailable: " + readinessProbeMetadata(err)
		case strings.TrimSpace(value) == "":
			return "empty native response (no measurement)"
		}
		return value
	}
	readCtx := context.WithoutCancel(ctx)
	stateCtx, cancel := context.WithTimeout(readCtx, time.Second)
	state := native(instanceColumn(stateCtx, rt.incus, project, vm, "s"))
	cancel()
	evidence.sections[prefix+"state"] = state
	// Incus rotates these logs when it starts the VM again, so they cover the reset boot only
	// while its restart has not begun. A section of its own times the read: a tail cut keeps it.
	evidence.sections[prefix+"log_read"] = fmt.Sprintf(
		"QMP and QEMU logs read %s with the VM %s; Incus starts new logs when it starts the VM again",
		rt.Now().UTC().Format(time.RFC3339Nano), strings.TrimSpace(state))
	logPath := "/1.0/instances/" + url.PathEscape(vm) + "/logs/"
	query := "?project=" + url.QueryEscape(project)
	evidence.sections[prefix+"qmp_log"] = native(rt.readBootLog(readCtx, "query", logPath+"qemu.qmp.log"+query))
	evidence.sections[prefix+"qemu_log"] = native(rt.readBootLog(readCtx, "query", logPath+"qemu.log"+query))
	console, err := rt.readBootLog(readCtx, "console", vm, "--show-log", "--project", project)
	evidence.sections[prefix+"console_log"] = native(console, err)
	// Incus rotates the console log when it starts the VM again; the watch keeps the last read.
	if watched := guard.console.peek(); watched != "" && watched != console {
		evidence.sections[prefix+"console_watch"] = watched
	}
	return evidence
}

// recover waits for the VM that Incus restarts after a guest reset, starts it when Incus left
// it STOPPED, repairs interrupted package configuration and reads the reset boot's kernel log.
func (guard *guestResetGuard) recover(ctx context.Context, evidence *guestResetEvidence) error {
	rt, vm := guard.runtime, guard.vm
	prefix := evidence.prefix()
	guard.console.pause()
	defer guard.console.resume()
	err := rt.waitAgentReachable(ctx, vm, "waiting for "+vm+" Incus agent after its guest reset", nil, false)
	var stopped *readinessFailure
	switch {
	case err == nil:
		evidence.sections[prefix+"restart"] = "Incus restarted the VM"
	case errors.As(err, &stopped) && stopped.stoppedDuringBoot():
		evidence.sections[prefix+"restart"] = "Incus left the VM STOPPED; started it again"
		if err := rt.startVM(ctx, vm); err != nil {
			return err
		}
	default:
		return err
	}
	if err := rt.waitAgent(ctx, vm, nil, false); err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, guestResetProbe)
	journal, err := rt.guest(probeCtx, vm, nil, "journalctl", "-k", "-b", "-1", "-n", "200", "--no-pager")
	cancel()
	if err != nil {
		evidence.sections[prefix+"previous_boot_kernel"] = "unavailable: " + readinessProbeMetadata(err)
	} else {
		evidence.sections[prefix+"previous_boot_kernel"] = redactBrokerLogTail(journal)
	}
	if _, err := rt.guest(ctx, vm, []string{"DEBIAN_FRONTEND=noninteractive"},
		"timeout", "--kill-after=10", fmt.Sprintf("%.0f", guestResetRepair.Seconds()),
		"sh", "-eu", "-c", guestRepairPackages); err != nil {
		return fmt.Errorf("repair interrupted package configuration in %s: %w", vm, err)
	}
	return nil
}
