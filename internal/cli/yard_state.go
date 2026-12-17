package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/statusruntime"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/uninstall"
	"github.com/Subyard/Subyard/internal/yardstate"
	"golang.org/x/sys/unix"
)

// yardStateRefreshCommand is the hidden detached refresh worker.
const yardStateRefreshCommand = "_yard-state-refresh"

const (
	// yardStateProbeLimit bounds the probes of one yard in the worker.
	yardStateProbeLimit = 60 * time.Second
	// yardStateWriteWait bounds the worker's wait for the owner write admission.
	yardStateWriteWait = 2 * time.Second
	// yardStateChangeWait is how often a detached worker waiting to record a
	// change checks that the installation it waits for remains.
	yardStateChangeWait = time.Minute
	yardStatePasses     = 3
	// yardStateHostChange names the host's counter to the worker.
	yardStateHostChange = "host"
)

// yardStateStore is the owner's yard state store; there is none without an
// absolute data home.
func (cli *CLI) yardStateStore() (yardstate.Store, bool) {
	home := cli.hostDataHome()
	if home == "" || cli.coldNative {
		return yardstate.Store{}, false
	}
	return yardstate.Store{Root: filepath.Join(home, yardstate.Directory)}, true
}

func (cli *CLI) yardStateNow() time.Time {
	if cli.options.Clock != nil {
		return cli.options.Clock.Now()
	}
	return time.Now()
}

// yardStateInputs reads the facts a snapshot of a local yard is observed
// against. It reads them before any probe, so a change during the probes
// leaves the snapshot outdated.
func (cli *CLI) yardStateInputs(ctx context.Context, store yardstate.Store, id string, yard domain.Context) (yardstate.Inputs, bool) {
	incusPort, _ := cli.statusPorts()
	instance, err := incusPort.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return yardstate.Inputs{}, false
	}
	return yardStateInstanceInputs(store, id, instance), true
}

func yardStateInstanceInputs(store yardstate.Store, id string, instance ports.InstanceInfo) yardstate.Inputs {
	return yardstate.Inputs{
		Engine: Version, Boot: yardstate.BootID(), Change: store.Change(id),
		Instance: instance.Config["volatile.uuid"], Running: strings.EqualFold(instance.Status, "running"),
	}
}

// servedYardReadiness is a local yard's condensed check for a controller's
// inventory; nil for a yard without a stable ID or a store.
func (cli *CLI) servedYardReadiness(yard domain.Context, instance ports.InstanceInfo) *domain.OwnerYardReadiness {
	store, ok := cli.yardStateStore()
	id := localYardID(yard)
	if !ok || id == "" {
		return nil
	}
	snapshot := store.Read(id)
	freshness := yardstate.Assess(snapshot, yardStateInstanceInputs(store, id, instance), cli.yardStateNow())
	if freshness != yardstate.Current {
		// The worker's lock coalesces requests from concurrent RPC reads.
		cli.requestYardStateRefresh(store, "")
	}
	readiness := yardstate.Summary(snapshot, freshness)
	return &readiness
}

// writeYardState writes a snapshot observed from observedAt under the store's
// write admission, waiting at most wait for an owner mutation. A skipped write
// leaves the previous snapshot, which is not current, to the next refresh. A
// snapshot settles when it repeats a settled one, or one observed at least
// SettleAge before under the same inputs.
func (cli *CLI) writeYardState(ctx context.Context, wait time.Duration, store yardstate.Store, id string, inputs yardstate.Inputs, observedAt time.Time, records []yardstate.Record) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
	defer cancel()
	release, admitted, err := cli.yardStateWriteAdmission(store)(ctx)
	if err != nil || !admitted {
		return false
	}
	defer release()
	previous := store.Read(id)
	// A newer observation under the same inputs stays, unless it is from the
	// future, as after a clock step back; Assess treats that one as stale.
	if previous != nil && previous.Inputs == inputs && previous.ObservedAt.After(observedAt) &&
		!previous.ObservedAt.After(cli.yardStateNow().Add(time.Minute)) {
		return true
	}
	settled := previous != nil && previous.Inputs == inputs && yardstate.SameRecords(previous.Records, records) &&
		(previous.Settled || observedAt.Sub(previous.ObservedAt) >= yardstate.SettleAge)
	return store.Write(id, yardstate.Snapshot{Schema: yardstate.Schema, Inputs: inputs, ObservedAt: observedAt.UTC(), Settled: settled, Records: records}) == nil
}

