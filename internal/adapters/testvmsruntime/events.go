package testvmsruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Subyard/Subyard/internal/safefs"
)

const (
	BrokerEventSchemaVersion    = 1
	BrokerIncidentSchemaVersion = 1
	BrokerSpoolSchemaVersion    = 1
	maxBrokerEventBytes         = 32 << 10
	maxIncidentBytes            = 2 << 20
	maxSpoolBatchBytes          = 16 << 20
	maxSpoolBatchPayloadBytes   = maxSpoolBatchBytes - 64<<10
	maxSpoolBatchRecords        = 1000
)

var (
	brokerRecordID = regexp.MustCompile(`^[0-9]{20}-[0-9a-f]{16}$`)
	brokerSlotID   = regexp.MustCompile(`^slot-[0-9]{3}$`)
	sshKeyValue    = regexp.MustCompile(`\bssh-(?:ed25519|rsa)\s+[A-Za-z0-9+/=]+`)
	// Match one line at a time, including values cut off by a bounded log read.
	// Keep the delimiters so adjacent text stays outside the replacement on a second pass.
	secretField = regexp.MustCompile(`(?i)\b((?:capability(?:_hash)?|private_key|controller_fingerprint|token|password|secret)[ \t]*=[ \t]*)` +
		`(?:(?P<single>')(?:\\[^\r\n]|[^'\\\r\n])*['\\]?|` +
		`(?P<double>")(?:\\[^\r\n]|[^"\\\r\n])*["\\]?|` +
		`(?P<escaped>\\")(?:\\\\\\[^\r\n]|\\[^"\r\n]|[^"\\\r\n])*(?:\\"|\\?)|` +
		`[^\s,"']+)`)
	secretFieldQuote = "${single}${double}${escaped}"
	secretJSON       = regexp.MustCompile(`(?i)("(?:capability(?:_hash)?|private_key|controller_fingerprint|token|password|secret)"\s*:\s*)"(?:\\.|[^"\\])*"`)
	secretYAML       = regexp.MustCompile(`(?im)^([ \t]*(?:capability(?:_hash)?|private_key|controller_fingerprint|token|password|secret)[ \t]*:[ \t]*).*$`)
	privateKeyPEM    = regexp.MustCompile(`(?s)-----BEGIN [^-]*PRIVATE KEY-----.*?-----END [^-]*PRIVATE KEY-----`)
)

type BrokerEvent struct {
	Allocation         *ResourceAllocation   `json:"allocation,omitempty"`
	Observations       []ResourceObservation `json:"observations,omitempty"`
	agentClientID      string
	SchemaVersion      int           `json:"schema_version"`
	Timestamp          time.Time     `json:"timestamp"`
	EventID            string        `json:"event_id"`
	Sequence           uint64        `json:"sequence"`
	Component          string        `json:"component"`
	Pool               string        `json:"pool"`
	Source             string        `json:"source,omitempty"`
	Kind               string        `json:"kind"`
	SlotID             string        `json:"slot_id,omitempty"`
	ResourceGeneration uint64        `json:"resource_generation,omitempty"`
	LeaseEpoch         uint64        `json:"lease_epoch,omitempty"`
	FromState          SlotState     `json:"from_state,omitempty"`
	ToState            SlotState     `json:"to_state,omitempty"`
	RecoveryAttempt    uint64        `json:"recovery_attempt,omitempty"`
	DurationMS         int64         `json:"duration_ms,omitempty"`
	Error              string        `json:"error,omitempty"`
	IncidentID         string        `json:"incident_id,omitempty"`
	Context            *LeaseContext `json:"context,omitempty"`
	// Typed failure facts for the pool error journal; see journalSteps.
	Step      string `json:"step,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
	Operation string `json:"operation,omitempty"`
	// Loop-protection hold of the slot; see countQuarantine.
	HoldLevel  uint64    `json:"hold_level,omitempty"`
	HoldUntil  time.Time `json:"hold_until,omitzero"`
	HoldReason string    `json:"hold_reason,omitempty"`
}

type CommandEvidence struct {
	Command    string `json:"command"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	Error      string `json:"error,omitempty"`
}

