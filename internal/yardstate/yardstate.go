// Package yardstate keeps the last observed state of each local yard, so a
// reader renders it instead of probing the yard on every command. The store is
// a disposable cache: a record that cannot be read is absent, and no reader
// fails because of it.
package yardstate

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/safefs"
	"golang.org/x/sys/unix"
)

// Schema is the only snapshot schema this release reads and writes.
const Schema = 1

// RefreshPeriod is how long a current snapshot stays fresh, and the period of
// the background refresh.
const RefreshPeriod = 6 * time.Hour

// SettleAge is how long a snapshot with drift or unknown records stays fresh
// until a second observation repeats it: a guest still settling after a start
// or boot is not trusted for the full period.
const SettleAge = 5 * time.Minute

// DetailReuseAge is how long detailed status shows recorded readiness instead
// of probing: a change made inside the guest without a yard command shows
// there after at most this long. The summary and neighbours keep RefreshPeriod.
const DetailReuseAge = 15 * time.Minute

// Directory is the store's name below the owner data home.
const Directory = "yard-state"

const (
	StateReady = "ready"
	// StateAbsent: the resource is not installed; nothing needs repair.
	StateAbsent  = "absent"
	StateDrift   = "drift"
	StateUnknown = "unknown"
	// SourceSecurity is the record of the yard's security check.
	SourceSecurity = "security"
	// ResourcePrefix starts the source of a resource's readiness record.
	ResourcePrefix = "resource/"
)

const (
	snapshotLimit = 256 << 10
	recordLimit   = 256
	FindingLimit  = 16
)

// Inputs are the facts a snapshot was observed against. A snapshot is current
// only while the reader's inputs are equal.
type Inputs struct {
	Engine   string `json:"engine"`
	Boot     string `json:"boot"`
	Instance string `json:"instance"`
	Running  bool   `json:"running"`
	Change   string `json:"change"`
}

// Finding is one condition with its bare repair, without a program or yard
// selector; the reading boundary adds them.
type Finding struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
	Repair string `json:"repair"`
}

// Record is the state of one source.
type Record struct {
	Source     string    `json:"source"`
	State      string    `json:"state"`
	Findings   []Finding `json:"findings,omitempty"`
	Diagnostic string    `json:"diagnostic,omitempty"`
}

type Snapshot struct {
	Schema     int       `json:"schema"`
	Inputs     Inputs    `json:"inputs"`
	ObservedAt time.Time `json:"observedAt"`
	// Settled marks a snapshot that repeats the previous observation under
	// the same inputs.
	Settled bool     `json:"settled,omitempty"`
	Records []Record `json:"records"`
}

var (
	diagnosticPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ,;:._()'/=-]{0,239}$`)
	inputPattern      = regexp.MustCompile(`^[A-Za-z0-9._+/-]{0,128}$`)
)

// Validate refuses a snapshot that a reader must not render.
func (snapshot Snapshot) Validate() error {
	if snapshot.Schema != Schema {
		return fmt.Errorf("unsupported yard state schema %d", snapshot.Schema)
	}
	inputs := snapshot.Inputs
	for _, value := range []string{inputs.Engine, inputs.Boot, inputs.Instance, inputs.Change} {
		if !inputPattern.MatchString(value) {
			return errors.New("invalid yard state input")
		}
	}
	if snapshot.ObservedAt.IsZero() {
		return errors.New("yard state observedAt is required")
	}
	if len(snapshot.Records) > recordLimit {
		return errors.New("yard state has too many records")
	}
	seen := map[string]bool{}
	for _, record := range snapshot.Records {
		if err := record.validate(); err != nil {
			return fmt.Errorf("yard state record %q: %w", record.Source, err)
		}
		if seen[record.Source] {
			return fmt.Errorf("duplicate yard state record %q", record.Source)
		}
		seen[record.Source] = true
	}
	return nil
}

func (record Record) validate() error {
	if !validSource(record.Source) {
		return errors.New("invalid source")
	}
	switch record.State {
	case StateReady, StateAbsent:
		if len(record.Findings) != 0 || record.Diagnostic != "" {
			return errors.New("a " + record.State + " record carries details")
		}
	case StateUnknown:
		if len(record.Findings) != 0 || !diagnosticPattern.MatchString(record.Diagnostic) {
			return errors.New("an unknown record needs only a diagnostic")
		}
	case StateDrift:
		if len(record.Findings) == 0 || len(record.Findings) > FindingLimit || record.Diagnostic != "" {
			return errors.New("drift needs 1 to 16 findings")
		}
		for _, finding := range record.Findings {
			if len(finding.ID) > 63 || !domain.SafeName(finding.ID) ||
				!profile.ValidDiagnostic(finding.Reason) || !validRepair(finding.Repair) {
				return fmt.Errorf("invalid finding %q", finding.ID)
			}
		}
	default:
		return errors.New("unknown state")
	}
	return nil
}

func validSource(source string) bool {
	if source == SourceSecurity {
		return true
	}
	profileName, name, ok := strings.Cut(strings.TrimPrefix(source, ResourcePrefix), ".")
	return strings.HasPrefix(source, ResourcePrefix) && ok && domain.SafeName(profileName) && domain.SafeName(name)
}