// observeYardState serves a detailed status read from the yard's current
// snapshot, or probes live and writes the records through. From a current
// snapshot, each running resource renders its recorded readiness; one without
// a record probes live, and that, or a live security verdict that disagrees
// with the record, requests a refresh. The returned func runs after the read
// and reports when the reused records were observed: zero when none was.
// A yard without a stable ID keeps no snapshot.
func (cli *CLI) observeYardState(ctx context.Context, yard domain.Context, facts ports.StatusFactsReader, refresh bool) (ports.StatusFactsReader, func() time.Time) {
	runtime, ok := facts.(statusruntime.Runtime)
	store, stored := cli.yardStateStore()
	id := localYardID(yard)
	if !ok || !stored || id == "" || yard.AccessKind != domain.AccessLocal {
		return facts, func() time.Time { return time.Time{} }
	}
	inputs, ok := cli.yardStateInputs(ctx, store, id, yard)
	if !ok {
		return facts, func() time.Time { return time.Time{} }
	}
	observedAt := cli.yardStateNow()
	if snapshot := store.Read(id); !refresh && yardstate.Assess(snapshot, inputs, observedAt) == yardstate.Current &&
		observedAt.Sub(snapshot.ObservedAt) < yardstate.DetailReuseAge {
		// An unknown record still probes live: the probe may answer now.
		previous, rendered := map[string]yardstate.Record{}, map[string]yardstate.Record{}
		for _, record := range snapshot.Records {
			previous[record.Source] = record
			if record.State != yardstate.StateUnknown {
				rendered[record.Source] = record
			}
		}
		reused, missed := false, false
		runtime.Recorded = func(source string) (yardstate.Record, bool) {
			record, ok := rendered[source]
			reused = reused || ok
			return record, ok
		}
		runtime.Observe = func(record yardstate.Record) {
			recorded, ok := previous[record.Source]
			missed = missed || !ok || !yardstate.SameRecords([]yardstate.Record{recorded}, []yardstate.Record{record})
		}
		return runtime, func() time.Time {
			if missed {
				cli.requestYardStateRefresh(store, "")
			}
			if !reused {
				return time.Time{}
			}
			return snapshot.ObservedAt
		}
	}
	var records []yardstate.Record
	runtime.Observe = func(record yardstate.Record) { records = append(records, record) }
	return runtime, func() time.Time {
		// Status never waits for an owner mutation to record what it showed.
		if ctx.Err() == nil {
			cli.writeYardState(ctx, 10*time.Millisecond, store, id, inputs, observedAt, records)
		}
		return time.Time{}
	}
}

// yardStateStoreExists reports a store with snapshots a change could
// outdate. A change never creates the store, so a declined or failed command
// leaves the data home as it was; the first read does.
func yardStateStoreExists(store yardstate.Store) bool {
	_, err := os.Lstat(store.Root)
	return err == nil
}

// requestYardStateRefresh starts the detached refresh worker unless one
// already runs, and never waits for it. A worker given a change to record
// always starts: it waits out an owner mutation, records the change, then
// refreshes unless another worker runs.
func (cli *CLI) requestYardStateRefresh(store yardstate.Store, change string) bool {
	if _, err := os.Lstat(filepath.Dir(store.Root)); err != nil {
		return false
	}
	if cli.yardStateRefresh != nil {
		return cli.yardStateRefresh(change)
	}
	if change == "" && store.Refreshing() {
		return true
	}
	if !filepath.IsAbs(cli.options.YardStateWorker) {
		return false
	}
	arguments := []string{yardStateRefreshCommand}
	if change != "" {
		arguments = append(arguments, "--changed", change)
	}
	worker := exec.Command(cli.options.YardStateWorker, arguments...)
	worker.Env = environmentList(cli.baseEnv, nil)
	worker.Dir = "/"
	worker.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if worker.Start() != nil {
		return false
	}
	// The worker leads its own process group: lower the priority of all of it.
	_ = unix.Setpriority(unix.PRIO_PGRP, worker.Process.Pid, 10)
	go func() { _ = worker.Wait() }()
	return true
}

