package audit

import (
	"errors"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
)

const (
	ServiceHistorySchema    = "yard.service-history.v1"
	ServiceHistoryRetention = 30
	// ServiceLiveWorkLimit bounds the live work kept with one event.
	ServiceLiveWorkLimit  = 64
	maxServiceRecordBytes = 32 << 10
)

// ServiceEvent is one thing the owner did to a profile infrastructure service
// runtime. "update" is an in-place release update that was declined or failed
// before it changed the runtime; earlier releases recorded each "recreate".
// LiveWork lists the work it interrupted or kept.
type ServiceEvent struct {
	SchemaVersion string `json:"schema"`
	EventID       string `json:"eventId"`
	OperationID   string `json:"operationId"`
	Service       string `json:"service"`
	Yard          string `json:"yard"`
	// YardID is the service yard's stable ID, which the next release records;
	// this release reads it and keeps matching by name.
	YardID          string            `json:"yardId,omitempty"`
	Action          string            `json:"action"`
	Reason          string            `json:"reason"`
	Status          string            `json:"status"`
	ErrorCode       string            `json:"errorCode,omitempty"`
	TargetRelease   string            `json:"targetRelease,omitempty"`
	At              time.Time         `json:"at"`
	LiveWork        []ServiceLiveWork `json:"liveWork"`
	OmittedLiveWork int               `json:"omittedLiveWork,omitempty"`
}

// ServiceLiveWork is one item of a service's live work. Yard, when set, is the
// yard the item belongs to, and YardID its stable ID when the owner knows it;
// publication shows the item only to that yard, by ID when both sides have
// one and by name otherwise, so a renamed yard keeps its items.
type ServiceLiveWork struct {
	Kind  string `json:"kind"`
	ID    string `json:"id"`
	State string `json:"state"`
	Yard  string `json:"yard,omitempty"`
	// YardID is the item's yard stable ID, which the next release records.
	YardID string `json:"yardId,omitempty"`
}

// ServiceHistory keeps the newest service events under logs/services of the
// Subyard data home. Only the owner writes it.
type ServiceHistory struct {
	Home string
	Now  func() time.Time
}

// Record stores event with a new ID and the current time.
func (history ServiceHistory) Record(event ServiceEvent) error {
	if history.Home == "" {
		return errors.New("service history home is required")
	}
	id, err := newUpdateAttemptID()
	if err != nil {
		return err
	}
	event.SchemaVersion, event.EventID, event.At = ServiceHistorySchema, "event-"+id[len("attempt-"):], history.now()
	if event.LiveWork == nil {
		event.LiveWork = []ServiceLiveWork{}
	}
	if !validServiceEvent(event) {
		return errors.New("service history record is invalid")
	}
	return history.store().write(event)
}

// Read returns the newest events first, at most limit of them.
func (history ServiceHistory) Read(limit int) ([]ServiceEvent, error) {
	return history.store().read(limit)
}

func (history ServiceHistory) store() attemptStore[ServiceEvent] {
	return attemptStore[ServiceEvent]{
		home: history.Home, label: "service history",
		directory: "services", lock: ".services.lock", temp: ".service-*.tmp",
		retention: ServiceHistoryRetention, maxBytes: maxServiceRecordBytes,
		identity: func(event ServiceEvent) (string, time.Time) { return event.EventID, event.At },
		valid:    validServiceEvent,
	}
}

func (history ServiceHistory) now() time.Time {
	if history.Now != nil {
		return history.Now().UTC()
	}
	return time.Now().UTC()
}

func validServiceEvent(event ServiceEvent) bool {
	if event.SchemaVersion != ServiceHistorySchema || !safeHistoryID(event.EventID) || !safeHistoryID(event.OperationID) ||
		!domain.SafeName(event.Service) || !domain.SafeName(event.Yard) || event.YardID != "" && !domain.YardIDShape(event.YardID) || event.At.IsZero() ||
		event.Action != "recreate" && event.Action != "update" || event.Reason != "release-update" ||
		len(event.LiveWork) > ServiceLiveWorkLimit || event.OmittedLiveWork < 0 || event.LiveWork == nil {
		return false
	}
	switch event.Status {
	case "success", "failure", "declined":
	default:
		return false
	}
	if event.ErrorCode != "" && !safeHistoryToken(event.ErrorCode) ||
		event.TargetRelease != "" && !safeHistoryID(event.TargetRelease) {
		return false
	}
	for _, item := range event.LiveWork {
		if !ValidLiveWork(item) {
			return false
		}
	}
	return true
}

// ValidLiveWork applies the token rule that publication shares with the guest
// reader to one live work item.
func ValidLiveWork(item ServiceLiveWork) bool {
	return safeHistoryToken(item.Kind) && safeHistoryToken(item.ID) && safeHistoryToken(item.State) &&
		(item.Yard == "" || domain.SafeName(item.Yard)) && (item.YardID == "" || domain.YardIDShape(item.YardID))
}