// validRepair accepts the bare repairs a status hint may name: init, migrate,
// security, or "<command> <verb>".
func validRepair(repair string) bool {
	switch repair {
	case "init", "migrate", "security":
		return true
	}
	command, verb, ok := strings.Cut(repair, " ")
	return ok && domain.SafeName(command) && domain.SafeName(verb)
}

// SameRecords compares observations by source, state and findings; a
// diagnostic such as a probe's elapsed time does not count.
// Security findings compare by ID: their reasons are check messages that may
// carry changing figures.
func SameRecords(a, b []Record) bool {
	return slices.EqualFunc(a, b, func(x, y Record) bool {
		x, y = comparableRecord(x), comparableRecord(y)
		return x.Source == y.Source && x.State == y.State && slices.Equal(x.Findings, y.Findings)
	})
}

// comparableRecord is a record without what does not count as a change: its
// diagnostic and the reasons of security findings.
func comparableRecord(record Record) Record {
	result := Record{Source: record.Source, State: record.State, Findings: record.Findings}
	if record.Source == SourceSecurity {
		result.Findings = make([]Finding, len(record.Findings))
		for index, finding := range record.Findings {
			result.Findings[index] = Finding{ID: finding.ID, Repair: finding.Repair}
		}
	}
	return result
}

func (snapshot Snapshot) ready() bool {
	for _, record := range snapshot.Records {
		if record.State != StateReady && record.State != StateAbsent {
			return false
		}
	}
	return true
}

// Summary condenses a snapshot under a reader's freshness into the counts the
// status summary and neighbours show: resource findings, unknown records and
// a security failure, with a digest of the findings without diagnostics.
func Summary(snapshot *Snapshot, freshness Freshness) domain.OwnerYardReadiness {
	if snapshot == nil || freshness == Absent {
		return domain.OwnerYardReadiness{Freshness: domain.ReadinessAbsent}
	}
	observedAt := snapshot.ObservedAt
	result := domain.OwnerYardReadiness{
		Freshness:  freshness.String(),
		ObservedAt: &observedAt,
	}
	findings := make([]Record, 0, len(snapshot.Records))
	for _, record := range snapshot.Records {
		switch {
		case record.State == StateUnknown:
			result.Unknown++
		case record.State == StateDrift && record.Source == SourceSecurity:
			result.SecurityFail = true
		case record.State == StateDrift:
			result.Findings += len(record.Findings)
		}
		findings = append(findings, comparableRecord(record))
	}
	payload, _ := json.Marshal(findings)
	result.Digest = fmt.Sprintf("%x", sha256.Sum256(payload))
	return result
}

// Freshness is a reader's view of a snapshot; it is derived and never stored.
type Freshness int

const (
	Absent Freshness = iota
	// Outdated: the snapshot was observed against other inputs.
	Outdated
	// Stale: current inputs, but older than RefreshPeriod.
	Stale
	Current
)

// String is the freshness a client reads.
func (freshness Freshness) String() string {
	return [...]string{domain.ReadinessAbsent, domain.ReadinessOutdated, domain.ReadinessStale, domain.ReadinessCurrent}[freshness]
}

// Assess compares a snapshot with the reader's inputs at now.
func Assess(snapshot *Snapshot, inputs Inputs, now time.Time) Freshness {
	switch {
	case snapshot == nil:
		return Absent
	case snapshot.Inputs != inputs:
		return Outdated
	case now.Sub(snapshot.ObservedAt) > RefreshPeriod || snapshot.ObservedAt.After(now.Add(time.Minute)):
		return Stale
	case !snapshot.Settled && now.Sub(snapshot.ObservedAt) > SettleAge && !snapshot.ready():
		return Stale
	}
	return Current
}

// BootID identifies the running host boot; it is empty when unreadable.
func BootID() string {
	payload, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(payload))
}

// Store is the snapshot directory. Each yard is keyed by its stable ID.
type Store struct{ Root string }

func (store Store) path(id, suffix string) (string, error) {
	if !domain.YardIDShape(id) {
		return "", fmt.Errorf("invalid yard ID %q", id)
	}
	return filepath.Join(store.Root, id+suffix), nil
}

func (store Store) read(path string, limit int64) ([]byte, error) {
	uid := uint32(os.Getuid())
	return safefs.ReadRegular(path, safefs.ReadOptions{MaxBytes: limit, OwnerUID: &uid, DenyPerm: 0o077, SingleLink: true})
}

// Read returns the yard's valid snapshot, or nil.
func (store Store) Read(id string) *Snapshot {
	path, err := store.path(id, ".json")
	if err != nil {
		return nil
	}
	payload, err := store.read(path, snapshotLimit)
	if err != nil {
		return nil
	}
	var snapshot Snapshot
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&snapshot) != nil || decoder.Decode(new(any)) != io.EOF || snapshot.Validate() != nil {
		return nil
	}
	return &snapshot
}