// runYardStateRefresh is the detached refresh worker. It observes every local
// yard whose snapshot is not current and writes it, repeating while a change
// arrives during a pass. One worker runs per host, and it yields to an owner mutation in progress, whose own change starts the next.
func (cli *CLI) runYardStateRefresh(ctx context.Context, change string) int {
	store, ok := cli.yardStateStore()
	if !ok {
		return 0
	}
	if change == yardStateHostChange {
		change = "" // the host's counter
	} else if change == "" {
		change = "-" // no change to record
	}
	if change != "-" && !cli.recordDeferredYardStateChange(ctx, store, change) {
		return 0
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	release, admitted, err := cli.yardStateWriteAdmission(store)(probe)
	cancel()
	if err != nil || !admitted {
		return 0
	}
	unlock, locked := func() {}, false
	if safefs.EnsureDir(store.Root, safefs.DirOptions{Mode: 0o700}) == nil {
		unlock, locked = store.LockRefresh()
	}
	release()
	if !locked {
		return 0
	}
	defer unlock()
	for pass := 0; pass < yardStatePasses && cli.refreshYardStates(ctx, store); pass++ {
	}
	cli.scheduleYardStateRefresh(ctx, store)
	return 0
}

// yardStateLauncher is the installation's stable launcher when this engine
// runs as an installed release: the timer follows the current release, so a
// rollback to a release without the refresh ends the chain. A development or
// test engine arms no timer.
func (cli *CLI) yardStateLauncher() (string, bool) {
	releases := filepath.Dir(filepath.Clean(cli.options.RepositoryRoot))
	if !filepath.IsAbs(cli.options.YardStateWorker) || filepath.Base(releases) != "releases" {
		return "", false
	}
	launcher := filepath.Join(filepath.Dir(releases), "current", "bin", "yard")
	info, err := os.Stat(launcher)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", false
	}
	return launcher, true
}

// yardStateTimerEnvironment is what the next run needs to find this
// installation; nothing else of the command's environment enters the unit.
var yardStateTimerEnvironment = []string{"HOME", "PATH", "XDG_CONFIG_HOME", "SUBYARD_HOME", "SUBYARD_CONFIG_HOME", "SUBYARD_OPERATOR_HOME"}

// yardStateUnitVariable names the transient unit a timer run started in.
const yardStateUnitVariable = "SUBYARD_YARD_STATE_UNIT"

// scheduleYardStateRefresh arms the next refresh RefreshPeriod from now with
// a transient user timer, so a host where no yard command runs still gets
// checked. Two fixed unit names per installation alternate: a run started by
// one arms the other, and arming one stops the other's timer, so at most one
// is pending. No unit file is written; without a user manager, or on any
// error, nothing is armed and readers' refresh requests remain.
func (cli *CLI) scheduleYardStateRefresh(ctx context.Context, store yardstate.Store) {
	launcher, ok := cli.yardStateLauncher()
	if !ok {
		return
	}
	run := cli.yardStateSystemdRunner()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	own := cli.env[yardStateUnitVariable]
	slots := yardStateTimerSlots(store)
	for index, unit := range slots {
		if unit == own {
			continue
		}
		_ = run(ctx, "systemctl", "--user", "stop", unit+".timer")
		arguments := []string{"systemd-run", "--user", "--quiet", "--collect", "--unit=" + unit,
			"--on-active=" + strconv.Itoa(int(yardstate.RefreshPeriod.Seconds())), "--nice=10",
			"--setenv=" + yardStateUnitVariable + "=" + unit}
		for _, name := range yardStateTimerEnvironment {
			if value := cli.env[name]; value != "" {
				arguments = append(arguments, "--setenv="+name+"="+value)
			}
		}
		if run(ctx, append(arguments, launcher, yardStateRefreshCommand)...) == nil {
			if other := slots[1-index]; other != own {
				_ = run(ctx, "systemctl", "--user", "stop", other+".timer")
			}
			return
		}
	}
}

// yardStateTimerSlots names the installation's two alternating timer units.
func yardStateTimerSlots(store yardstate.Store) []string {
	digest := sha256.Sum256([]byte(store.Root))
	base := "subyard-yard-state-" + hex.EncodeToString(digest[:4])
	return []string{base + "-a", base + "-b"}
}

