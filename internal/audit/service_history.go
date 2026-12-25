package audit

import (
	"errors"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
)

const (
	ServiceHistorySchema    = "yard.service-updates.v1"
	ServiceHistoryRetention = 30
	maxServiceRecordBytes   = 32 << 10
)

// ServiceEvent is an in-place release update of a profile infrastructure
// service runtime that failed before it changed the runtime.
type ServiceEvent struct {
	SchemaVersion string `json:"schema"`
	EventID       string `json:"eventId"`
	OperationID   string `json:"operationId"`
	Service       string `json:"service"`
	Yard          string `json:"yard"`
	// YardID is the service yard's stable ID, which survives a rename.
	YardID        string    `json:"yardId,omitempty"`
	ErrorCode     string    `json:"errorCode"`
	TargetRelease string    `json:"targetRelease"`
	At            time.Time `json:"at"`
}

// ServiceHistory keeps the newest service events under logs/service-updates of
// the Subyard data home. Only the owner writes it. Releases up to 0.42 keep
// events of another form in logs/services and refuse the whole history over one
// they do not know, so neither side reads the other's.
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
		directory: "service-updates", lock: ".service-updates.lock", temp: ".service-update-*.tmp",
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
	return event.SchemaVersion == ServiceHistorySchema && safeHistoryID(event.EventID) && safeHistoryID(event.OperationID) &&
		domain.SafeName(event.Service) && domain.SafeName(event.Yard) && (event.YardID == "" || domain.YardIDShape(event.YardID)) &&
		safeHistoryToken(event.ErrorCode) && safeHistoryID(event.TargetRelease) && !event.At.IsZero()
}
