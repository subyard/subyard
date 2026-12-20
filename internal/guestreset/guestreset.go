// Package guestreset starts again the VM yards that Incus left STOPPED at a guest reboot.
//
// Some Incus 6.0 builds serve a guest reboot of a VM marked volatile.vm.needs_reset by
// stopping QEMU and starting it again, and fail that start ("Instance is busy running a
// restart operation"); the VM then stays STOPPED with a QMP log that ends in the guest reset
// (incusqmp.GuestResetStop). Incus emits no lifecycle event for that stop, only its error log.
// The host watcher therefore listens to Incus events, rescans managed yards after an event that
// can mark such a stop, and starts a stopped VM yard whose desired power is running through the
// boot reconciler's guarded start.
package guestreset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/incusqmp"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/safefs"
)

// A stop younger than Settle may still be Incus's own restart. RestartLimit restarts in a row
// whose guests ran shorter than StableRun bound a guest that resets itself in a loop.
// PassTimeout bounds one pass, so a hung Incus call cannot hold the power lock for good.
const (
	Settle       = 30 * time.Second
	RestartLimit = 3
	StableRun    = 10 * time.Minute
	PassTimeout  = 5 * time.Minute
)

// StateDir holds one record per yard. The installer creates it for group incus-admin, so yard
// status reads the records as the operator.
const StateDir = "/var/lib/subyard-guest-reset"

const (
	managedKey     = "user.subyard.managed"
	initializedKey = "user.subyard.initialized"
	desiredKey     = "user.subyard.desired_power"
	uuidKey        = "volatile.uuid"
)

// Record counts the restarts of one yard instance; another instance UUID starts afresh.
type Record struct {
	UUID     string `json:"uuid"`
	Restarts int    `json:"restarts"`
	// RefusedStop is the stop the limit refused, so it is reported once.
	RefusedStop time.Time `json:"refused_stop,omitzero"`
}

// Store keeps the records under Dir.
type Store struct{ Dir string }

func (store Store) path(project, name string) string {
	return filepath.Join(store.Dir, url.PathEscape(project), url.PathEscape(name)+".json")
}

// Read returns the record of instance; a missing, unparsable or other instance's record
// starts afresh.
func (store Store) Read(instance ports.InstanceInfo) (Record, error) {
	fresh := Record{UUID: instance.Config[uuidKey]}
	payload, err := safefs.ReadRegular(store.path(instance.Project, instance.Name), safefs.ReadOptions{MaxBytes: 4 << 10})
	if errors.Is(err, os.ErrNotExist) {
		return fresh, nil
	}
	if err != nil {
		return fresh, err
	}
	var stored Record
	if json.Unmarshal(payload, &stored) != nil || stored.UUID == "" || stored.UUID != fresh.UUID {
		return fresh, nil
	}
	return stored, nil
}

func (store Store) write(instance ports.InstanceInfo, record Record) error {
	payload, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := store.path(instance.Project, instance.Name)
	return safefs.WriteFile(path, append(payload, '\n'), safefs.Options{
		Mode: 0o640, ParentMode: 0o750, TempPattern: "." + filepath.Base(path) + ".*",
	})
}

