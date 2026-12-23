package readiness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/yardstate"
)

// RefreshCommand is the hidden detached refresh worker.
const RefreshCommand = "_yard-state-refresh"

// HostChange names the host's counter to the worker.
const HostChange = "host"

const (
	// probeLimit bounds the probes of one yard in the worker.
	probeLimit = 60 * time.Second
	// writeWait bounds the worker's wait for the owner write admission.
	writeWait = 2 * time.Second
	// changeWait is how often a detached worker waiting to record a
	// change checks that the installation it waits for remains.
	changeWait = time.Minute
	passes     = 3
)

// storeExists reports a store with snapshots a change could
// outdate. A change never creates the store, so a declined or failed command
// leaves the data home as it was; the first read does.
func storeExists(store yardstate.Store) bool {
	_, err := os.Lstat(store.Root)
	return err == nil
}

// RefreshRecorded requests a refresh when the installation keeps snapshots.
func (service Service) RefreshRecorded() {
	if store, ok := service.store(); ok && storeExists(store) {
		service.request(store, "")
	}
}

// request starts the detached refresh worker unless one
// already runs, and never waits for it. A worker given a change to record
// always starts: it waits out an owner mutation, records the change, then
// refreshes unless another worker runs.
func (service Service) request(store yardstate.Store, change string) bool {
	if _, err := os.Lstat(filepath.Dir(store.Root)); err != nil {
		return false
	}
	if service.StartRefresh != nil {
		return service.StartRefresh(change)
	}
	if change == "" && store.Refreshing() {
		return true
	}
	if !filepath.IsAbs(service.WorkerProgram) {
		return false
	}
	arguments := []string{RefreshCommand}
	if change != "" {
		arguments = append(arguments, "--changed", change)
	}
	return service.StartWorker(service.WorkerProgram, arguments...)
}

// Refresh is the detached refresh worker. It observes every local
// yard whose snapshot is not current and writes it, repeating while a change
// arrives during a pass. One worker runs per host, and it yields to an owner mutation in progress, whose own change starts the next.
func (service Service) Refresh(ctx context.Context, change string) {
	store, ok := service.store()
	if !ok {
		return
	}
	if change == HostChange {
		change = "" // the host's counter
	} else if change == "" {
		change = "-" // no change to record
	}
	if change != "-" && !service.recordDeferred(ctx, store, change) {
		return
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	release, admitted, err := service.WriteAdmission(store)(probe)
	cancel()
	if err != nil || !admitted {
		return
	}
	unlock, locked := func() {}, false
	if safefs.EnsureDir(store.Root, safefs.DirOptions{Mode: 0o700}) == nil {
		unlock, locked = store.LockRefresh()
	}
	release()
	if !locked {
		return
	}
	defer unlock()
	for pass := 0; pass < passes && service.refreshYards(ctx, store); pass++ {
	}
	service.schedule(ctx, store)
}

// launcher is the installation's stable launcher when this engine
// runs as an installed release: the timer follows the current release, so a
// rollback to a release without the refresh ends the chain. A development or
// test engine arms no timer.
func (service Service) launcher() (string, bool) {
	releases := filepath.Dir(filepath.Clean(service.RepositoryRoot))
	if !filepath.IsAbs(service.WorkerProgram) || filepath.Base(releases) != "releases" {
		return "", false
	}
	launcher := filepath.Join(filepath.Dir(releases), "current", "bin", "yard")
	info, err := os.Stat(launcher)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", false
	}
	return launcher, true
}

// timerEnvironment is what the next run needs to find this
// installation; nothing else of the command's environment enters the unit.
var timerEnvironment = []string{"HOME", "PATH", "XDG_CONFIG_HOME", "SUBYARD_HOME", "SUBYARD_CONFIG_HOME", "SUBYARD_OPERATOR_HOME"}

// UnitVariable names the transient unit a timer run started in.
const UnitVariable = "SUBYARD_YARD_STATE_UNIT"

// schedule arms the next refresh RefreshPeriod from now with
// a transient user timer, so a host where no yard command runs still gets
// checked. Two fixed unit names per installation alternate: a run started by
// one arms the other, and arming one stops the other's timer, so at most one
// is pending. No unit file is written; without a user manager, or on any
// error, nothing is armed and readers' refresh requests remain.
func (service Service) schedule(ctx context.Context, store yardstate.Store) {
	launcher, ok := service.launcher()
	if !ok {
		return
	}
	run := service.UserManager
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	own := service.Environment[UnitVariable]
	slots := TimerSlots(store)
	for index, unit := range slots {
		if unit == own {
			continue
		}
		_ = run(ctx, "systemctl", "--user", "stop", unit+".timer")
		arguments := []string{"systemd-run", "--user", "--quiet", "--collect", "--unit=" + unit,
			"--on-active=" + strconv.Itoa(int(yardstate.RefreshPeriod.Seconds())), "--nice=10",
			"--setenv=" + UnitVariable + "=" + unit}
		for _, name := range timerEnvironment {
			if value := service.Environment[name]; value != "" {
				arguments = append(arguments, "--setenv="+name+"="+value)
			}
		}
		if run(ctx, append(arguments, launcher, RefreshCommand)...) == nil {
			if other := slots[1-index]; other != own {
				_ = run(ctx, "systemctl", "--user", "stop", other+".timer")
			}
			return
		}
	}
}

