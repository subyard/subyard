package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/statusruntime"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/yardstate"
	"golang.org/x/sys/unix"
)

// yardStateRefreshCommand is the hidden detached refresh worker.
const yardStateRefreshCommand = "_yard-state-refresh"

const (
	// yardStateProbeLimit bounds the probes of one yard in the worker.
	yardStateProbeLimit = 60 * time.Second
	// yardStateWriteWait bounds the wait for the owner write admission.
	yardStateWriteWait = 2 * time.Second
	yardStatePasses    = 3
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
	return yardstate.Inputs{
		Engine: Version, Boot: yardstate.BootID(), Change: store.Change(id),
		Instance: instance.Config["volatile.uuid"], Running: strings.EqualFold(instance.Status, "running"),
	}, true
}

// writeYardState writes a snapshot under the owner write admission. It waits
// for an owner mutation only briefly; a skipped write leaves the previous
// snapshot, which is not current, to the next refresh.
func (cli *CLI) writeYardState(ctx context.Context, store yardstate.Store, id string, inputs yardstate.Inputs, records []yardstate.Record) {
	observedAt := cli.yardStateNow().UTC()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), yardStateWriteWait)
	defer cancel()
	release, admitted, err := cli.auditWriteAdmission(filepath.Dir(store.Root))(ctx)
	if err != nil || !admitted {
		return
	}
	defer release()
	_ = store.Write(id, yardstate.Snapshot{Schema: yardstate.Schema, Inputs: inputs, ObservedAt: observedAt, Records: records})
}

// observeYardState makes a detailed status read write its records through to
// the yard's snapshot. It returns the reader to use and the write to run after
// the read; a yard without a stable ID keeps no snapshot.
func (cli *CLI) observeYardState(ctx context.Context, yard domain.Context, facts ports.StatusFactsReader) (ports.StatusFactsReader, func()) {
	runtime, ok := facts.(statusruntime.Runtime)
	store, stored := cli.yardStateStore()
	id := localYardID(yard)
	if !ok || !stored || id == "" || yard.AccessKind != domain.AccessLocal {
		return facts, func() {}
	}
	inputs, ok := cli.yardStateInputs(ctx, store, id, yard)
	if !ok {
		return facts, func() {}
	}
	var records []yardstate.Record
	runtime.Observe = func(record yardstate.Record) { records = append(records, record) }
	return runtime, func() {
		if ctx.Err() == nil {
			cli.writeYardState(ctx, store, id, inputs, records)
		}
	}
}

