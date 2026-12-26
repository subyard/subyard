// Package readiness keeps the recorded readiness of the local yards: the
// snapshots that status and a controller's inventory read, the changes that
// outdate them, and the detached refresh that observes them again.
package readiness

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardstate"
)

// Facts is a status facts reader that observes yard state records.
type Facts interface {
	ports.StatusFactsReader
	// WithRecords renders a recorded readiness instead of probing it, and
	// reports each record the read observes; recorded may be nil.
	WithRecords(recorded func(source string) (yardstate.Record, bool), observe func(yardstate.Record)) ports.StatusFactsReader
	// ReadStateRecords runs only the probes that yield state records.
	ReadStateRecords(ctx context.Context, running bool) []yardstate.Record
	// ReadIntegrationHealth and ReadUnmanagedIntegrations read the state and
	// detail of the yard's integrations by name.
	ReadIntegrationHealth(ctx context.Context, yard domain.Context, running bool) map[string]string
	ReadUnmanagedIntegrations(ctx context.Context, yard domain.Context, running bool) map[string]string
}

// Worker runs the processes of the detached refresh.
type Worker interface {
	// Start starts program detached and never waits for it.
	Start(program string, arguments ...string) bool
	// UserManager runs one command of the user's service manager. It returns
	// yardstate.ErrUserManagerUnreachable when there is none to ask.
	UserManager(ctx context.Context, arguments ...string) error
}

// Service keeps the yard state of one owner installation for one invocation.
type Service struct {
	// DataHome holds the store; without one nothing is recorded.
	DataHome string
	// Engine is the version a snapshot belongs to.
	Engine string
	Now    func() time.Time
	Incus  func() ports.IncusReader
	// WriteAdmission admits writes of the store.
	WriteAdmission func(yardstate.Store) func(context.Context) (release func(), admitted bool, err error)
	// OwnerEpoch identifies the installation in a data home.
	OwnerEpoch func(dataHome string) (uint64, error)
	// Base loads the default yard, and LoadYard another one beside it.
	Base     func() (config.Loaded, error)
	LoadYard func(name string, base config.Loaded) (config.Loaded, error)
	Facts    func(config.Loaded) ports.StatusFactsReader

	// WorkerProgram is the engine executable of the detached refresh, and
	// StartWorker starts it.
	WorkerProgram string
	StartWorker   func(program string, arguments ...string) bool
	// StartRefresh, when set, replaces the start of the detached refresh.
	StartRefresh func(change string) bool
	// UserManager runs one command of the user's service manager.
	UserManager    func(ctx context.Context, arguments ...string) error
	RepositoryRoot string
	Environment    map[string]string

	// Call is what this invocation already did.
	Call *Call
}

// Call is the part of an invocation in keeping the yard state.
type Call struct {
	// Requested: the invocation started the detached refresh.
	Requested bool
	// Bumped: an execution recorded its change under the owner barrier.
	// It is set atomically, since RPC requests may execute concurrently.
	Bumped int32
}

// store is the owner's yard state store; there is none without an
// absolute data home.
func (service Service) store() (yardstate.Store, bool) {
	if service.DataHome == "" {
		return yardstate.Store{}, false
	}
	return yardstate.Store{Root: filepath.Join(service.DataHome, yardstate.Directory)}, true
}

// inputs reads the facts a snapshot of a local yard is observed
// against. It reads them before any probe, so a change during the probes
// leaves the snapshot outdated.
func (service Service) inputs(ctx context.Context, store yardstate.Store, id string, yard domain.Context) (yardstate.Inputs, bool) {
	instance, err := service.Incus().Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil {
		return yardstate.Inputs{}, false
	}
	return service.instanceInputs(store, id, instance), true
}

func (service Service) instanceInputs(store yardstate.Store, id string, instance ports.InstanceInfo) yardstate.Inputs {
	return yardstate.Inputs{
		Engine: service.Engine, Boot: yardstate.BootID(), Change: store.Change(id),
		Instance: instance.Config["volatile.uuid"], Running: strings.EqualFold(instance.Status, "running"),
	}
}