type IncidentArtifact struct {
	SchemaVersion      int               `json:"schema_version"`
	IncidentID         string            `json:"incident_id"`
	CreatedAt          time.Time         `json:"created_at"`
	Source             string            `json:"source,omitempty"`
	SlotID             string            `json:"slot_id"`
	ResourceGeneration uint64            `json:"resource_generation"`
	LeaseEpoch         uint64            `json:"lease_epoch"`
	FailureReason      string            `json:"failure_reason"`
	Context            *LeaseContext     `json:"context,omitempty"`
	Command            *CommandEvidence  `json:"command,omitempty"`
	Diagnostics        map[string]string `json:"diagnostics,omitempty"`
}

type SpoolBatch struct {
	SchemaVersion int                `json:"schema_version"`
	Events        []BrokerEvent      `json:"events,omitempty"`
	Incidents     []IncidentArtifact `json:"incidents,omitempty"`
}

type EventRecorder struct {
	StateDir string
	Source   string
	Now      func() time.Time
}

func (recorder EventRecorder) now() time.Time {
	if recorder.Now != nil {
		return recorder.Now().UTC()
	}
	return time.Now().UTC()
}

func (recorder EventRecorder) spoolRoot() string {
	return filepath.Join(recorder.StateDir, "spool")
}

func (recorder EventRecorder) eventDirectory() string {
	return filepath.Join(recorder.spoolRoot(), "events")
}

func (recorder EventRecorder) incidentDirectory() string {
	return filepath.Join(recorder.spoolRoot(), "incidents")
}

func (recorder EventRecorder) Record(event BrokerEvent) (BrokerEvent, error) {
	if recorder.StateDir == "" {
		return BrokerEvent{}, errors.New("broker event state directory is required")
	}
	event.SchemaVersion = BrokerEventSchemaVersion
	event.Timestamp = recorder.now()
	event.Component = "test-vms-broker"
	event.Pool = "agent-e2e/test-vms"
	event.Source = recorder.Source
	sequence, err := recorder.nextSequence()
	if err != nil {
		return BrokerEvent{}, err
	}
	event.Sequence = sequence
	if event.EventID == "" {
		event.EventID, err = newBrokerRecordID(event.Timestamp)
		if err != nil {
			return BrokerEvent{}, err
		}
	}
	event.redactText()
	if event.Context != nil {
		current := *event.Context
		if err := validateLeaseContext(current); err != nil {
			event.Context = nil
		} else {
			event.Context = &current
		}
	}
	if err := validateBrokerEvent(event); err != nil {
		return BrokerEvent{}, err
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return BrokerEvent{}, err
	}
	payload = append(payload, '\n')
	if len(payload) > maxBrokerEventBytes {
		return BrokerEvent{}, errors.New("broker event exceeds the size limit")
	}
	path := filepath.Join(recorder.eventDirectory(), event.EventID+".json")
	if err := writeImmutableDurable(path, payload, 0o600); err != nil {
		return BrokerEvent{}, err
	}
	if err := recorder.archiveAgentRecord(event.agentClientID, "events", event.EventID, payload); err != nil {
		return BrokerEvent{}, err
	}
	if record, ok := journalRecordFor(event); ok {
		if err := recorder.archiveJournalRecord(record); err != nil {
			return BrokerEvent{}, err
		}
	}
	return event, nil
}

// recordLimited records event unless the same key recorded within interval.
func (recorder EventRecorder) recordLimited(key string, interval time.Duration, event BrokerEvent) (bool, error) {
	if recorder.StateDir == "" {
		return false, errors.New("broker event state directory is required")
	}
	recorded := false
	directory := filepath.Join(recorder.spoolRoot(), "limits")
	err := withFileLock(filepath.Join(directory, ".lock"), func() error {
		path := filepath.Join(directory, key)
		if payload, err := os.ReadFile(path); err == nil {
			last, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(payload)))
			// A clock moved back does not suppress records indefinitely.
			if delta := recorder.now().Sub(last); parseErr == nil && delta >= 0 && delta < interval {
				return nil
			}
		}
		if _, err := recorder.Record(event); err != nil {
			return err
		}
		recorded = true
		return writeAtomicDurable(path, []byte(recorder.now().Format(time.RFC3339Nano)+"\n"), 0o600)
	})
	return recorded, err
}