// requestYardStateRefresh starts the detached refresh worker unless one
// already runs, and never waits for it.
func (cli *CLI) requestYardStateRefresh(store yardstate.Store) bool {
	if _, err := os.Lstat(filepath.Dir(store.Root)); err != nil {
		return false
	}
	if cli.yardStateRefresh != nil {
		return cli.yardStateRefresh()
	}
	if store.Refreshing() {
		return true
	}
	if !filepath.IsAbs(cli.options.YardStateWorker) {
		return false
	}
	worker := exec.Command(cli.options.YardStateWorker, yardStateRefreshCommand)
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
func (cli *CLI) runYardStateRefresh(ctx context.Context) int {
	store, ok := cli.yardStateStore()
	if !ok {
		return 0
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	release, admitted, err := cli.auditWriteAdmission(filepath.Dir(store.Root))(probe)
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
	return 0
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
	keep := map[string]bool{}
	for _, name := range names {
		loaded, err := cli.loadInventoryLoaded(name, base)
		id := localYardID(loaded.Context)
		if err != nil || loaded.Context.AccessKind != domain.AccessLocal || id == "" {
			continue
		}
		keep[id] = true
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
		cli.writeYardState(ctx, store, id, inputs, records)
		probed = true
	}
	admission, cancel := context.WithTimeout(ctx, yardStateWriteWait)
	defer cancel()
	if release, admitted, err := cli.auditWriteAdmission(filepath.Dir(store.Root))(admission); err == nil && admitted {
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

// afterDispatchYardState runs after every invocation. A mutating one gives
// its yard's change counter, or the host's, a fresh value. Any invocation
// whose yard has no current snapshot, judged from files alone, starts the
// detached refresh. It never waits for the refresh.
func (cli *CLI) afterDispatchYardState(ctx context.Context) {
	dispatch := cli.yardStateDispatch
	store, ok := cli.yardStateStore()
	if dispatch == nil || !ok || cli.releaseTransitionChild || cli.yardStateRequested {
		return
	}
	id := ""
	if dispatch.yard != nil {
		// The owner of a remote yard keeps its own snapshots.
		if dispatch.yard.AccessKind == domain.AccessRemote {
			return
		}
		id = localYardID(*dispatch.yard)
	}
	if !dispatch.readOnly {
		cli.bumpYardState(ctx, store, id, dispatch.host, cli.auditWriteAdmission(filepath.Dir(store.Root)))
		cli.requestYardStateRefresh(store)
		return
	}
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
		cli.requestYardStateRefresh(store)
	}
}

// bumpYardState outdates the yard's snapshot, or every snapshot when the yard
// is unknown or the change is the host's, under the owner write admission.
func (cli *CLI) bumpYardState(ctx context.Context, store yardstate.Store, id string, host bool, admit func(context.Context) (func(), bool, error)) {
	if _, err := os.Lstat(store.Root); err != nil {
		return
	}
	if host {
		id = ""
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), yardStateWriteWait)
	defer cancel()
	if release, admitted, err := admit(ctx); err == nil && admitted {
		_ = store.Bump(id)
		release()
	}
}

// yardStateChangePublisher is the RPC session's change hook: an executed
// operation outdates its yard's snapshot and starts the refresh. It keeps no
// writer state, so the session's publisher may call it.
func (cli *CLI) yardStateChangePublisher() func(context.Context, domain.Context) {
	store, ok := cli.yardStateStore()
	if !ok {
		return func(context.Context, domain.Context) {}
	}
	admit := cli.sessionLogAdmission(filepath.Dir(store.Root))
	return func(ctx context.Context, yard domain.Context) {
		id := ""
		if yard.Paths.ConfigHome != "" && yard.AccessKind == domain.AccessLocal {
			id = localYardID(yard)
		}
		cli.bumpYardState(ctx, store, id, id == "", admit)
		cli.requestYardStateRefresh(store)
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
	now := cli.yardStateNow()
	snapshot := store.Read(id)
	freshness := yardstate.Assess(snapshot, inputs, now)
	refresh := ""
	if freshness != yardstate.Current {
		if !cli.yardStateRequested {
			cli.yardStateRequested = cli.requestYardStateRefresh(store)
		}
		refresh = "refresh unavailable"
		if cli.yardStateRequested {
			refresh = "refresh started"
		}
	}
	if freshness == yardstate.Absent {
		fmt.Fprintf(cli.options.Stdout, "  checks   pending  (%s)\n", refresh)
		return
	}
	findings, security := 0, false
	for _, record := range snapshot.Records {
		if record.State != yardstate.StateDrift {
			continue
		}
		if record.Source == yardstate.SourceSecurity {
			security = true
		} else {
			findings += len(record.Findings)
		}
	}
	label := "checks"
	if findings != 0 || security {
		label = "drift"
	}
	if freshness == yardstate.Outdated {
		fmt.Fprintf(cli.options.Stdout, "  %-8s recheck pending after a change  (%s)\n", label, refresh)
		return
	}
	if label == "checks" && freshness == yardstate.Current {
		return
	}
	var summary []string
	if findings == 1 {
		summary = append(summary, "1 finding")
	} else if findings > 1 {
		summary = append(summary, fmt.Sprintf("%d findings", findings))
	}
	if security {
		summary = append(summary, "security FAIL")
	}
	if len(summary) == 0 {
		summary = append(summary, "ready")
	}
	detail := "as of " + yardStateTime(snapshot.ObservedAt, now)
	if freshness == yardstate.Stale {
		detail += ", stale, " + refresh
	}
	if label == "drift" {
		detail += "; details: " + cli.options.Program + " -Y " + yard.YardName + " status"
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