// Recorded is a local yard's snapshot for an RPC reader, with its freshness
// under the instance's current state; one that is not current requests the
// refresh. ok is false for a yard without a stable ID or a store.
func (service Service) Recorded(yard domain.Context, instance ports.InstanceInfo) (snapshot *yardstate.Snapshot, freshness yardstate.Freshness, ok bool) {
	store, ok := service.store()
	id := yards.LocalID(yard)
	if !ok || id == "" {
		return nil, yardstate.Absent, false
	}
	snapshot = store.Read(id)
	freshness = yardstate.Assess(snapshot, service.instanceInputs(store, id, instance), service.Now())
	if freshness != yardstate.Current {
		// The worker's lock coalesces requests from concurrent RPC reads.
		service.request(store, "")
	}
	return snapshot, freshness, true
}

// Served is a local yard's condensed check for a controller's
// inventory; nil for a yard without a stable ID or a store.
func (service Service) Served(yard domain.Context, instance ports.InstanceInfo) *domain.OwnerYardReadiness {
	snapshot, freshness, ok := service.Recorded(yard, instance)
	if !ok {
		return nil
	}
	readiness := yardstate.Summary(snapshot, freshness)
	return &readiness
}

// Summary condenses a local yard's snapshot under the current inputs, and
// requests the refresh once per invocation when it is not current. There is
// none for a yard without a stable ID or a readable instance.
func (service Service) Summary(ctx context.Context, yard domain.Context) (domain.OwnerYardReadiness, bool) {
	store, ok := service.store()
	id := yards.LocalID(yard)
	if !ok || id == "" {
		return domain.OwnerYardReadiness{}, false
	}
	inputs, ok := service.inputs(ctx, store, id, yard)
	if !ok {
		return domain.OwnerYardReadiness{}, false
	}
	snapshot := store.Read(id)
	freshness := yardstate.Assess(snapshot, inputs, service.Now())
	if freshness != yardstate.Current && !service.Call.Requested {
		service.Call.Requested = service.request(store, "")
	}
	return yardstate.Summary(snapshot, freshness), true
}

// write writes a snapshot observed from observedAt under the store's
// write admission, waiting at most wait for an owner mutation. A skipped write
// leaves the previous snapshot, which is not current, to the next refresh. A
// snapshot settles when it repeats a settled one, or one observed at least
// SettleAge before under the same inputs.
func (service Service) write(ctx context.Context, wait time.Duration, store yardstate.Store, id string, inputs yardstate.Inputs, observedAt time.Time, records []yardstate.Record) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wait)
	defer cancel()
	release, admitted, err := service.WriteAdmission(store)(ctx)
	if err != nil || !admitted {
		return false
	}
	defer release()
	previous := store.Read(id)
	// A newer observation under the same inputs stays, unless it is from the
	// future, as after a clock step back; Assess treats that one as stale.
	if previous != nil && previous.Inputs == inputs && previous.ObservedAt.After(observedAt) &&
		!previous.ObservedAt.After(service.Now().Add(time.Minute)) {
		return true
	}
	settled := previous != nil && previous.Inputs == inputs && yardstate.SameRecords(previous.Records, records) &&
		(previous.Settled || observedAt.Sub(previous.ObservedAt) >= yardstate.SettleAge)
	return store.Write(id, yardstate.Snapshot{Schema: yardstate.Schema, Inputs: inputs, ObservedAt: observedAt.UTC(), Settled: settled, Records: records}) == nil
}

// Observe serves a detailed status read from the yard's current
// snapshot, or probes live and writes the records through. From a current
// snapshot, each running resource renders its recorded readiness; one without
// a record probes live, and that, or a live security verdict that disagrees
// with the record, requests a refresh. The returned func runs after the read
// and reports when the reused records were observed: zero when none was.
// A yard without a stable ID keeps no snapshot.
func (service Service) Observe(ctx context.Context, yard domain.Context, facts ports.StatusFactsReader, refresh bool) (ports.StatusFactsReader, func() time.Time) {
	recorder, ok := facts.(Facts)
	store, stored := service.store()
	id := yards.LocalID(yard)
	if !ok || !stored || id == "" || yard.AccessKind != domain.AccessLocal {
		return facts, func() time.Time { return time.Time{} }
	}
	inputs, ok := service.inputs(ctx, store, id, yard)
	if !ok {
		return facts, func() time.Time { return time.Time{} }
	}
	observedAt := service.Now()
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
		reader := recorder.WithRecords(func(source string) (yardstate.Record, bool) {
			record, ok := rendered[source]
			reused = reused || ok
			return record, ok
		}, func(record yardstate.Record) {
			recorded, ok := previous[record.Source]
			missed = missed || !ok || !yardstate.SameRecords([]yardstate.Record{recorded}, []yardstate.Record{record})
		})
		return reader, func() time.Time {
			if missed {
				service.request(store, "")
			}
			if !reused {
				return time.Time{}
			}
			return snapshot.ObservedAt
		}
	}
	var records []yardstate.Record
	reader := recorder.WithRecords(nil, func(record yardstate.Record) { records = append(records, record) })
	return reader, func() time.Time {
		// Status never waits for an owner mutation to record what it showed.
		if ctx.Err() == nil {
			service.write(ctx, 10*time.Millisecond, store, id, inputs, observedAt, records)
		}
		return time.Time{}
	}
}