// Prune removes the records of yards that are no longer listed among instances.
func (store Store) Prune(instances []ports.InstanceInfo) error {
	listed := make(map[string]bool, len(instances))
	for _, instance := range instances {
		listed[store.path(instance.Project, instance.Name)] = true
	}
	projects, err := os.ReadDir(store.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, project := range projects {
		if !project.IsDir() {
			continue
		}
		directory := filepath.Join(store.Dir, project.Name())
		records, err := os.ReadDir(directory)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		left := len(records)
		for _, record := range records {
			path := filepath.Join(directory, record.Name())
			if !record.Type().IsRegular() || !strings.HasSuffix(record.Name(), ".json") || listed[path] {
				continue
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
				continue
			}
			left--
		}
		if left == 0 {
			if err := os.Remove(directory); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

// Refusal is the yard status line for a stopped yard that the limit left stopped, or "".
func Refusal(store Store, instance ports.InstanceInfo, yard string) string {
	if !strings.EqualFold(instance.Status, "stopped") || instance.Config[desiredKey] != string(domain.PowerRunning) {
		return ""
	}
	record, err := store.Read(instance)
	if err != nil || record.RefusedStop.IsZero() {
		return ""
	}
	start := "yard start"
	if yard != "" && yard != "default" {
		start = "yard -Y " + yard + " start"
	}
	return fmt.Sprintf("Incus lost a guest reboot at %s again after %d automatic restarts; left stopped; next: %s",
		record.RefusedStop.UTC().Format(time.RFC3339), record.Restarts, start)
}

// Admission decides which stopped yards are started again. It is the boot reconciler's
// GuestResetStart hook.
type Admission struct {
	// Log reads the QMP log of the instance's current QEMU run.
	Log   func(ctx context.Context, project, name string) (string, error)
	Store Store
	Now   func() time.Time
	Out   io.Writer
	next  time.Time
}

// Admit admits a managed, initialized VM yard whose desired power is running and that Incus
// left STOPPED at a guest reset at least Settle ago, within RestartLimit. A running yard, an
// unreadable log and any other stop are not admitted. A stop over the limit is recorded and
// reported once, so yard status shows it. With starting set, the caller holds the power lock
// on a fresh read and starts the yard once Admit returns true, so Admit counts the restart
// durably first.
func (admission *Admission) Admit(ctx context.Context, instance ports.InstanceInfo, starting bool) (bool, error) {
	if instance.Type != domain.YardVM || !strings.EqualFold(instance.Status, "stopped") ||
		instance.Config[managedKey] != "true" || instance.Config[initializedKey] != "true" ||
		instance.Config[desiredKey] != string(domain.PowerRunning) || instance.Config[uuidKey] == "" {
		return false, nil
	}
	reference := instance.Project + "/" + instance.Name
	log, err := admission.Log(ctx, instance.Project, instance.Name)
	if err != nil {
		if starting {
			admission.printf("could not read the QMP log of %s; left as is: %v", reference, err)
		}
		return false, nil
	}
	run, ok := incusqmp.GuestResetStop(log)
	if !ok {
		return false, nil
	}
	if age := admission.Now().Sub(run.StoppedAt); age < Settle {
		if due := run.StoppedAt.Add(Settle); admission.next.IsZero() || due.Before(admission.next) {
			admission.next = due
		}
		return false, nil
	}
	record, err := admission.Store.Read(instance)
	if err != nil {
		return false, err
	}
	if !run.StartedAt.IsZero() && run.StoppedAt.Sub(run.StartedAt) >= StableRun {
		record.Restarts, record.RefusedStop = 0, time.Time{}
	}
	if record.Restarts >= RestartLimit {
		if record.RefusedStop.Equal(run.StoppedAt) {
			return false, nil
		}
		record.RefusedStop = run.StoppedAt
		admission.printf("%s stopped at a guest reboot again after %d restarts; left stopped", reference, record.Restarts)
		return false, admission.Store.write(instance, record)
	}
	if !starting {
		return true, nil
	}
	record.Restarts++
	record.RefusedStop = time.Time{}
	// The count is durable before the start, so an interrupted pass cannot restart without bound.
	if err := admission.Store.write(instance, record); err != nil {
		return false, err
	}
	admission.printf("Incus left %s stopped at its guest's reboot; starting it again (%d/%d)",
		reference, record.Restarts, RestartLimit)
	return true, nil
}

// TakeNextCheck returns when the youngest too recent stop has settled, or zero, and forgets it.
func (admission *Admission) TakeNextCheck() time.Time {
	next := admission.next
	admission.next = time.Time{}
	return next
}

func (admission *Admission) printf(format string, arguments ...any) {
	if admission.Out != nil {
		fmt.Fprintf(admission.Out, "subyard-guest-reset: "+format+"\n", arguments...)
	}
}