func (recorder EventRecorder) SaveIncident(
	slot LeaseSlot,
	cause error,
	diagnostics map[string]string,
) (IncidentArtifact, error) {
	if recorder.StateDir == "" {
		return IncidentArtifact{}, errors.New("broker incident state directory is required")
	}
	created := recorder.now()
	incidentID, err := newBrokerRecordID(created)
	if err != nil {
		return IncidentArtifact{}, err
	}
	artifact := IncidentArtifact{
		SchemaVersion:      BrokerIncidentSchemaVersion,
		IncidentID:         incidentID,
		CreatedAt:          created,
		Source:             recorder.Source,
		SlotID:             slot.SlotID,
		ResourceGeneration: slot.ResourceGeneration,
		LeaseEpoch:         slot.LeaseEpoch,
		FailureReason:      redactBrokerText(errorString(cause), 16<<10),
		Context:            leaseContextFromSlot(slot),
		Diagnostics:        make(map[string]string),
	}
	var commandError *CommandError
	if errors.As(cause, &commandError) {
		artifact.Command = &CommandEvidence{
			Command:    redactBrokerText(commandError.Command(), 4096),
			ExitCode:   commandError.ExitCode,
			DurationMS: commandError.Duration.Milliseconds(),
			Error:      redactBrokerText(commandError.Message, 8192),
		}
	}
	for name, value := range diagnostics {
		if !safeIncidentSection(name) {
			continue
		}
		if guestLogTailSection(name) {
			artifact.Diagnostics[name] = redactBrokerLogTail(value)
		} else {
			artifact.Diagnostics[name] = redactBrokerText(value, 256<<10)
		}
	}
	if events := (*vmEventsError)(nil); errors.As(cause, &events) {
		artifact.Diagnostics[builderEventsSection] = redactBrokerText(events.records, 256<<10)
	}
	if failure := (*readinessFailure)(nil); errors.As(cause, &failure) {
		for name, value := range failure.bootDiagnostics {
			artifact.Diagnostics[name] = value
		}
	}
	for name, value := range guestResetSections(cause) {
		artifact.Diagnostics[name] = value
	}
	if err := validateIncidentArtifact(artifact); err != nil {
		return IncidentArtifact{}, err
	}
	payload, err := json.MarshalIndent(artifact, "", "  ")
	if err != nil {
		return IncidentArtifact{}, err
	}
	payload = append(payload, '\n')
	if len(payload) > maxIncidentBytes {
		return IncidentArtifact{}, errors.New("broker incident exceeds the size limit")
	}
	path := filepath.Join(recorder.incidentDirectory(), artifact.IncidentID+".json")
	if err := writeImmutableDurable(path, payload, 0o600); err != nil {
		return IncidentArtifact{}, err
	}
	if agentLogClientID.MatchString(slot.ClientID) {
		agentPayload, err := json.Marshal(agentIncident(artifact, slot.ClientID))
		if err != nil {
			return IncidentArtifact{}, err
		}
		if err := recorder.archiveAgentRecord(slot.ClientID, "incidents", artifact.IncidentID, agentPayload); err != nil {
			return IncidentArtifact{}, err
		}
	}
	return artifact, nil
}

// Sections that keep only their redacted latest 64 KiB. A console ring buffer
// ends with the boot that failed, so its head is the least useful part.
func guestLogTailSection(name string) bool {
	switch name {
	case "vm_1_qmp_log", "vm_2_qmp_log", "vm_1_guest_jobs", "vm_2_guest_jobs",
		"vm_1_guest_journal", "vm_2_guest_journal", "vm_1_console_log", "vm_2_console_log":
		return true
	}
	return false
}

