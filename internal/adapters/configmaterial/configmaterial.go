package configmaterial

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestconfig"
	"github.com/Subyard/Subyard/internal/ports"
)

const (
	ModeObserve = "observe"
	ModeApply   = "apply"
	// ModeApplyInstalled applies for an installed-view repair: it refuses a
	// document whose ownership a retirement released, whatever its content.
	ModeApplyInstalled = "apply-installed"
	// ModeAssessAdopt permits creation or verifies existing managed fields against
	// protected ownership evidence or exact recognized pre-baseline templates,
	// without writing.
	ModeAssessAdopt = "assess-adopt"
	// ModeAssessRetire reports whether ownership has already been released and
	// rejects missing, stale, or unproven ownership receipts without changing state.
	// Changed applied owned fields or a missing document report a pending release.
	ModeAssessRetire = "assess-retire"
	// ModeRetire removes only the unchanged, previously applied owned fields.
	// When applied owned fields changed or the document is missing, it releases
	// ownership and leaves the document unchanged. Both retirement modes ignore payload and preserve
	// the destination document.
	ModeRetire = "retire"

	guestStateRoot = "/var/lib/subyard/config-materialization"

	maxReleasedPointers     = 256
	maxReleasedPointerBytes = 512
)

//go:embed guest_json.py
var guestJSONProgram string

//go:embed guest_cas.py
var guestCASProgram string

// Tomli-W 1.2.0, unmodified upstream writer; see TOMLI_W_LICENSE.
//
//go:embed tomli_w.py
var guestTOMLWriter string

//go:embed TOMLI_W_LICENSE
var guestTOMLWriterLicense string

type JSONObservation struct {
	Converged   bool   `json:"converged"`
	Adoptable   bool   `json:"adoptable,omitempty"`
	Fingerprint string `json:"fingerprint"`
	// Release names why retirement releases ownership without changing the
	// document: ReleaseChanged or ReleaseMissingDocument. Empty otherwise.
	Release string `json:"release,omitempty"`
	// ReleasedCount counts the owned field pointers that such a release leaves
	// in place. The guest's pointer list is guest text and is not kept.
	ReleasedCount int `json:"released_count,omitempty"`
	// Raw is an observation's consent token of the destination's exact bytes,
	// or TokenUnreadable; adoption and retirement assessments omit it.
	Raw string `json:"raw,omitempty"`
}

const (
	// ReleaseChanged releases owned fields that changed after apply.
	ReleaseChanged = "changed"
	// ReleaseMissingDocument releases ownership of a document that no longer exists.
	ReleaseMissingDocument = "missing-document"
)

type Observation = JSONObservation

// UnownedInvalidDestination recognizes only the writer's explicit ownership refusal.
func UnownedInvalidDestination(stderr []byte, format string) bool {
	return bytes.HasPrefix(stderr, []byte("config materialization: unowned-invalid-destination-v1 "+strings.ToUpper(format)+";"))
}

func ParseObservation(payload []byte) (Observation, error) {
	return ParseJSONObservation(payload)
}

// Request builds a read-only or retirement request; ApplyRequest builds an apply.
func Request(format, mode, developer, destination string, uid int, payload []byte, legacyTemplates ...[]byte) (ports.InstanceExecRequest, error) {
	if uid <= 0 {
		uid = 1000
	}
	return materializationRequest(format, mode, developer, destination, uid, payload,
		guestStateRoot, 0, "/home/"+developer, "", legacyTemplates...)
}

// ApplyRequest applies only over the destination bytes the consent token names.
func ApplyRequest(format, mode, developer, destination string, uid int, payload []byte, expect string) (ports.InstanceExecRequest, error) {
	if uid <= 0 {
		uid = 1000
	}
	return materializationRequest(format, mode, developer, destination, uid, payload,
		guestStateRoot, 0, "/home/"+developer, expect)
}