// Dispatch is what the after-dispatch hook knows of an invocation.
type Dispatch struct {
	ReadOnly bool
	// Host marks a change of shared owner state, which outdates every yard.
	Host bool
	Yard *domain.Context
}

// ChangeTarget is the counter a change bumps: the local yard's ID, or
// the host's ("") for a shared owner change or a yard without an ID. Init of
// a new yard has no ID yet when its target is taken, so it bumps the host's
// counter on purpose: that outdates every snapshot, which is always safe.
func ChangeTarget(yard domain.Context, host bool) string {
	if host || yard.AccessKind != domain.AccessLocal || yard.Paths.ConfigHome == "" {
		return ""
	}
	return yards.LocalID(yard)
}

// BumpHeld records a change while the caller holds the owner
// barrier, before the mutation releases it.
func (service Service) BumpHeld(target string) {
	if store, ok := service.store(); ok && store.Bump(target) == nil {
		atomic.StoreInt32(&service.Call.Bumped, 1)
	}
}

// Record records a change of yard after its mutation released the owner barrier.
func (service Service) Record(ctx context.Context, yard domain.Context) {
	if store, ok := service.store(); ok {
		service.recordAdmitted(ctx, store, ChangeTarget(yard, false), service.WriteAdmission(store))
	}
}

// recordAdmitted records a change after the mutation released the
// owner barrier: at once when no other owner mutation holds it, otherwise
// through a detached worker that waits it out. It never waits.
func (service Service) recordAdmitted(ctx context.Context, store yardstate.Store, target string, admit func(context.Context) (func(), bool, error)) {
	if !storeExists(store) {
		return
	}
	tryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Millisecond)
	release, admitted, err := admit(tryCtx)
	cancel()
	if err != nil || !admitted {
		if target == "" {
			target = HostChange
		}
		service.request(store, target)
		return
	}
	_ = store.Bump(target)
	release()
	service.request(store, "")
}

// AfterDispatch runs after every invocation. A mutating one whose
// execution did not record its change under the owner barrier records it now.
// Any invocation whose yard has no current snapshot, judged from files alone,
// starts the detached refresh. It never waits for the refresh.
func (service Service) AfterDispatch(ctx context.Context, dispatch Dispatch) {
	store, ok := service.store()
	if !ok || service.Call.Requested {
		return
	}
	yard := domain.Context{}
	if dispatch.Yard != nil {
		// The owner of a remote yard keeps its own snapshots.
		if dispatch.Yard.AccessKind == domain.AccessRemote {
			return
		}
		yard = *dispatch.Yard
	}
	if !dispatch.ReadOnly {
		if atomic.LoadInt32(&service.Call.Bumped) != 0 {
			if storeExists(store) {
				service.request(store, "")
			}
		} else {
			service.recordAdmitted(ctx, store, ChangeTarget(yard, dispatch.Host), service.WriteAdmission(store))
		}
		return
	}
	id := ChangeTarget(yard, false)
	if id == "" {
		return
	}
	snapshot := store.Read(id)
	inputs := yardstate.Inputs{Engine: service.Engine, Boot: yardstate.BootID(), Change: store.Change(id)}
	if snapshot != nil {
		// The instance is the worker's to read; a command does not wait for Incus.
		inputs.Instance, inputs.Running = snapshot.Inputs.Instance, snapshot.Inputs.Running
	}
	if yardstate.Assess(snapshot, inputs, service.Now()) != yardstate.Current {
		service.request(store, "")
	}
}
