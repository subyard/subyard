package cli

import (
	"context"
	"path/filepath"
	"strings"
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

// runYardStateRefresh is the detached refresh worker. It observes every local
// yard whose snapshot is not current and writes it, repeating while a change
// arrives during a pass. One worker runs per host, at low priority, and it
// yields to an owner mutation in progress, whose own change starts the next.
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
	_ = unix.Setpriority(unix.PRIO_PROCESS, 0, 10)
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