func (cli *CLI) yardStateSystemdRunner() func(context.Context, ...string) error {
	if cli.yardStateSystemd != nil {
		return cli.yardStateSystemd
	}
	return func(ctx context.Context, arguments ...string) error {
		command := exec.CommandContext(ctx, arguments[0], arguments[1:]...)
		var stderr strings.Builder
		command.Env, command.Dir, command.Stderr = environmentList(cli.baseEnv, nil), "/", &stderr
		err := command.Run()
		if errors.Is(err, exec.ErrNotFound) || err != nil && strings.Contains(stderr.String(), "Failed to connect to") {
			return errUserManagerUnreachable
		}
		return err
	}
}

// errUserManagerUnreachable: there is no systemctl, or it could not connect
// to the user manager.
var errUserManagerUnreachable = errors.New("user manager unreachable")

// retireYardStateRefresh ends the refresh chain of the installation whose
// data home a full uninstall removes. It waits for a running refresh worker
// and holds its lock, so no worker starts a pass or arms a timer until
// finish. finish, called once the data home is gone, releases the lock and
// stops both timer slots; a later worker finds no store or launcher and arms
// nothing. It warns of every slot it could not stop. Without a reachable user
// manager nothing was armed from this environment, and nothing is stopped.
func (cli *CLI) retireYardStateRefresh(ctx context.Context, dataHome string) (finish func(io.Writer), err error) {
	store := yardstate.Store{Root: filepath.Join(dataHome, yardstate.Directory)}
	release, err := store.AwaitRefresh(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		release = func() {} // a worker cannot hold a lock that does not open
	}
	return func(diagnostics io.Writer) {
		release()
		run := cli.yardStateSystemdRunner()
		for _, unit := range yardStateTimerSlots(store) {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			stopErr := run(stopCtx, "systemctl", "--user", "stop", unit+".timer")
			cancel()
			var exit *exec.ExitError
			// Without a reachable user manager nothing was armed from this
			// environment; systemctl exits 5 for a unit that is not loaded.
			if errors.Is(stopErr, errUserManagerUnreachable) {
				return
			}
			if stopErr != nil && !(errors.As(stopErr, &exit) && exit.ExitCode() == 5) {
				fmt.Fprintf(diagnostics, "Warning: could not stop the yard state refresh timer %s.timer: %v; it runs once at most, finds no installation, and is gone after a reboot.\n", unit, stopErr)
			}
		}
	}, nil
}

// recordDeferredYardStateChange waits out owner mutations as long as the
// installation it started in stays, then records the change. Workers for one
// target coalesce on the target's counter: one that finds another waiting
// leaves the change to it, which records after the barrier frees, so after
// this change too. The waiter gives up its lock before it records, and the
// record replaces the counter, so a later change starts a new waiter.
func (cli *CLI) recordDeferredYardStateChange(ctx context.Context, store yardstate.Store, target string) bool {
	home := filepath.Dir(store.Root)
	epoch, err := uninstall.ReadOwnerEpoch(home)
	if err != nil {
		return false
	}
	unlockTarget, ok := store.LockChange(target)
	if !ok {
		return false
	}
	admit := cli.yardStateWriteAdmission(store)
	for {
		waitCtx, cancel := context.WithTimeout(ctx, yardStateChangeWait)
		release, admitted, err := admit(waitCtx)
		cancel()
		if err == nil && admitted {
			unlockTarget()
			_ = store.Bump(target)
			release()
			return true
		}
		// A refusal, or a new installation epoch, ends the wait: that
		// installation has no snapshot this change could outdate.
		current, epochErr := uninstall.ReadOwnerEpoch(home)
		if err == nil || ctx.Err() != nil || epochErr != nil || current != epoch {
			unlockTarget()
			return false
		}
	}
}