func (recorder EventRecorder) Export() (SpoolBatch, error) {
	batch := SpoolBatch{SchemaVersion: BrokerSpoolSchemaVersion}
	total := 0
	account := func(record any, sourceBytes int) (bool, error) {
		payload, err := json.Marshal(record)
		if err != nil {
			return false, err
		}
		// Redaction can expand short legacy values. Bound both the files read
		// and the encoded batch returned to the sink.
		size := max(sourceBytes, len(payload))
		if size > maxSpoolBatchPayloadBytes {
			return false, errors.New("broker spool export exceeds the size limit")
		}
		if total+size > maxSpoolBatchPayloadBytes {
			return false, nil
		}
		total += size
		return true, nil
	}
exportRecords:
	for _, item := range []struct {
		directory string
		decode    func([]byte) (bool, error)
	}{
		{
			directory: recorder.eventDirectory(),
			decode: func(payload []byte) (bool, error) {
				event, err := decodeStoredBrokerEvent(payload)
				if err != nil {
					return false, err
				}
				ok, err := account(event, len(payload))
				if err != nil || !ok {
					return ok, err
				}
				batch.Events = append(batch.Events, event)
				return true, nil
			},
		},
		{
			directory: recorder.incidentDirectory(),
			decode: func(payload []byte) (bool, error) {
				incident, err := decodeStoredIncidentArtifact(payload)
				if err != nil {
					return false, err
				}
				ok, err := account(incident, len(payload))
				if err != nil || !ok {
					return ok, err
				}
				batch.Incidents = append(batch.Incidents, incident)
				return true, nil
			},
		},
	} {
		entries, err := os.ReadDir(item.directory)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return SpoolBatch{}, err
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			if len(batch.Events)+len(batch.Incidents) >= maxSpoolBatchRecords {
				break exportRecords
			}
			payload, err := os.ReadFile(filepath.Join(item.directory, entry.Name()))
			if err != nil {
				return SpoolBatch{}, err
			}
			if total != 0 && total+len(payload) > maxSpoolBatchPayloadBytes {
				break exportRecords
			}
			if len(payload) > maxSpoolBatchPayloadBytes {
				return SpoolBatch{}, errors.New("broker spool export exceeds the size limit")
			}
			ok, err := item.decode(payload)
			if err != nil {
				return SpoolBatch{}, fmt.Errorf("decode broker spool %s: %w", entry.Name(), err)
			}
			if !ok {
				break exportRecords
			}
		}
	}
	sortBrokerEvents(batch.Events)
	sort.Slice(batch.Incidents, func(i, j int) bool {
		return batch.Incidents[i].IncidentID < batch.Incidents[j].IncidentID
	})
	return batch, nil
}

func (recorder EventRecorder) Ack(eventIDs, incidentIDs []string) error {
	return withFileLock(filepath.Join(recorder.archiveRoot(), ".lock"), func() error {
		if err := recorder.acknowledgeSpool(eventIDs, incidentIDs); err != nil {
			return err
		}
		return recorder.pruneAgentLogs()
	})
}

