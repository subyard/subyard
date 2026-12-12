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
	"slices"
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
	// A secret-named key and its = or :. There is no value grammar; see maskBrokerSecrets.
	secretKey = regexp.MustCompile(`(?i)(?:capability(?:_hash)?|private_key|controller_fingerprint|token|password|secret)[A-Za-z0-9_]*[\\"']*\s*[=:]`)
	// An unterminated block, for example in a bounded read, is removed to the end.
	privateKeyPEM = regexp.MustCompile(`(?s)-----BEGIN [^-]*PRIVATE KEY-----(?:.*?-----END [^-]*PRIVATE KEY-----|.*)`)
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
		FailureReason:      errorString(cause),
		Context:            leaseContextFromSlot(slot),
		Diagnostics:        make(map[string]string),
	}
	var commandError *CommandError
	if errors.As(cause, &commandError) {
		artifact.Command = &CommandEvidence{
			Command:    commandError.Command(),
			ExitCode:   commandError.ExitCode,
			DurationMS: commandError.Duration.Milliseconds(),
			Error:      commandError.Message,
		}
	}
	for name, value := range diagnostics {
		if !safeIncidentSection(name) {
			continue
		}
		artifact.Diagnostics[name] = value
	}
	if events := (*vmEventsError)(nil); errors.As(cause, &events) {
		artifact.Diagnostics[builderEventsSection] = events.records
	}
	if failure := (*readinessFailure)(nil); errors.As(cause, &failure) {
		for name, value := range failure.bootDiagnostics {
			artifact.Diagnostics[name] = value
		}
	}
	for name, value := range guestResetSections(cause) {
		artifact.Diagnostics[name] = value
	}
	artifact.redactText()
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
exportRecords:
	for _, item := range []struct {
		directory string
		decode    func([]byte) error
	}{
		{
			directory: recorder.eventDirectory(),
			decode: func(payload []byte) error {
				var event BrokerEvent
				if err := json.Unmarshal(payload, &event); err != nil {
					return err
				}
				if err := validateBrokerEvent(event); err != nil {
					return err
				}
				batch.Events = append(batch.Events, event)
				return nil
			},
		},
		{
			directory: recorder.incidentDirectory(),
			decode: func(payload []byte) error {
				var incident IncidentArtifact
				if err := json.Unmarshal(payload, &incident); err != nil {
					return err
				}
				if err := validateIncidentArtifact(incident); err != nil {
					return err
				}
				batch.Incidents = append(batch.Incidents, incident)
				return nil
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
			total += len(payload)
			if err := item.decode(payload); err != nil {
				return SpoolBatch{}, fmt.Errorf("decode broker spool %s: %w", entry.Name(), err)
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
	// The writer redacts; readers check only bounds, so records written under an
	// earlier rule stay readable until they expire.
	if !boundedBrokerText(event.Error, 8192) {
		return errors.New("invalid broker event error")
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
		!boundedBrokerText(artifact.FailureReason, 16<<10) {
		return errors.New("invalid broker incident fields")
	}
	if artifact.Context != nil && validateLeaseContext(*artifact.Context) != nil {
		return errors.New("invalid broker incident attribution")
	}
	if artifact.Command != nil {
		if !boundedBrokerText(artifact.Command.Command, 4096) || !boundedBrokerText(artifact.Command.Error, 8192) {
			return errors.New("invalid broker command evidence")
		}
	}
	for name, value := range artifact.Diagnostics {
		if !safeIncidentSection(name) || !boundedBrokerText(value, 256<<10) {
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

// redactText is the write choke point for event text: it runs on the complete
// decoded text before the record is bounded, stored or archived.
func (event *BrokerEvent) redactText() {
	event.Source = redactBrokerText(event.Source, 96)
	event.Error = redactBrokerText(event.Error, 8192)
	event.Context = redactLeaseContext(event.Context)
	event.FromState, event.ToState = SlotState(redactLabel(string(event.FromState))), SlotState(redactLabel(string(event.ToState)))
	if event.Allocation != nil {
		allocation := *event.Allocation
		allocation.State = SlotState(redactLabel(string(allocation.State)))
		allocation.Context = redactLeaseContext(allocation.Context)
		event.Allocation = &allocation
	}
	if event.Observations != nil {
		observations := slices.Clone(event.Observations)
		for index := range observations {
			sample := &observations[index]
			sample.State = SlotState(redactLabel(string(sample.State)))
			sample.BootID, sample.CounterGeneration = redactLabel(sample.BootID), redactLabel(sample.CounterGeneration)
		}
		event.Observations = observations
	}
}

// redactLabel replaces a caller-supplied label the redaction rule would change;
// labels cannot hold the masked form.
func redactLabel(value string) string {
	if value != "" && sanitizeBrokerText(value) != value {
		return "redacted"
	}
	return value
}

// redactLeaseContext copies caller-supplied attribution and redacts each label.
func redactLeaseContext(context *LeaseContext) *LeaseContext {
	if context == nil {
		return nil
	}
	redacted := *context
	for _, label := range []*string{&redacted.Yard, &redacted.Project, &redacted.Checkout, &redacted.Run, &redacted.Purpose} {
		*label = redactLabel(*label)
	}
	return &redacted
}

// redactText is the write choke point for incident text, diagnostics assembled
// from boot captures and guest resets included.
func (incident *IncidentArtifact) redactText() {
	incident.Source = redactBrokerText(incident.Source, 96)
	incident.Context = redactLeaseContext(incident.Context)
	incident.FailureReason = redactBrokerText(incident.FailureReason, 16<<10)
	if incident.Command != nil {
		incident.Command.Command = redactBrokerText(incident.Command.Command, 4096)
		incident.Command.Error = redactBrokerText(incident.Command.Error, 8192)
	}
	for name, value := range incident.Diagnostics {
		if guestLogTailSection(name) {
			incident.Diagnostics[name] = redactBrokerLogTail(value)
		} else {
			incident.Diagnostics[name] = redactBrokerText(value, 256<<10)
		}
	}
}

// boundedBrokerText reports whether stored text fits its limit and carries no
// control characters other than newline and tab.
func boundedBrokerText(value string, maximum int) bool {
	return len(value) <= maximum && !strings.ContainsFunc(value, func(character rune) bool {
		return character != '\n' && character != '\t' && (character < 0x20 || character == 0x7f)
	})
}

func redactBrokerText(value string, maximum int) string {
	value = sanitizeBrokerText(value)
	if len(value) > maximum {
		for maximum > 0 && !utf8.RuneStart(value[maximum]) {
			maximum--
		}
		value = value[:maximum]
	}
	return value
}

// lineAlignedTail drops the first line of a raw tail that was cut, so a value
// whose key was cut off is not kept. A key on an earlier line whose value
// continues on the next line, or a private key whose header was cut, is outside
// this guarantee; see sanitizeBrokerText.
func lineAlignedTail(value string, cut bool) string {
	if !cut {
		return value
	}
	if index := strings.IndexByte(value, '\n'); index >= 0 {
		return value[index+1:]
	}
	return ""
}

// redactedTail keeps at most maximum bytes of the end of the redacted value.
func redactedTail(value string, maximum int) string {
	value = sanitizeBrokerText(value)
	if len(value) <= maximum {
		return value
	}
	start := len(value) - maximum
	for start < len(value) && !utf8.RuneStart(value[start]) {
		start++
	}
	return value[start:]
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

// sanitizeBrokerText removes secrets that reach broker diagnostics by accident:
// private-key blocks, the value after a secret-named key and SSH key blobs.
// Its records are readable only by the operator (0600/0640 files) and, in CI,
// by the disposable test yard's diagnostics artifact. Outside its guarantee:
// values cut from their key by a line-aligned cut before redaction (the guest
// log script's tail -n and tail -c, the newest monitor stderr window), contrived
// control-character or NUL input between a key and its value, and overlapping
// SSH key matches such as "ssh-rsa ssh-ed25519 <blob>".
func sanitizeBrokerText(value string) string {
	// Control characters can separate an SSH key type from its blob, so match
	// the original text first and again after they are removed.
	value = maskBrokerSecrets(value)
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
	return maskBrokerSecrets(value)
}

// maskBrokerSecrets finds every private key, secret-named key value and SSH key
// in the same text and replaces the union of their spans, so one replacement
// cannot hide the evidence another rule needs. A key's value is the rest of its
// line, or the next non-blank line when that line is empty; quoting, escaping
// and JSON or YAML rendering cannot end it early.
func maskBrokerSecrets(value string) string {
	type span struct {
		start, end int
		marker     string
	}
	// Each rule's matches are already ordered by start; merge the three lists
	// instead of sorting, preferring the earlier rule at an equal start.
	rules := make([][]span, 3)
	for _, match := range privateKeyPEM.FindAllStringIndex(value, -1) {
		rules[0] = append(rules[0], span{match[0], match[1], "private-key [redacted]"})
	}
	for _, match := range sshKeyValue.FindAllStringIndex(value, -1) {
		rules[1] = append(rules[1], span{match[0], match[1], "ssh-key [redacted]"})
	}
	// Values start in increasing order and the blank runs before them do not
	// overlap, so reusing the last line end keeps one scan per line.
	lineEnd := -1
	for _, match := range secretKey.FindAllStringIndex(value, -1) {
		start := len(value) - len(strings.TrimLeft(value[match[1]:], " \t\n\r\f\v"))
		if start > lineEnd {
			lineEnd = len(value)
			if index := strings.IndexByte(value[start:], '\n'); index >= 0 {
				lineEnd = start + index
			}
		}
		rules[2] = append(rules[2], span{match[1], lineEnd, "[redacted]"})
	}
	spans := make([]span, 0, len(rules[0])+len(rules[1])+len(rules[2]))
	for {
		next := -1
		for rule := range rules {
			if len(rules[rule]) != 0 && (next < 0 || rules[rule][0].start < rules[next][0].start) {
				next = rule
			}
		}
		if next < 0 {
			break
		}
		spans, rules[next] = append(spans, rules[next][0]), rules[next][1:]
	}
	if len(spans) == 0 {
		return value
	}
	var text strings.Builder
	position := 0
	for index := 0; index < len(spans); {
		current := spans[index]
		for index++; index < len(spans) && spans[index].start < current.end; index++ {
			current.end = max(current.end, spans[index].end)
		}
		text.WriteString(value[position:current.start] + current.marker)
		position = current.end
	}
	return text.String() + value[position:]
}

// maxRedactStreamBytes bounds the CI diagnostics the redact verb reads.
const maxRedactStreamBytes = 64 << 20

// RunRedactStream writes the broker redaction of its whole input. It writes
// nothing and fails when the input cannot be read completely.
func RunRedactStream(input io.Reader, output io.Writer) int {
	payload, err := io.ReadAll(io.LimitReader(input, maxRedactStreamBytes+1))
	if err != nil || len(payload) > maxRedactStreamBytes {
		return 1
	}
	if _, err := io.WriteString(output, sanitizeBrokerText(string(payload))); err != nil {
		return 1
	}
	return 0
}

func writeImmutableDurable(path string, payload []byte, mode os.FileMode) error {
	return writeImmutableOwned(path, payload, mode, nil)
}

func writeImmutableOwned(path string, payload []byte, mode os.FileMode, owner *safefs.Ownership) error {
	file, err := safefs.OpenRegular(path)
	if err == nil {
		return compareImmutable(file, payload, owner, false)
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
	return compareImmutable(file, payload, owner, true)
}

func compareImmutable(file *os.File, payload []byte, owner *safefs.Ownership, collision bool) error {
	defer file.Close()
	current, err := io.ReadAll(file)
	if err != nil && !collision {
		return err
	}
	if err != nil || !bytes.Equal(current, payload) {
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