// refreshYardStates runs one pass over the local yards and prunes the
// snapshots of removed yards. It reports whether it probed any yard.
func (cli *CLI) refreshYardStates(ctx context.Context, store yardstate.Store) bool {
	base, err := cli.loadContext("default")
	if err != nil {
		return false
	}
	names, err := config.YardNames(base.Context.Paths.ConfigHome)
	if err != nil {
		return false
	}
	probed := false
	for _, name := range names {
		loaded, err := cli.loadInventoryLoaded(name, base)
		id := localYardID(loaded.Context)
		if err != nil || loaded.Context.AccessKind != domain.AccessLocal || id == "" {
			continue
		}
		observedAt := cli.yardStateNow()
		inputs, ok := cli.yardStateInputs(ctx, store, id, loaded.Context)
		if !ok || yardstate.Assess(store.Read(id), inputs, cli.yardStateNow()) == yardstate.Current {
			continue
		}
		runtime, ok := cli.statusFacts(loaded, "").(statusruntime.Runtime)
		if !ok {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, yardStateProbeLimit)
		records := runtime.ReadStateRecords(probeCtx, inputs.Running)
		cancel()
		if ctx.Err() != nil {
			return false
		}
		probed = cli.writeYardState(ctx, yardStateWriteWait, store, id, inputs, observedAt, records) || probed
	}
	// Only a yard whose identity record is gone is pruned; an unreadable
	// record keeps every snapshot.
	ids, err := config.LocalYardIDs(base.Context.Paths.ConfigHome)
	if err != nil {
		return probed
	}
	keep := map[string]bool{}
	for _, id := range ids {
		keep[id] = true
	}
	admission, cancel := context.WithTimeout(ctx, yardStateWriteWait)
	defer cancel()
	if release, admitted, err := cli.yardStateWriteAdmission(store)(admission); err == nil && admitted {
		_ = store.Prune(keep)
		release()
	}
	return probed
}

// yardStateDispatch is what the after-dispatch hook knows of an invocation.
type yardStateDispatch struct {
	readOnly bool
	// host marks a change of shared owner state, which outdates every yard.
	host bool
	yard *domain.Context
}

// yardStateChangeTarget is the counter a change bumps: the local yard's ID, or
// the host's ("") for a shared owner change or a yard without an ID. Init of
// a new yard has no ID yet when its target is taken, so it bumps the host's
// counter on purpose: that outdates every snapshot, which is always safe.
func yardStateChangeTarget(yard domain.Context, host bool) string {
	if host || yard.AccessKind != domain.AccessLocal || yard.Paths.ConfigHome == "" {
		return ""
	}
	return localYardID(yard)
}

// bumpYardStateHeld records a change while the caller holds the owner
// barrier, before the mutation releases it.
func (cli *CLI) bumpYardStateHeld(target string) {
	if store, ok := cli.yardStateStore(); ok && store.Bump(target) == nil {
		atomic.StoreInt32(&cli.yardStateBumped, 1)
	}
}

// recordYardStateChange records a change after the mutation released the
// owner barrier: at once when no other owner mutation holds it, otherwise
// through a detached worker that waits it out. It never waits.
func (cli *CLI) recordYardStateChange(ctx context.Context, store yardstate.Store, target string, admit func(context.Context) (func(), bool, error)) {
	if !yardStateStoreExists(store) {
		return
	}
	tryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Millisecond)
	release, admitted, err := admit(tryCtx)
	cancel()
	if err != nil || !admitted {
		if target == "" {
			target = yardStateHostChange
		}
		cli.requestYardStateRefresh(store, target)
		return
	}
	_ = store.Bump(target)
	release()
	cli.requestYardStateRefresh(store, "")
}

// afterDispatchYardState runs after every invocation. A mutating one whose
// execution did not record its change under the owner barrier records it now.
// Any invocation whose yard has no current snapshot, judged from files alone,
// starts the detached refresh. It never waits for the refresh.
func (cli *CLI) afterDispatchYardState(ctx context.Context) {
	dispatch := cli.yardStateDispatch
	store, ok := cli.yardStateStore()
	if dispatch == nil || !ok || cli.releaseTransitionChild || cli.yardStateRequested {
		return
	}
	yard := domain.Context{}
	if dispatch.yard != nil {
		// The owner of a remote yard keeps its own snapshots.
		if dispatch.yard.AccessKind == domain.AccessRemote {
			return
		}
		yard = *dispatch.yard
	}
	if !dispatch.readOnly {
		if atomic.LoadInt32(&cli.yardStateBumped) != 0 {
			if yardStateStoreExists(store) {
				cli.requestYardStateRefresh(store, "")
			}
		} else {
			cli.recordYardStateChange(ctx, store, yardStateChangeTarget(yard, dispatch.host), cli.yardStateWriteAdmission(store))
		}
		return
	}
	id := yardStateChangeTarget(yard, false)
	if id == "" {
		return
	}
	snapshot := store.Read(id)
	inputs := yardstate.Inputs{Engine: Version, Boot: yardstate.BootID(), Change: store.Change(id)}
	if snapshot != nil {
		// The instance is the worker's to read; a command does not wait for Incus.
		inputs.Instance, inputs.Running = snapshot.Inputs.Instance, snapshot.Inputs.Running
	}
	if yardstate.Assess(snapshot, inputs, cli.yardStateNow()) != yardstate.Current {
		cli.requestYardStateRefresh(store, "")
	}
}

