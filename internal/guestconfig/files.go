// Package guestconfig is the vocabulary of the config files Subyard writes in a
// yard: consent tokens, one observed file, its refusals and their report.
package guestconfig

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// A consent token names the exact guest bytes a refresh may replace:
// TokenAbsent, or "sha256:" and the hex digest of the destination's bytes. An
// unreadable destination has no token, so every write to it refuses.
const (
	TokenAbsent     = "absent"
	TokenUnreadable = "unreadable"
)

// Problem is the closed cause of a file a refresh cannot assess or write.
type Problem string

const (
	// ProblemChanged is a write that found its destination changed since the
	// token it compared with was observed.
	ProblemChanged Problem = "changed"
	// ProblemUnownedInvalid is a structured document that is not valid and
	// that Subyard does not own: the operator corrects or removes it.
	ProblemUnownedInvalid Problem = "unowned-invalid"
	// ProblemUnassessed is a completed guest observation that assessed
	// nothing, such as one over a broken Subyard baseline.
	ProblemUnassessed Problem = "unassessed"
)

var tokenPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ValidToken reports a token a writer may compare with.
func ValidToken(token string) bool { return token == TokenAbsent || tokenPattern.MatchString(token) }

// PayloadToken is the token of exact bytes.
func PayloadToken(payload []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(payload))
}

// Desired is one guest config file a refresh writes; Format is "" for raw bytes.
type Desired struct {
	Label, Destination, Format string
	Payload                    []byte
}

// File is the one observation of a guest config file, and after a refused
// write the file as that write left it.
type File struct {
	Label, Destination string
	// Token is the consent token of the observed bytes, or TokenUnreadable.
	Token     string
	Converged bool
	// Fingerprint is a structured file's observed fingerprint.
	Fingerprint string
	// Problem is why a refresh cannot assess or write the file, if it cannot.
	Problem Problem
}

// State is the file's one state: converged, drift, unreadable, or its Problem.
func (file File) State() string {
	switch {
	case file.Problem != "":
		return string(file.Problem)
	case file.Token == TokenUnreadable:
		return "unreadable"
	case file.Converged:
		return "converged"
	}
	return "drift"
}

// Assess is the file's fact in the materialized fingerprint.
func (file File) Assess(desired config.DesiredMaterializedArtifact) (config.MaterializedArtifactAssessment, error) {
	observed := config.MaterializationObservation{ExitCode: 1}
	if digest, ok := strings.CutPrefix(file.Token, "sha256:"); ok && desired.OwnedFormat == "" {
		observed = config.MaterializationObservation{Output: []byte(digest + "  " + desired.Destination + "\n")}
	}
	if desired.OwnedFormat != "" {
		observed = config.MaterializationObservation{Fingerprint: file.Fingerprint, OwnedConverged: file.Converged}
	}
	assessed, err := config.AssessMaterializedArtifact(desired, observed)
	assessed.Converged = assessed.Converged && file.State() == "converged"
	return assessed, err
}

// ValidDestination refuses a path outside the developer's home.
func ValidDestination(developer, destination string) error {
	home := "/home/" + developer
	if !domain.SafeName(developer) || path.Clean(destination) != destination || !strings.HasPrefix(destination, home+"/") {
		return errors.New("guest config destination leaves the developer home")
	}
	return nil
}

// FileRefusal is a guest config file of one yard that a refresh does not
// replace, with the operator's next step.
type FileRefusal struct {
	Yard string
	File File
}

// Refusals are the files of one yard that a refresh does not replace, in order.
func Refusals(yard string, files []File) []error {
	var refusals []error
	for _, file := range files {
		if state := file.State(); state != "converged" && state != "drift" {
			refusals = append(refusals, FileRefusal{Yard: yard, File: file})
		}
	}
	return refusals
}

// Error names the file and its next step; ActivationDiagnostic also names the yard.
func (refusal FileRefusal) Error() string {
	message, next := refusal.describe()
	return message + "; next: " + next
}

func (refusal FileRefusal) ActivationDiagnostic() (string, string) {
	message, next := refusal.describe()
	return "yard " + refusal.Yard + ": " + message, next
}

// describe renders only the yard, the destination and the state, so a refusal
// relayed from a child renders as the writer's own.
func (refusal FileRefusal) describe() (string, string) {
	file := refusal.File
	// The step is the command that refreshes the config set.
	step := domain.RenderAction(domain.Action{Verb: domain.VerbConfigApply, Yard: refusal.Yard})
	switch file.State() {
	case "unreadable":
		return file.Destination + " is not a readable regular file; it was kept",
			"replace it with a regular file or remove it, then run " + step
	case "changed":
		return file.Destination + " changed after its refresh was planned; the guest's file was kept", "run " + step
	case string(ProblemUnownedInvalid):
		return file.Destination + " is not a valid document and Subyard does not own it; it was kept",
			"correct or remove it in the yard, then run " + step
	}
	// Nothing the operator does to the file is known to help: only a retry.
	return file.Destination + " could not be assessed; it was kept", "run " + step
}

// MaxRefusalReport bounds the refusal report an init --configs child relays;
// a larger one is not a report.
const MaxRefusalReport = 64 << 10

type refusalReport struct {
	Files []reportedFile `json:"files"`
}

type reportedFile struct {
	Destination string `json:"destination"`
	State       string `json:"state"`
}

// EncodeRefusals is the report of a refresh that failed only with file
// refusals: each file's destination and state, and no text. Any
// other failure has no report.
func EncodeRefusals(err error) []byte {
	refusals, ok := FileRefusals(err)
	if !ok {
		return nil
	}
	report := refusalReport{Files: make([]reportedFile, len(refusals))}
	for index, refusal := range refusals {
		report.Files[index] = reportedFile{refusal.File.Destination, refusal.File.State()}
	}
	payload, err := json.Marshal(report)
	if err != nil || len(payload) > MaxRefusalReport {
		return nil
	}
	return payload
}

// FileRefusals are the file refusals of err, in order, and true only when err
// consists of nothing else.
func FileRefusals(err error) ([]FileRefusal, bool) {
	if refusal, ok := err.(FileRefusal); ok {
		return []FileRefusal{refusal}, true
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return nil, false
	}
	var refusals []FileRefusal
	for _, cause := range joined.Unwrap() {
		files, ok := FileRefusals(cause)
		if !ok {
			return nil, false
		}
		refusals = append(refusals, files...)
	}
	return refusals, len(refusals) != 0
}

// DecodeRefusals are the file refusals of yard that a child's report names.
// A report that is empty, too large, malformed, with a destination outside a
// developer home or a state outside the vocabulary relays nothing.
func DecodeRefusals(yard string, payload []byte) []error {
	if len(payload) == 0 || len(payload) > MaxRefusalReport {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var report refusalReport
	if decoder.Decode(&report) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil
	}
	refusals := make([]error, 0, len(report.Files))
	for _, reported := range report.Files {
		file := File{Destination: reported.Destination}
		switch reported.State {
		case TokenUnreadable:
			file.Token = TokenUnreadable
		case string(ProblemChanged), string(ProblemUnownedInvalid), string(ProblemUnassessed):
			file.Problem = Problem(reported.State)
		default:
			return nil
		}
		developer, _, _ := strings.Cut(strings.TrimPrefix(file.Destination, "/home/"), "/")
		if ValidDestination(developer, file.Destination) != nil {
			return nil
		}
		refusals = append(refusals, FileRefusal{Yard: yard, File: file})
	}
	return refusals
}