func materializationRequest(format, mode, developer, destination string, uid int, payload []byte, stateRoot string, stateUID int, allowedHome, expect string, legacyTemplates ...[]byte) (ports.InstanceExecRequest, error) {
	if mode != ModeObserve && mode != ModeApply && mode != ModeApplyInstalled && mode != ModeAssessAdopt && mode != ModeAssessRetire && mode != ModeRetire {
		return ports.InstanceExecRequest{}, errors.New("invalid JSON materialization mode")
	}
	if apply := mode == ModeApply || mode == ModeApplyInstalled; apply != (expect != "") || apply && !guestconfig.ValidToken(expect) {
		return ports.InstanceExecRequest{}, errors.New("structured configuration apply needs exactly one consent token")
	}
	if !domain.SafeName(developer) || uid <= 0 {
		return ports.InstanceExecRequest{}, errors.New("invalid JSON materialization identity")
	}
	cleanHome := filepath.Clean(allowedHome)
	cleanDestination := filepath.Clean(destination)
	if !filepath.IsAbs(cleanHome) || !filepath.IsAbs(cleanDestination) ||
		cleanDestination == cleanHome ||
		!strings.HasPrefix(cleanDestination, cleanHome+string(filepath.Separator)) ||
		cleanDestination != destination {
		return ports.InstanceExecRequest{}, errors.New("invalid JSON materialization destination")
	}
	if mode == ModeAssessRetire || mode == ModeRetire {
		payload = []byte(`{}`)
		if format == "toml" {
			payload = nil
		}
	}
	digest, err := guestconfig.DesiredDigestFor(format, payload)
	if err != nil {
		return ports.InstanceExecRequest{}, err
	}
	program := guestCASProgram + strings.ReplaceAll(guestJSONProgram, "@STATE_ROOT@", stateRoot)
	program = strings.ReplaceAll(program, "@STATE_UID@", fmt.Sprint(stateUID))
	program = strings.ReplaceAll(program, "@FORMAT@", format)
	if len(legacyTemplates) != 0 {
		templates := make([]string, 0, len(legacyTemplates))
		for _, template := range legacyTemplates {
			templates = append(templates, string(template))
		}
		encoded, _ := json.Marshal(templates)
		program = "LEGACY_TEMPLATES = " + string(encoded) + "\n" + program
	}
	if format == "toml" {
		// Execute the embedded, self-contained writer in its own namespace so its
		// helpers cannot collide with ownership or validation functions.
		licensedWriter := "# " + strings.ReplaceAll(guestTOMLWriterLicense, "\n", "\n# ") + "\n" + guestTOMLWriter
		writer, _ := json.Marshal(licensedWriter)
		program = "_toml_writer = {}\nexec(" + string(writer) + ", _toml_writer)\n" + program
	}
	return ports.InstanceExecRequest{
		Command: []string{
			"python3", "-B", "-c", program,
			mode, developer, cleanDestination, fmt.Sprint(uid), digest, cleanHome,
			fmt.Sprintf("%x", sha256.Sum256(payload)), expect,
		},
		Stdin: payload,
	}, nil
}

// wireObservation is the guest writer's report. Its strings are validated
// here: the fingerprint is hex, the release is a fixed value, raw is a
// consent token and the released pointers are guest text whose count alone
// is returned.
type wireObservation struct {
	Converged     *bool    `json:"converged"`
	Adoptable     bool     `json:"adoptable,omitempty"`
	Fingerprint   string   `json:"fingerprint"`
	Release       string   `json:"release,omitempty"`
	Released      []string `json:"released,omitempty"`
	ReleasedCount int      `json:"released_count,omitempty"`
	Raw           string   `json:"raw,omitempty"`
}

func ParseJSONObservation(payload []byte) (JSONObservation, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var encoded wireObservation
	if err := decoder.Decode(&encoded); err != nil {
		return JSONObservation{}, errors.New("invalid JSON materialization observation")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF ||
		encoded.Converged == nil || len(encoded.Fingerprint) != sha256.Size*2 {
		return JSONObservation{}, errors.New("invalid JSON materialization observation")
	}
	if _, err := hex.DecodeString(encoded.Fingerprint); err != nil {
		return JSONObservation{}, errors.New("invalid JSON materialization observation")
	}
	if !validReleasedPointers(encoded.Released) || encoded.ReleasedCount < 0 ||
		len(encoded.Released) != 0 && len(encoded.Released) != encoded.ReleasedCount ||
		encoded.Release != "" && encoded.Release != ReleaseChanged && encoded.Release != ReleaseMissingDocument ||
		encoded.Raw != "" && !guestconfig.ValidToken(encoded.Raw) && encoded.Raw != guestconfig.TokenUnreadable {
		return JSONObservation{}, errors.New("invalid JSON materialization observation")
	}
	return JSONObservation{Converged: *encoded.Converged, Adoptable: encoded.Adoptable, Fingerprint: encoded.Fingerprint,
		Release: encoded.Release, ReleasedCount: encoded.ReleasedCount, Raw: encoded.Raw}, nil
}

// Released pointers must be a bounded, sorted, unique list of printable JSON pointers.
func validReleasedPointers(pointers []string) bool {
	if len(pointers) > maxReleasedPointers {
		return false
	}
	for index, pointer := range pointers {
		if len(pointer) < 2 || len(pointer) > maxReleasedPointerBytes || pointer[0] != '/' || !utf8.ValidString(pointer) ||
			strings.ContainsFunc(pointer, unicode.IsControl) || index > 0 && pointers[index-1] >= pointer {
			return false
		}
	}
	return true
}