// printYardStateSummary prints a local yard's summary row: drift, a security
// failure, or data that is stale or pending. A clean current yard prints
// nothing, and unknown probes belong to detailed status. The first yard that
// needs it starts the refresh.
func (cli *CLI) printYardStateSummary(ctx context.Context, yard domain.Context) {
	store, ok := cli.yardStateStore()
	id := localYardID(yard)
	if !ok || id == "" {
		return
	}
	inputs, ok := cli.yardStateInputs(ctx, store, id, yard)
	if !ok {
		return
	}
	readiness := cli.yardStateReadiness(store, id, inputs)
	refresh := "refresh unavailable"
	if cli.yardStateRequested {
		refresh = "refresh started"
	}
	cli.printYardReadinessRow(readiness, refresh, cli.options.Program+" -Y "+yard.YardName+" status")
}

// yardStateReadiness condenses a local yard's snapshot under the current
// inputs, and requests the refresh once per invocation when it is not current.
func (cli *CLI) yardStateReadiness(store yardstate.Store, id string, inputs yardstate.Inputs) domain.OwnerYardReadiness {
	snapshot := store.Read(id)
	freshness := yardstate.Assess(snapshot, inputs, cli.yardStateNow())
	if freshness != yardstate.Current && !cli.yardStateRequested {
		cli.yardStateRequested = cli.requestYardStateRefresh(store, "")
	}
	return yardstate.Summary(snapshot, freshness)
}

// printYardReadinessRow prints a yard's summary row from its condensed check:
// only drift, a security failure, or stale or pending data print.
func (cli *CLI) printYardReadinessRow(readiness domain.OwnerYardReadiness, refresh, details string) {
	if readiness.Freshness == domain.ReadinessAbsent || readiness.ObservedAt == nil {
		fmt.Fprintf(cli.options.Stdout, "  checks   pending  (%s)\n", refresh)
		return
	}
	label := "checks"
	if readiness.Findings != 0 || readiness.SecurityFail {
		label = "drift"
	}
	if readiness.Freshness == domain.ReadinessOutdated {
		fmt.Fprintf(cli.options.Stdout, "  %-8s recheck pending after a change  (%s)\n", label, refresh)
		return
	}
	if label == "checks" && readiness.Freshness == domain.ReadinessCurrent {
		return
	}
	var summary []string
	if readiness.Findings == 1 {
		summary = append(summary, "1 finding")
	} else if readiness.Findings > 1 {
		summary = append(summary, fmt.Sprintf("%d findings", readiness.Findings))
	}
	if readiness.SecurityFail {
		summary = append(summary, "security FAIL")
	}
	if len(summary) == 0 {
		summary = append(summary, "ready")
	}
	detail := "as of " + yardStateTime(*readiness.ObservedAt, cli.yardStateNow())
	if readiness.Freshness == domain.ReadinessStale {
		detail += ", stale, " + refresh
	}
	if label == "drift" {
		detail += "; details: " + details
	}
	fmt.Fprintf(cli.options.Stdout, "  %-8s %s  (%s)\n", label, strings.Join(summary, ", "), detail)
}

// yardStateTime is the local observation time, with its date once the data is
// older than a day.
func yardStateTime(observed, now time.Time) string {
	if now.Sub(observed) > 24*time.Hour {
		return observed.Local().Format("2006-01-02 15:04")
	}
	return observed.Local().Format("15:04")
}

// sharedOwnerChange reports a command that changes shared owner configuration
// or runtime, which outdates every yard's snapshot.
func sharedOwnerChange(definition command.Definition, arguments []string) bool {
	return slices.Contains([]string{"@update", "@current-migration", "@host", "@config"}, definition.Handler) ||
		definition.Handler == "@teardown" && slices.Contains(arguments, "--full")
}

// yardStateChanged records an RPC request's change of its yard. The session
// may serve concurrent requests; the store's admission keeps no writer state.
func (handler *rpcHandler) yardStateChanged(ctx context.Context, yard domain.Context) {
	cli := handler.cli
	if store, ok := cli.yardStateStore(); ok {
		cli.recordYardStateChange(ctx, store, yardStateChangeTarget(yard, false), cli.yardStateWriteAdmission(store))
	}
}