// Write atomically replaces the yard's snapshot. The caller holds the store's
// write admission; the store directory is created with mode 0700.
func (store Store) Write(id string, snapshot Snapshot) error {
	path, err := store.path(id, ".json")
	if err != nil {
		return err
	}
	if err := snapshot.Validate(); err != nil {
		return err
	}
	payload, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	if len(payload) > snapshotLimit {
		return errors.New("yard state snapshot exceeds its size limit")
	}
	return safefs.WriteFile(path, payload, safefs.Options{Mode: 0o600, ParentMode: 0o700, TempPattern: ".state-*"})
}

const (
	changedSuffix = ".changed"
	hostCounter   = "host" + changedSuffix
	refreshLock   = "refresh.lock"
	writeLock     = "write.lock"
)

func (store Store) counter(name string) string {
	payload, err := store.read(filepath.Join(store.Root, name), 64)
	if value := strings.TrimSpace(string(payload)); err == nil && len(value) == 16 && inputPattern.MatchString(value) {
		return value
	}
	return ""
}

// Change returns the yard's and the host's change counters, the input a
// mutating command changes.
func (store Store) Change(id string) string {
	if !domain.YardIDShape(id) {
		return ""
	}
	return store.counter(id+changedSuffix) + "/" + store.counter(hostCounter)
}

// Bump gives the yard's counter, or the host's for an empty id, a fresh value,
// so every snapshot observed before is outdated. Without a store directory no
// snapshot exists and nothing is written. The caller holds the store's write
// admission.
func (store Store) Bump(id string) error {
	name := hostCounter
	if id != "" {
		if !domain.YardIDShape(id) {
			return fmt.Errorf("invalid yard ID %q", id)
		}
		name = id + changedSuffix
	}
	if _, err := os.Lstat(store.Root); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	value := make([]byte, 8)
	if _, err := rand.Read(value); err != nil {
		return err
	}
	return safefs.WriteFile(filepath.Join(store.Root, name), []byte(hex.EncodeToString(value)+"\n"),
		safefs.Options{Mode: 0o600, TempPattern: ".changed-*"})
}

// Prune removes the snapshots and counters of yard IDs not kept. The caller
// holds the store's write admission.
func (store Store) Prune(keep map[string]bool) error {
	entries, err := os.ReadDir(store.Root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		id, _, _ := strings.Cut(entry.Name(), ".")
		if domain.YardIDShape(id) && !keep[id] && (entry.Name() == id+".json" || entry.Name() == id+changedSuffix) {
			if err := os.Remove(filepath.Join(store.Root, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

// LockWrites serializes the store's writers: snapshot writes, bumps and the
// prune. It waits until ctx ends. Without a store directory there is nothing
// to serialize, and it creates nothing.
func (store Store) LockWrites(ctx context.Context) (release func(), err error) {
	if _, err := os.Lstat(store.Root); errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	lock, err := safefs.Lock(ctx, filepath.Join(store.Root, writeLock), false, 5*time.Millisecond)
	if err != nil {
		return nil, err
	}
	return lock.Release, nil
}

// LockRefresh takes the host's single refresh-worker lock without waiting.
func (store Store) LockRefresh() (release func(), ok bool) { return store.lock(refreshLock) }

// AwaitRefresh waits until no refresh worker holds the lock and takes it, so
// no worker starts a pass until release. Without a store directory no worker
// holds it, and it creates nothing.
func (store Store) AwaitRefresh(ctx context.Context) (release func(), err error) {
	if _, err := os.Lstat(store.Root); errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	lock, err := safefs.Lock(ctx, filepath.Join(store.Root, refreshLock), false, 5*time.Millisecond)
	if err != nil {
		return nil, err
	}
	return lock.Release, nil
}

// LockChange takes, without waiting, the lock of a worker waiting to record a
// change of the yard, or of the host for an empty id. The lock is the counter
// file itself, so it creates nothing outside the owner admission; before the
// first change there is no counter and the worker runs alone.
func (store Store) LockChange(id string) (release func(), ok bool) {
	name := hostCounter
	if id != "" {
		if !domain.YardIDShape(id) {
			return nil, false
		}
		name = id + changedSuffix
	}
	file, err := os.OpenFile(filepath.Join(store.Root, name), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, true
	}
	if err != nil {
		return nil, false
	}
	if unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		file.Close()
		return nil, false
	}
	return func() { file.Close() }, true
}

func (store Store) lock(name string) (release func(), ok bool) {
	lock, err := safefs.OpenLock(filepath.Join(store.Root, name), 0o600)
	if err != nil {
		return nil, false
	}
	now, cancel := context.WithCancel(context.Background())
	cancel()
	if lock.Acquire(now, false, time.Millisecond) != nil {
		lock.Release()
		return nil, false
	}
	return lock.Release, true
}

// Refreshing reports whether a refresh worker holds the lock. It creates
// nothing.
func (store Store) Refreshing() bool {
	file, err := os.OpenFile(filepath.Join(store.Root, refreshLock), os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	return unix.Flock(int(file.Fd()), unix.LOCK_SH|unix.LOCK_NB) != nil
}

// ErrUserManagerUnreachable reports a host whose user service manager is
// absent or refuses connections, so it can hold no refresh timer.
var ErrUserManagerUnreachable = errors.New("user manager unreachable")