func (recorder EventRecorder) acknowledgeSpool(eventIDs, incidentIDs []string) error {
	for _, group := range []struct {
		directory string
		ids       []string
	}{
		{directory: recorder.eventDirectory(), ids: eventIDs},
		{directory: recorder.incidentDirectory(), ids: incidentIDs},
	} {
		for _, id := range group.ids {
			if !brokerRecordID.MatchString(id) {
				return fmt.Errorf("invalid broker spool acknowledgement %q", id)
			}
			if err := os.Remove(filepath.Join(group.directory, id+".json")); err != nil &&
				!os.IsNotExist(err) {
				return err
			}
		}
		if len(group.ids) != 0 {
			if err := safefs.SyncDir(group.directory); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

// Stored records may predate the current redactor. Validate the re-sanitized
// copy so export can retain their identities and acknowledge the original files.
func decodeStoredBrokerEvent(payload []byte) (BrokerEvent, error) {
	var event BrokerEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return BrokerEvent{}, err
	}
	event.redactText()
	return event, validateBrokerEvent(event)
}

func decodeStoredIncidentArtifact(payload []byte) (IncidentArtifact, error) {
	var incident IncidentArtifact
	if err := json.Unmarshal(payload, &incident); err != nil {
		return IncidentArtifact{}, err
	}
	incident.redactText()
	return incident, validateIncidentArtifact(incident)
}

func (event *BrokerEvent) redactText() {
	event.Error = redactBrokerText(event.Error, 8192)
}

func (incident *IncidentArtifact) redactText() {
	incident.FailureReason = redactBrokerText(incident.FailureReason, 16<<10)
	if incident.Command != nil {
		incident.Command.Command = redactBrokerText(incident.Command.Command, 4096)
		incident.Command.Error = redactBrokerText(incident.Command.Error, 8192)
	}
	for name, value := range incident.Diagnostics {
		incident.Diagnostics[name] = redactBrokerText(value, 256<<10)
	}
}

func validateBrokerEvent(event BrokerEvent) error {
	if !schemaInMigrationWindow(event.SchemaVersion, BrokerEventSchemaVersion) {
		return errors.New("unsupported broker event schema")
	}
	if event.Timestamp.IsZero() || !brokerRecordID.MatchString(event.EventID) {
		return errors.New("invalid broker event identity")
	}
	if event.Sequence == 0 {
		return errors.New("invalid broker event sequence")
	}
	if event.Component != "test-vms-broker" || event.Pool != "agent-e2e/test-vms" {
		return errors.New("invalid broker event source")
	}
	if !safeEventKind(event.Kind) || !safeLeaseText(event.Source, 96) ||
		(event.SlotID != "" && !brokerSlotID.MatchString(event.SlotID)) {
		return errors.New("invalid broker event fields")
	}
	if event.IncidentID != "" && !brokerRecordID.MatchString(event.IncidentID) {
		return errors.New("invalid broker incident reference")
	}
	if !closedValue(event.Step, journalSteps) || !closedValue(event.Outcome, journalOutcomes) ||
		!closedValue(event.Operation, journalOperations) || !closedValue(event.HoldReason, holdReasons) {
		return errors.New("invalid broker event failure facts")
	}
	if event.Context != nil && validateLeaseContext(*event.Context) != nil {
		return errors.New("invalid broker event attribution")
	}
	if event.Allocation != nil {
		allocation := event.Allocation
		if allocation.SlotID != event.SlotID || allocation.ResourceGeneration != event.ResourceGeneration || allocation.LeaseEpoch != event.LeaseEpoch || allocation.Environment == nil || allocation.Environment.Validate() != nil || (allocation.Context != nil && validateLeaseContext(*allocation.Context) != nil) {
			return errors.New("invalid resource allocation observation")
		}
	}
	if len(event.Observations) > 2 {
		return errors.New("too many resource observations")
	}
	for _, sample := range event.Observations {
		if sample.SlotID != event.SlotID || sample.ResourceGeneration != event.ResourceGeneration || sample.LeaseEpoch != event.LeaseEpoch || sample.SourceTime.IsZero() || (sample.Selector != "1" && sample.Selector != "2") || (sample.Phase != "baseline" && sample.Phase != "pre_stop" && sample.Phase != "periodic") || (sample.Accounting != "" && sample.Accounting != "qemu-process-and-threads") || sample.FinalComplete || len(sample.CounterGeneration) > 64 || !safeLeaseText(sample.CounterGeneration, 64) || len(sample.BootID) > 64 || !safeLeaseText(sample.BootID, 64) || len(sample.Missing) > 11 {
			return errors.New("invalid resource counter observation")
		}
		for _, field := range sample.Missing {
			switch field {
			case "cpu_ns", "memory_bytes", "memory_peak_bytes", "swap_bytes", "io_read_bytes", "io_write_bytes", "io_read_ops", "io_write_ops", "rss_bytes", "pss_bytes", "rss_peak_bytes":
			default:
				return errors.New("invalid missing resource counter")
			}
		}
	}
	if event.Error != redactBrokerText(event.Error, 8192) {
		return errors.New("unredacted broker event error")
	}
	return nil
}

func validateIncidentArtifact(artifact IncidentArtifact) error {
	if !schemaInMigrationWindow(artifact.SchemaVersion, BrokerIncidentSchemaVersion) ||
		!brokerRecordID.MatchString(artifact.IncidentID) ||
		artifact.CreatedAt.IsZero() ||
		!brokerSlotID.MatchString(artifact.SlotID) {
		return errors.New("invalid broker incident identity")
	}
	if !safeLeaseText(artifact.Source, 96) ||
		artifact.FailureReason != redactBrokerText(artifact.FailureReason, 16<<10) {
		return errors.New("invalid broker incident fields")
	}
	if artifact.Context != nil && validateLeaseContext(*artifact.Context) != nil {
		return errors.New("invalid broker incident attribution")
	}
	if artifact.Command != nil {
		if artifact.Command.Command != redactBrokerText(artifact.Command.Command, 4096) ||
			artifact.Command.Error != redactBrokerText(artifact.Command.Error, 8192) {
			return errors.New("unredacted broker command evidence")
		}
	}
	for name, value := range artifact.Diagnostics {
		if !safeIncidentSection(name) || value != redactBrokerText(value, 256<<10) {
			return errors.New("invalid broker incident diagnostics")
		}
	}
	return nil
}

func validateSpoolBatch(batch SpoolBatch) error {
	if !schemaInMigrationWindow(batch.SchemaVersion, BrokerSpoolSchemaVersion) {
		return errors.New("unsupported broker spool schema")
	}
	if len(batch.Events)+len(batch.Incidents) > maxSpoolBatchRecords {
		return errors.New("broker spool batch has too many records")
	}
	for _, event := range batch.Events {
		if err := validateBrokerEvent(event); err != nil {
			return err
		}
	}
	for _, incident := range batch.Incidents {
		if err := validateIncidentArtifact(incident); err != nil {
			return err
		}
	}
	payload, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	if len(payload) > maxSpoolBatchBytes {
		return errors.New("broker spool batch exceeds the size limit")
	}
	return nil
}

func safeEventKind(value string) bool {
	if value == "" || len(value) > 80 {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z') &&
			!(character >= '0' && character <= '9') &&
			character != '.' && character != '-' && character != '_' {
			return false
		}
	}
	return true
}

func safeIncidentSection(value string) bool {
	if value == "" || len(value) > 80 {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z') &&
			!(character >= '0' && character <= '9') &&
			character != '.' && character != '-' && character != '_' {
			return false
		}
	}
	return true
}

func newBrokerRecordID(now time.Time) (string, error) {
	token, err := randomToken(8)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%020d-%s", now.UTC().UnixNano(), token), nil
}

func (recorder EventRecorder) nextSequence() (uint64, error) {
	path := filepath.Join(recorder.spoolRoot(), "sequence")
	var result uint64
	err := withFileLock(filepath.Join(recorder.spoolRoot(), ".record.lock"), func() error {
		payload, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		current := uint64(0)
		if len(strings.TrimSpace(string(payload))) != 0 {
			current, err = strconv.ParseUint(strings.TrimSpace(string(payload)), 10, 64)
			if err != nil {
				return errors.New("invalid broker event sequence state")
			}
		}
		if current == ^uint64(0) {
			return errors.New("broker event sequence exhausted")
		}
		result = current + 1
		return writeAtomicDurable(
			path,
			[]byte(strconv.FormatUint(result, 10)+"\n"),
			0o600,
		)
	})
	return result, err
}

func sortBrokerEvents(events []BrokerEvent) {
	sort.Slice(events, func(i, j int) bool {
		if !events[i].Timestamp.Equal(events[j].Timestamp) {
			return events[i].Timestamp.Before(events[j].Timestamp)
		}
		if events[i].Source != events[j].Source {
			return events[i].Source < events[j].Source
		}
		if events[i].Sequence != events[j].Sequence {
			return events[i].Sequence < events[j].Sequence
		}
		return events[i].EventID < events[j].EventID
	})
}

func leaseContextFromSlot(slot LeaseSlot) *LeaseContext {
	schema := LeaseAttributionSchemaV1
	yard := slot.Yard
	if yard != "" || slot.Checkout == "" {
		schema = LeaseAttributionSchemaVersion
		if yard == "" {
			yard = "unknown"
		}
	}
	context := LeaseContext{
		SchemaVersion: schema,
		Yard:          yard,
		Project:       slot.Project,
		Checkout:      slot.Checkout,
		Run:           slot.Run,
		Purpose:       slot.Purpose,
	}
	if validateLeaseContext(context) != nil {
		return nil
	}
	return &context
}

func errorString(err error) string {
	if err == nil {
		return "unknown broker failure"
	}
	return err.Error()
}

func redactBrokerText(value string, maximum int) string {
	value = sanitizeBrokerText(value)
	if len(value) > maximum {
		for !utf8.RuneStart(value[maximum]) {
			maximum--
		}
		value = value[:maximum]
	}
	return value
}

// consoleTailOmitted starts a log tail that redactBrokerLogTail cut.
const consoleTailOmitted = "[earlier log omitted]\n"

func redactBrokerLogTail(value string) string {
	// Redact complete input before slicing: a private key can cross the tail boundary.
	value = sanitizeBrokerText(value)
	const maximum = 64 << 10
	const omitted = consoleTailOmitted
	if len(value) <= maximum {
		return value
	}
	start := len(value) - (maximum - len(omitted))
	for !utf8.RuneStart(value[start]) {
		start++
	}
	return omitted + value[start:]
}

func sanitizeBrokerText(value string) string {
	value = strings.ReplaceAll(value, "\x00", "")
	value = strings.Map(func(character rune) rune {
		if character == '\n' || character == '\t' {
			return character
		}
		if character < 0x20 || character == 0x7f {
			return -1
		}
		return character
	}, value)
	value = sshKeyValue.ReplaceAllString(value, "ssh-key [redacted]")
	value = secretField.ReplaceAllString(value, "$1"+secretFieldQuote+"[redacted]"+secretFieldQuote)
	value = secretJSON.ReplaceAllString(value, `${1}"[redacted]"`)
	value = secretYAML.ReplaceAllString(value, "${1}[redacted]")
	value = privateKeyPEM.ReplaceAllString(value, "private-key [redacted]")
	return value
}

func writeImmutableDurable(path string, payload []byte, mode os.FileMode) error {
	return writeImmutableOwned(path, payload, mode, nil, nil)
}

func writeImmutableOwned(path string, payload []byte, mode os.FileMode, owner *safefs.Ownership, equivalent func([]byte) bool) error {
	file, err := safefs.OpenRegular(path)
	if err == nil {
		return compareImmutable(file, payload, owner, false, equivalent)
	}
	if !os.IsNotExist(err) {
		return err
	}
	err = safefs.WriteFile(path, payload, safefs.Options{
		Mode: mode, Owner: owner, ParentMode: 0o700, NoReplace: true,
		TempPattern: "." + filepath.Base(path) + ".*",
	})
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	file, err = safefs.OpenRegular(path)
	if err != nil {
		return errors.New("immutable broker record already exists with different contents")
	}
	return compareImmutable(file, payload, owner, true, equivalent)
}

func compareImmutable(file *os.File, payload []byte, owner *safefs.Ownership, collision bool, equivalent func([]byte) bool) error {
	defer file.Close()
	current, err := io.ReadAll(file)
	if err != nil && !collision {
		return err
	}
	if err != nil || (!bytes.Equal(current, payload) && (equivalent == nil || !equivalent(current))) {
		return errors.New("immutable broker record already exists with different contents")
	}
	if owner != nil {
		// Adopt matching records left by an older writer that set the group after publish.
		if err := file.Chown(owner.UID, owner.GID); err != nil {
			return err
		}
	}
	return safefs.SyncDir(filepath.Dir(file.Name()))
}

func withFileLock(path string, operation func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock, err := safefs.Lock(context.Background(), path, false, 0)
	if err != nil {
		return err
	}
	defer lock.Release()
	return operation()
}
