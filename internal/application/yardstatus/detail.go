package yardstatus

import (
	"context"
	"net/netip"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/readiness"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestreset"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/state"
)

// FactsContract is what the native status facts of one yard read.
type FactsContract struct {
	Environment  map[string]string
	Resources    []resource.Definition
	Integrations []profile.IntegrationDefinition
	Profiles     []profile.Definition
	// Program is the command that repair hints name.
	Program  string
	Incus    ports.Incus
	Executor ports.InstanceExecutor
	Security ports.SecurityChecker
}

// Reader reads the detailed status of a local yard.
type Reader struct {
	Incus          ports.Incus
	Executor       ports.InstanceExecutor
	LocalAddresses func() ([]netip.Addr, error)
}

// StateError is a project state that does not open.
type StateError struct{ Cause error }

func (err *StateError) Error() string { return err.Cause.Error() }
func (err *StateError) Unwrap() error { return err.Cause }

// Read reads the status from facts, which it asks for once the project state is open.
func (reader Reader) Read(ctx context.Context, yard domain.Context, facts func() ports.StatusFactsReader) (domain.YardStatus, error) {
	store, err := state.OpenProjectsReadOnly(yard.Paths.StateDir)
	if err != nil {
		return domain.YardStatus{}, &StateError{Cause: err}
	}
	return (application.StatusService{
		Incus: reader.Incus, Executor: reader.Executor, Store: store, Facts: facts(),
		LocalAddresses: reader.LocalAddresses,
	}).Read(ctx, yard)
}

// ReadRecorded reads the status with the yard's recorded readiness, or, for
// refresh, observes the readiness again. recordedAt is when the readiness it
// reused was observed: zero when it reused none.
func (reader Reader) ReadRecorded(
	ctx context.Context, yard domain.Context, records readiness.Service, facts func() ports.StatusFactsReader, refresh bool,
) (status domain.YardStatus, recordedAt time.Time, err error) {
	var record func() time.Time
	status, err = reader.Read(ctx, yard, func() ports.StatusFactsReader {
		var observed ports.StatusFactsReader
		observed, record = records.Observe(ctx, yard, facts(), refresh)
		return observed
	})
	if err != nil {
		return domain.YardStatus{}, time.Time{}, err
	}
	return status, record(), nil
}

// GuestReset names a stopped VM yard that Incus left stopped at a guest reboot and
// the host guest-reset watcher did not start; empty for any other yard. Only a
// stopped yard that should run costs a read.
func (reader Reader) GuestReset(ctx context.Context, yard domain.Context, status domain.YardStatus, now func() time.Time) string {
	if status.State != "STOPPED" || status.Desired != string(domain.PowerRunning) || yard.YardKind != domain.YardVM {
		return ""
	}
	logs, ok := reader.Incus.(interface {
		QMPLog(context.Context, string, string) (string, bool, error)
	})
	if !ok {
		return ""
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	instance, err := reader.Incus.Instance(readCtx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return ""
	}
	log, _, err := logs.QMPLog(readCtx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return ""
	}
	return guestreset.StatusLine(instance, log, now(), yard.YardName)
}
