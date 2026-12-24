package profile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Setting is a profile-owned scalar configuration declaration. It deliberately
// mirrors the public catalog fields without importing the config package.
type Setting struct {
	Name string `json:"name"`
	// Summary is one English line for operators. It stays optional because
	// retained manifests of older releases do not have it.
	Summary      string       `json:"summary,omitempty"`
	Type         string       `json:"type"`
	Scopes       []string     `json:"scopes"`
	Application  string       `json:"application"`
	Optional     bool         `json:"optional,omitempty"`
	Minimum      int          `json:"minimum,omitempty"`
	Maximum      int          `json:"maximum,omitempty"`
	Default      *string      `json:"default,omitempty"`
	DefaultFrom  *PortDefault `json:"default_from,omitempty"`
	Syncable     bool         `json:"syncable,omitempty"`
	HostListener bool         `json:"host_listener,omitempty"`
	Enum         []string     `json:"enum,omitempty"`
}

type RuntimeHook struct {
	ActivationID string `json:"activation_id"`
	Handler      string `json:"handler"`
	Custody      bool   `json:"custody,omitempty"`
	// FailureScope "yard" declares that a typed failure of this hook affects only
	// its yard and may wait for that yard's init. Absent means blocking.
	FailureScope         string   `json:"failure_scope,omitempty"`
	ProjectsChangedHooks []string `json:"projects_changed_hooks,omitempty"`
	// Format numbers the runtime's installed state format; absent is
	// DefaultRuntimeFormat. PreparesRollbackTo names the one earlier format the
	// handler converts its state to through rollback-observe and rollback-apply,
	// before a rollback to a release whose runtime has that format.
	Format             RuntimeFormat `json:"format,omitempty"`
	PreparesRollbackTo RuntimeFormat `json:"prepares_rollback_to,omitempty"`
	// MigratesFrom names the earlier format the handler's reconcile converts
	// installed state from, after an update from a release with that format. A
	// frozen fixture tests/fixtures/runtime-format-N* proves the conversion.
	MigratesFrom RuntimeFormat `json:"migrates_from,omitempty"`
	// ObservesStopped runs observe for a stopped yard too. Its observation
	// stays deferred and may only disclose what waits for the yard's next init.
	ObservesStopped bool `json:"observes_stopped,omitempty"`
	// InertForOlderReleases declares that this runtime's installed state is
	// harmless to a release without a runtime of that activation ID: rollback
	// to such a release leaves the state in place, unused, instead of refusing.
	InertForOlderReleases bool `json:"inert_for_older_releases,omitempty"`
}

// RuntimeFormat is a declared runtime state format. A declaration is a
// positive integer; zero means the field is absent.
type RuntimeFormat int

func (format *RuntimeFormat) UnmarshalJSON(data []byte) error {
	var value int
	if string(data) == "null" || json.Unmarshal(data, &value) != nil || value < 1 {
		return errors.New("runtime format must be a positive integer")
	}
	*format = RuntimeFormat(value)
	return nil
}

// DefaultRuntimeFormat is the format of a runtime that declares none, which
// includes every runtime of releases up to v0.30.
const DefaultRuntimeFormat RuntimeFormat = 1

// EffectiveFormat is the declared format, or DefaultRuntimeFormat.
func (hook RuntimeHook) EffectiveFormat() RuntimeFormat {
	if hook.Format == 0 {
		return DefaultRuntimeFormat
	}
	return hook.Format
}

// FailureScopeYard is the only declarable failure scope: a typed hook failure
// that leaves its yard pending configuration until `yard -Y NAME init`.
const FailureScopeYard = "yard"

type GuestEnvironmentHook struct {
	Handler string `json:"handler"`
}

func (definition *Definition) validateExecutable(path string) error {
	resolved, err := definition.ExecutablePath(path)
	if err == nil {
		definition.validationInputs = append(definition.validationInputs, resolved)
	}
	return err
}

// ExecutablePath revalidates a profile hook and keeps updater-pinned directory
// descriptors intact. Ordinary roots and all descendants must remain real paths.
func (definition Definition) ExecutablePath(path string) (string, error) {
	return definition.sourcePath(path, true)
}

func (definition Definition) sourcePath(path string, executable bool) (string, error) {
	if definition.Root == "" {
		return "", errors.New("profile root is unavailable")
	}
	if !relative(path) {
		return "", errors.New("handler path escapes profile")
	}
	root, err := packageDirectory(definition.Root)
	if err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	current := root
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("handler path must not traverse symlinks")
		}
		if current != filepath.Join(root, path) && !info.IsDir() {
			return "", errors.New("handler parent must be a directory")
		}
	}
	info, err := os.Lstat(current)
	resolved, resolveErr := filepath.EvalSymlinks(current)
	if err != nil || resolveErr != nil || !info.Mode().IsRegular() || (executable && info.Mode().Perm()&0o111 == 0) || resolved != filepath.Join(resolvedRoot, path) {
		return "", errors.New("handler must be an executable regular file within profile root")
	}
	return current, nil
}

var profileDescriptorRoot = regexp.MustCompile(`^/proc/[1-9][0-9]*/fd/(0|[1-9][0-9]*)/`)

var pinnedRepositoryRoot = regexp.MustCompile(`^/proc/(self|[1-9][0-9]*)/fd/(0|[1-9][0-9]*)$`)

// ReadExecutable shares the runtime hook's validation before reading guest hooks.
func (definition Definition) ReadExecutable(path string) ([]byte, error) {
	current, err := definition.ExecutablePath(path)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(current)
}