// TimerSlots names the installation's two alternating timer units.
func TimerSlots(store yardstate.Store) []string {
	digest := sha256.Sum256([]byte(store.Root))
	base := "subyard-yard-state-" + hex.EncodeToString(digest[:4])
	return []string{base + "-a", base + "-b"}
}

// Retire ends the refresh chain of the installation whose
// data home a full uninstall removes. It waits for a running refresh worker
// and holds its lock, so no worker starts a pass or arms a timer until
// finish. finish, called once the data home is gone, releases the lock and
// stops both timer slots; a later worker finds no store or launcher and arms
// nothing. It warns of every slot it could not stop. Without a reachable user
// manager nothing was armed from this environment, and nothing is stopped.
func (service Service) Retire(ctx context.Context, dataHome string) (finish func(io.Writer), err error) {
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
		run := service.UserManager
		for _, unit := range TimerSlots(store) {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			stopErr := run(stopCtx, "systemctl", "--user", "stop", unit+".timer")
			cancel()
			var exit interface{ ExitCode() int }
			// Without a reachable user manager nothing was armed from this
			// environment; systemctl exits 5 for a unit that is not loaded.
			if errors.Is(stopErr, yardstate.ErrUserManagerUnreachable) {
				return
			}
			if stopErr != nil && !(errors.As(stopErr, &exit) && exit.ExitCode() == 5) {
				fmt.Fprintf(diagnostics, "Warning: could not stop the yard state refresh timer %s.timer: %v; it runs once at most, finds no installation, and is gone after a reboot.\n", unit, stopErr)
			}
		}
	}, nil
}

// recordDeferred waits out owner mutations as long as the
// installation it started in stays, then records the change. Workers for one
// target coalesce on the target's counter: one that finds another waiting
// leaves the change to it, which records after the barrier frees, so after
// this change too. The waiter gives up its lock before it records, and the
// record replaces the counter, so a later change starts a new waiter.
func (service Service) recordDeferred(ctx context.Context, store yardstate.Store, target string) bool {
	home := filepath.Dir(store.Root)
	epoch, err := service.OwnerEpoch(home)
	if err != nil {
		return false
	}
	unlockTarget, ok := store.LockChange(target)
	if !ok {
		return false
	}
	admit := service.WriteAdmission(store)
	for {
		waitCtx, cancel := context.WithTimeout(ctx, changeWait)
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
		current, epochErr := service.OwnerEpoch(home)
		if err == nil || ctx.Err() != nil || epochErr != nil || current != epoch {
			unlockTarget()
			return false
		}
	}
}

// refreshYards runs one pass over the local yards and prunes the
// snapshots of removed yards. It reports whether it probed any yard.
func (service Service) refreshYards(ctx context.Context, store yardstate.Store) bool {
	base, err := service.Base()
	if err != nil {
		return false
	}
	names, err := config.YardNames(base.Context.Paths.ConfigHome)
	if err != nil {
		return false
	}
	probed := false
	for _, name := range names {
		loaded, err := service.LoadYard(name, base)
		id := yards.LocalID(loaded.Context)
		if err != nil || loaded.Context.AccessKind != domain.AccessLocal || id == "" {
			continue
		}
		observedAt := service.Now()
		inputs, ok := service.inputs(ctx, store, id, loaded.Context)
		if !ok || yardstate.Assess(store.Read(id), inputs, service.Now()) == yardstate.Current {
			continue
		}
		facts, ok := service.Facts(loaded).(Facts)
		if !ok {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, probeLimit)
		records := facts.ReadStateRecords(probeCtx, inputs.Running)
		cancel()
		if ctx.Err() != nil {
			return false
		}
		probed = service.write(ctx, writeWait, store, id, inputs, observedAt, records) || probed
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
	admission, cancel := context.WithTimeout(ctx, writeWait)
	defer cancel()
	if release, admitted, err := service.WriteAdmission(store)(admission); err == nil && admitted {
		_ = store.Prune(keep)
		release()
	}
	return probed
}
