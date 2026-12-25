package reconcileruntime

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Subyard/Subyard/internal/childwork"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

const (
	profileRuntimeOutputLimit  = 64 << 10
	profileRuntimeObserveLimit = profile.ReadinessTimeout
	profileRuntimeApplyLimit   = 2 * time.Minute
)

var profileRuntimeDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

var profileFailureLocation = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_-]{0,63}\.py):([1-9][0-9]{0,5})$`)

// Only a closed error class and a source-owned basename/line cross readiness.
// Arbitrary stderr, exception messages, paths and configuration remain private.
func profileFailureDetail(definition profile.Definition, stderr []byte) string {
	const prefix = "subyard-profile-observation-diagnostic-v1 "
	var detail string
	count := 0
	for _, line := range bytes.Split(stderr, []byte{'\n'}) {
		if !bytes.HasPrefix(line, []byte(strings.TrimSpace(prefix))) {
			continue
		}
		count++
		if !bytes.HasPrefix(line, []byte(prefix)) {
			return ""
		}
		fields := strings.Split(strings.TrimPrefix(string(line), prefix), " ")
		if len(fields) != 2 || !slices.Contains([]string{"OSError", "PermissionError", "FileNotFoundError", "FileExistsError", "NotADirectoryError", "IsADirectoryError", "BlockingIOError", "TimeoutError", "ValueError", "KeyError", "TimeoutExpired", "CalledProcessError", "SubprocessError", "UnicodeDecodeError", "JSONDecodeError"}, fields[0]) {
			return ""
		}
		location := profileFailureLocation.FindStringSubmatch(fields[1])
		if location == nil {
			return ""
		}
		number, err := strconv.Atoi(location[2])
		if err != nil || strconv.Itoa(number) != location[2] {
			return ""
		}
		info, err := os.Lstat(filepath.Join(definition.Root, location[1]))
		if err != nil || !info.Mode().IsRegular() {
			return ""
		}
		detail = " (" + fields[0] + " at " + fields[1] + ")"
	}
	if count != 1 {
		return ""
	}
	return detail
}

func (runtime Runtime) profileRuntimeObservationFailure(definition profile.Definition, cause error, stderr []byte) error {
	failure := runtime.profileObservationFailure(definition.Runtime.ActivationID, "", cause).(*integrationLifecycleError)
	failure.message += profileFailureDetail(definition, stderr)
	failure.retry = "run yard config paths"
	if domain.SafeName(definition.Name) && domain.SafeName(runtime.Yard.YardName) {
		failure.retry = "run yard -Y " + runtime.Yard.YardName + " config paths"
	}
	if message, retry, ok := publicOwnerRefusal(stderr); ok {
		failure.message, failure.retry = message, retry
	}
	return failure
}

// publicOwnerRefusal is the one explicitly public owner refusal in a hook's
// stderr. Only it may add a path and executable step; exception text and
// ordinary stderr remain private.
func publicOwnerRefusal(stderr []byte) (message, retry string, ok bool) {
	const prefix = "subyard-profile-observation-refusal-v1 "
	var records []string
	for _, line := range strings.Split(string(stderr), "\n") {
		if strings.HasPrefix(line, prefix) {
			records = append(records, strings.TrimPrefix(line, prefix))
		}
	}
	if len(records) != 1 || len(records[0]) > 2048 {
		return "", "", false
	}
	var record struct {
		Message string `json:"message"`
		Retry   string `json:"retry"`
	}
	decoder := json.NewDecoder(strings.NewReader(records[0]))
	decoder.DisallowUnknownFields()
	valid := func(value string) bool {
		if value == "" || len(value) > 480 {
			return false
		}
		for _, r := range value {
			if unicode.IsControl(r) {
				return false
			}
		}
		return true
	}
	var tail any
	if decoder.Decode(&record) != nil || decoder.Decode(&tail) != io.EOF || !valid(record.Message) || !valid(record.Retry) || !strings.HasPrefix(record.Retry, "run ") {
		return "", "", false
	}
	return record.Message, record.Retry, true
}

// A runtime hook may state one short plan consequence of applying a stale contract.
const profileRuntimeConsequenceBytes = 200

var profileRuntimeConsequence = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ,;:._()'/-]*$`)

// A runtime hook may name one short host command its stale apply runs through sudo.
const profileRuntimeRootCommandWords = 8

var profileRuntimeRootCommandWord = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@%+=:,._/-]{0,127}$`)

func (runtime Runtime) profileObservationFailure(owner, reason string, cause error) error {
	if reason == "" {
		reason = "unclassified"
		var exit *exec.ExitError
		switch {
		case errors.Is(cause, context.Canceled):
			reason = "cancelled"
		case errors.Is(cause, context.DeadlineExceeded):
			reason = "deadline"
		case errors.Is(cause, os.ErrPermission):
			reason = "permission-denied"
		case errors.Is(cause, os.ErrNotExist):
			reason = "command-not-found"
		case errors.As(cause, &exit):
			reason = fmt.Sprintf("native-exit-%d", exit.ExitCode())
		}
	}
	yard := runtime.Yard.YardName
	if len(owner) > 63 || !domain.SafeID(owner) {
		owner = "unknown"
	}
	if len(yard) > 63 || !domain.SafeName(yard) {
		yard = "unknown"
	}
	return &integrationLifecycleError{cause: cause, message: fmt.Sprintf("yard %s: profile %s observation failed (%s)", yard, owner, reason), retry: "run yard update --check"}
}

func (runtime Runtime) ObserveProfileRuntimes(ctx context.Context) (map[string]ports.RuntimeObservation, error) {
	definitions, err := runtime.profileRuntimeDefinitions()
	if err != nil {
		return nil, err
	}
	return runtime.observeProfileRuntimes(ctx, definitions)
}

// ObserveProfileRuntimeDiagnostics opts into the current owners' read-only
// diagnostic extension. Ordinary activation retains its historical wire shape.
func (runtime Runtime) ObserveProfileRuntimeDiagnostics(ctx context.Context) (map[string]ports.RuntimeObservation, error) {
	runtime.profileDiagnostics = true
	return runtime.ObserveProfileRuntimes(ctx)
}

// ObserveProfileRuntime narrows native observation to one declared owner. A
// retained-release admission check must not invoke unrelated profile hooks.
func (runtime Runtime) ObserveProfileRuntime(ctx context.Context, id string) (ports.RuntimeObservation, error) {
	definitions, err := runtime.profileRuntimeDefinitions()
	if err != nil {
		return ports.RuntimeObservation{}, err
	}
	for _, definition := range definitions {
		if definition.Runtime.ActivationID == id {
			if ports.LocalInstallationAbsent(runtime.Incus) {
				return ports.RuntimeObservation{State: ports.RuntimeStateAbsent}, nil
			}
			observations, err := runtime.observeProfileRuntimes(ctx, []profile.Definition{definition})
			return observations[id], err
		}
	}
	return ports.RuntimeObservation{}, errors.New("profile runtime owner is unavailable")
}

// ProfileRuntimeObservation observes one profile runtime afresh. An Incus that
// cannot be reached (not installed, not running or not yet permitted) leaves the
// runtime deferred, as profile runtime planning does: it was not observed.
func (runtime Runtime) ProfileRuntimeObservation(ctx context.Context, activationID string) (ports.RuntimeObservation, error) {
	definitions, err := runtime.profileRuntimeDefinitions()
	if err != nil {
		return ports.RuntimeObservation{}, err
	}
	for _, definition := range definitions {
		if definition.Runtime == nil || definition.Runtime.ActivationID != activationID {
			continue
		}
		observations, err := runtime.observeProfileRuntimes(ctx, []profile.Definition{definition})
		if err != nil {
			if runtime.nativeObservationUnavailable(err) {
				return ports.RuntimeObservation{State: ports.RuntimeStateDeferred}, nil
			}
			return ports.RuntimeObservation{}, err
		}
		return observations[activationID], nil
	}
	return ports.RuntimeObservation{State: ports.RuntimeStateAbsent}, nil
}

// profileRuntimeActions names one observe/apply pair of the runtime hook
// protocol. Rollback preparation uses the same output contract and checks.
type profileRuntimeActions struct{ observe, apply, name string }

var (
	profileRuntimeRefresh  = profileRuntimeActions{observe: "observe", apply: "apply", name: "profile runtime refresh"}
	profileRuntimeRollback = profileRuntimeActions{observe: "rollback-observe", apply: "rollback-apply", name: "profile runtime rollback preparation"}
)

// ObserveProfileRuntimeRollback runs one declared owner's read-only
// rollback-observe: how its installed state relates to the format it prepares
// for rollback. A missing or stopped yard is absent or deferred, as for observe.
func (runtime Runtime) ObserveProfileRuntimeRollback(ctx context.Context, id string) (ports.RuntimeObservation, error) {
	definition, err := runtime.rollbackRuntimeDefinition(id)
	if err != nil {
		return ports.RuntimeObservation{}, err
	}
	if ports.LocalInstallationAbsent(runtime.Incus) {
		return ports.RuntimeObservation{State: ports.RuntimeStateAbsent}, nil
	}
	observations, err := runtime.observeProfileRuntimesWith(ctx, []profile.Definition{definition}, profileRuntimeRollback.observe)
	return observations[id], err
}

// ApplyProfileRuntimeRollback converts one owner's state to its prepared
// rollback format, with the assessment, result and verification checks of
// apply. The confirmed consequence is part of the assessment.
func (runtime Runtime) ApplyProfileRuntimeRollback(ctx context.Context, id, operationID, actual, desired, consequence string) error {
	definition, err := runtime.rollbackRuntimeDefinition(id)
	if err != nil {
		return err
	}
	return runtime.applyProfileRuntimeWith(ctx, definition, profileRuntimeRollback, operationID, actual, desired, &consequence)
}

func (runtime Runtime) rollbackRuntimeDefinition(id string) (profile.Definition, error) {
	definitions, err := runtime.profileRuntimeDefinitions()
	if err != nil {
		return profile.Definition{}, err
	}
	for _, definition := range definitions {
		if definition.Runtime.ActivationID == id {
			if definition.Runtime.PreparesRollbackTo == 0 {
				return profile.Definition{}, fmt.Errorf("profile runtime %s prepares no rollback format", id)
			}
			return definition, nil
		}
	}
	return profile.Definition{}, errors.New("profile runtime owner is unavailable")
}

func (runtime Runtime) observeProfileRuntimes(
	ctx context.Context,
	definitions []profile.Definition,
) (map[string]ports.RuntimeObservation, error) {
	return runtime.observeProfileRuntimesWith(ctx, definitions, profileRuntimeRefresh.observe)
}

func (runtime Runtime) observeProfileRuntimesWith(
	ctx context.Context,
	definitions []profile.Definition,
	action string,
) (map[string]ports.RuntimeObservation, error) {
	observations := make(map[string]ports.RuntimeObservation, len(definitions))
	if len(definitions) == 0 {
		return observations, nil
	}
	if runtime.Incus == nil {
		return nil, errors.New("profile runtime observation requires Incus")
	}
	instance, err := runtime.Incus.Instance(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName)
	if err != nil {
		if errors.Is(err, ports.ErrInstanceNotFound) {
			for _, definition := range definitions {
				observations[definition.Runtime.ActivationID] = ports.RuntimeObservation{State: ports.RuntimeStateAbsent}
			}
			return observations, nil
		}
		return nil, fmt.Errorf("inspect yard for profile runtimes: %w", err)
	}
	// A guest that init never provisioned has no installed profile runtime and
	// may lack what the handlers need; like a stopped yard it is not observed.
	never, err := runtime.guestNeverProvisioned(ctx, instance)
	if err != nil {
		return nil, fmt.Errorf("inspect yard for profile runtimes: %w", err)
	}
	// Nothing is installed to prepare for rollback in a never-provisioned guest.
	if never && action == profileRuntimeRollback.observe {
		for _, definition := range definitions {
			observations[definition.Runtime.ActivationID] = ports.RuntimeObservation{State: ports.RuntimeStateAbsent}
		}
		return observations, nil
	}
	// A stopped yard is deferred; a runtime that observes stopped yards may
	// disclose what waits for the yard's next init.
	stopped := strings.EqualFold(instance.Status, "stopped")
	if stopped || never {
		observed := definitions[:0:0]
		for _, definition := range definitions {
			if stopped && !never && definition.Runtime.ObservesStopped && action == profileRuntimeRefresh.observe {
				observed = append(observed, definition)
				continue
			}
			observations[definition.Runtime.ActivationID] = ports.RuntimeObservation{State: ports.RuntimeStateDeferred}
		}
		definitions = observed
	} else if !strings.EqualFold(instance.Status, "running") {
		return nil, fmt.Errorf("cannot inspect profile runtimes while yard state is %q", instance.Status)
	}
	outputs := make([][]byte, len(definitions))
	diagnostics := make([][]byte, len(definitions))
	failures := make([]error, len(definitions))
	slots := make(chan struct{}, 3)
	var workers sync.WaitGroup
	for index, definition := range definitions {
		slots <- struct{}{}
		workers.Go(func() {
			defer func() { <-slots }()
			outputs[index], diagnostics[index], failures[index] = runtime.runProfileRuntimeHandler(ctx, definition, action)
		})
	}
	workers.Wait()
	// Every read-only native process has finished before decoding in declaration
	// order. Errors never leave sibling observations running into later effects.
	var refusals []error
	for index, definition := range definitions {
		if failures[index] != nil {
			// Not every handler needs jq, so only a failed one is about it.
			if err := runtime.requireJQ(); err != nil {
				refusals = append(refusals, err)
				continue
			}
			refusals = append(refusals, runtime.profileRuntimeObservationFailure(definition, failures[index], diagnostics[index]))
			continue
		}
		observation, err := decodeProfileRuntimeObservation(outputs[index])
		if err != nil {
			refusals = append(refusals, runtime.profileObservationFailure(definition.Runtime.ActivationID, "invalid-schema", err))
			continue
		}
		if observation.Diagnostics != nil && !runtime.profileDiagnostics {
			refusals = append(refusals, runtime.profileObservationFailure(definition.Runtime.ActivationID, "invalid-schema", errors.New("unexpected runtime diagnostics")))
			continue
		}
		// A stopped yard stays deferred, as for runtimes that do not observe it;
		// absent only says the runtime has nothing to disclose for it.
		if stopped && observation.State == ports.RuntimeStateAbsent {
			observation = ports.RuntimeObservation{State: ports.RuntimeStateDeferred}
		}
		if stopped && observation.State != ports.RuntimeStateDeferred {
			refusals = append(refusals, runtime.profileObservationFailure(definition.Runtime.ActivationID, "invalid-schema", errors.New("a stopped yard's runtime observation is not deferred")))
			continue
		}
		observations[definition.Runtime.ActivationID] = observation
	}
	return observations, domain.CollectRefusals(refusals...)
}

func (runtime Runtime) ApplyProfileRuntime(
	ctx context.Context,
	activationID, operationID, actual, desired string,
) error {
	if !domain.SafeID(operationID) {
		return errors.New("profile runtime refresh requires a valid operation ID")
	}
	definitions, err := runtime.profileRuntimeDefinitions()
	if err != nil {
		return err
	}
	var selected *profile.Definition
	for index := range definitions {
		if definitions[index].Runtime.ActivationID == activationID {
			selected = &definitions[index]
			break
		}
	}
	if selected == nil {
		return fmt.Errorf("unknown profile runtime activation ID %q", activationID)
	}
	return runtime.applyProfileRuntime(ctx, *selected, operationID, actual, desired)
}

func (runtime Runtime) applyProfileRuntimes(ctx context.Context) error {
	if err := runtime.CheckProfileRuntimePlan(ctx); err != nil {
		return err
	}
	runtime.resolveProfileRuntimePlan()
	definitions, err := runtime.profileRuntimeDefinitions()
	if err != nil {
		return err
	}
	observations, err := runtime.observeProfileRuntimes(ctx, definitions)
	if err != nil {
		return err
	}
	operationID := runtime.environmentValue("SUBYARD_OPERATION_ID")
	for _, definition := range definitions {
		observation := observations[definition.Runtime.ActivationID]
		switch observation.State {
		case ports.RuntimeStateAbsent, ports.RuntimeStateCurrent:
			continue
		case ports.RuntimeStateDeferred:
			runtime.reportProfileRuntimeDeferred(definition.Runtime.ActivationID, observation)
			continue
		case ports.RuntimeStateStale:
		default:
			return fmt.Errorf("invalid profile runtime state %q for %s", observation.State, definition.Runtime.ActivationID)
		}
		if observation.RootCommand != "" {
			if err := runtime.authorizeRoot(ctx, "run "+observation.RootCommand); err != nil {
				return err
			}
		}
		if err := runtime.applyProfileRuntime(ctx, definition, operationID, observation.Actual, observation.Desired); err != nil {
			return fmt.Errorf("apply profile runtime %s: %w", definition.Runtime.ActivationID, err)
		}
	}
	return nil
}

func (runtime Runtime) applyProfileRuntime(
	ctx context.Context,
	definition profile.Definition,
	operationID, actual, desired string,
) error {
	return runtime.applyProfileRuntimeWith(ctx, definition, profileRuntimeRefresh, operationID, actual, desired, nil)
}

func (runtime Runtime) applyProfileRuntimeWith(
	ctx context.Context,
	definition profile.Definition,
	actions profileRuntimeActions,
	operationID, actual, desired string,
	consequence *string,
) error {
	if !domain.SafeID(operationID) {
		return errors.New(actions.name + " requires a valid operation ID")
	}
	observations, err := runtime.observeProfileRuntimesWith(ctx, []profile.Definition{definition}, actions.observe)
	if err != nil {
		return err
	}
	observation := observations[definition.Runtime.ActivationID]
	if observation.State == ports.RuntimeStateCurrent && observation.Actual == desired && observation.Desired == desired {
		return nil
	}
	if observation.State != ports.RuntimeStateStale || observation.Actual != actual || observation.Desired != desired ||
		consequence != nil && observation.Consequence != *consequence {
		return fmt.Errorf("%w: profile runtime assessment changed before apply", domain.ErrPlanStale)
	}
	nonce, err := profileRuntimeDiagnosticNonce()
	if err != nil {
		return err
	}
	environment := append(slices.Clone(runtime.Environment), profileRuntimeNonceVariable+"="+nonce)
	stdout, stderr, err := runtime.runShippedHandler(ctx, definition, definition.Runtime.Handler, environment, profileRuntimeApplyLimit, actions.apply, operationID, actual, desired)
	if err != nil {
		// Rollback hook stderr stays private, as an observation's does: only
		// the owner's parsed public refusal and the generic failure show.
		if actions == profileRuntimeRollback {
			if message, retry, ok := publicOwnerRefusal(stderr); ok {
				return &integrationLifecycleError{cause: err, message: message, retry: retry}
			}
			return runtime.profileRuntimeApplyFailure(definition, err, stderr, nonce)
		}
		if runtime.Stderr != nil && len(stderr) != 0 {
			_, _ = runtime.Stderr.Write(stderr)
		}
		return runtime.profileRuntimeApplyFailure(definition, err, stderr, nonce)
	}
	applied, err := decodeProfileRuntimeObservation(stdout)
	if err != nil {
		return fmt.Errorf("validate profile runtime apply result: %w", err)
	}
	if applied.State != ports.RuntimeStateCurrent || applied.Actual != desired || applied.Desired != desired {
		return errors.New(actions.name + " did not produce the expected contract")
	}
	verified, err := runtime.observeProfileRuntimesWith(ctx, []profile.Definition{definition}, actions.observe)
	if err != nil {
		return fmt.Errorf("verify %s: %w", actions.name, err)
	}
	result := verified[definition.Runtime.ActivationID]
	if result.State != ports.RuntimeStateCurrent || result.Actual != desired || result.Desired != desired {
		return errors.New(actions.name + " did not retain the expected contract")
	}
	return nil
}

// Runtime hooks share the lifecycle reason vocabulary and add yard-local: a
// failure of an apply or verify that affects only its yard.
var profileRuntimeDiagnosticProtocol = func() nativeDiagnosticProtocol {
	reasons := maps.Clone(lifecycleReasons)
	reasons["yard-local"] = "yard-local failure; yard init repeats the same apply"
	return nativeDiagnosticProtocol{name: "subyard-profile-runtime-diagnostic-v1", reasons: reasons, effectOnly: map[string]bool{"yard-local": true}}
}()

// ProfileRuntimeYardFailure is a typed failure of a runtime that declares the
// yard failure scope. The handler failed its own apply or verify and reported
// exactly one yard-local record; yard init repeats the same apply. Cancellation,
// timeouts, output overflow, verification by the core and undeclared owners
// never produce it.
type ProfileRuntimeYardFailure struct {
	Yard, ActivationID, Phase string
	cause                     error
}

func (failure *ProfileRuntimeYardFailure) Error() string {
	return fmt.Sprintf("profile runtime %s %s failed in yard %s: %v", failure.ActivationID, failure.Phase, failure.Yard, failure.cause)
}

func (failure *ProfileRuntimeYardFailure) Unwrap() error { return failure.cause }

// profileRuntimeNonceVariable names the per-apply nonce that opens a typed
// record. The handler must not pass it to guests or other relayed output.
const profileRuntimeNonceVariable = "SUBYARD_PROFILE_RUNTIME_DIAGNOSTIC_NONCE"

func profileRuntimeDiagnosticNonce() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func (runtime Runtime) profileRuntimeApplyFailure(definition profile.Definition, cause error, stderr []byte, nonce string) error {
	var exit *exec.ExitError
	if definition.Runtime == nil || definition.Runtime.FailureScope != profile.FailureScopeYard || !errors.As(cause, &exit) ||
		errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) || !domain.SafeName(runtime.Yard.YardName) {
		return cause
	}
	protocol := profileRuntimeDiagnosticProtocol
	protocol.nonce = nonce
	phase, reason := protocol.failure(stderr, "apply")
	if reason != "yard-local" {
		return cause
	}
	return &ProfileRuntimeYardFailure{Yard: runtime.Yard.YardName, ActivationID: definition.Runtime.ActivationID, Phase: phase, cause: cause}
}

func (runtime Runtime) profileRuntimeDefinitions() ([]profile.Definition, error) {
	definitions, err := runtime.profileDefinitions()
	if err != nil {
		return nil, err
	}
	result := make([]profile.Definition, 0, len(definitions))
	for _, definition := range definitions {
		if definition.Runtime != nil {
			result = append(result, definition)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Runtime.ActivationID < result[j].Runtime.ActivationID
	})
	return result, nil
}

func (runtime Runtime) profileDefinitions() ([]profile.Definition, error) {
	definitions := runtime.Profiles
	if definitions == nil {
		var err error
		definitions, err = profile.Load(runtime.RepositoryRoot)
		if err != nil {
			return nil, fmt.Errorf("load profile runtime declarations: %w", err)
		}
	}
	return append([]profile.Definition(nil), definitions...), nil
}

func (runtime Runtime) runProfileRuntimeHandler(
	ctx context.Context,
	definition profile.Definition,
	action string,
	arguments ...string,
) ([]byte, []byte, error) {
	timeout := profileRuntimeObserveLimit
	if action == profileRuntimeRefresh.apply || action == profileRuntimeRollback.apply {
		timeout = profileRuntimeApplyLimit
	}
	return runtime.runShippedHandler(ctx, definition, definition.Runtime.Handler, runtime.Environment, timeout, action, arguments...)
}

func (runtime Runtime) runShippedHandler(ctx context.Context, definition profile.Definition, handler string, environment []string, timeout time.Duration, action string, arguments ...string) ([]byte, []byte, error) {
	environment = slices.DeleteFunc(slices.Clone(environment), func(value string) bool { return strings.HasPrefix(value, "SUBYARD_PROFILE_DIAGNOSTICS=") })
	if action == "observe" && runtime.profileDiagnostics {
		environment = append(environment, "SUBYARD_PROFILE_DIAGNOSTICS=1")
	}
	cleanPath, err := definition.ExecutablePath(handler)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve shipped handler: %w", err)
	}
	root := strings.TrimSuffix(cleanPath, string(filepath.Separator)+handler)
	callContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.Command(cleanPath, append([]string{action}, arguments...)...)
	if action == "observe" {
		command = exec.CommandContext(callContext, cleanPath, append([]string{action}, arguments...)...)
	}
	command.Dir = root
	command.Env = runtime.rootEnvironment(environment)
	if strings.HasPrefix(runtime.RepositoryRoot, "/proc/self/fd/") {
		// The hook does not inherit the engine's repository descriptor, and the
		// engine need not be its parent.
		parentRoot := strings.Replace(runtime.RepositoryRoot, "/proc/self/", fmt.Sprintf("/proc/%d/", os.Getpid()), 1)
		for index := range environment {
			environment[index] = replaceRepositoryLabel(environment[index], runtime.RepositoryRoot, parentRoot)
		}
		command.Env = append(command.Environ(), "SUBYARD_REPOSITORY_ROOT="+parentRoot)
	}
	command.Stdin = nil
	if action == "observe" && len(runtime.projectMetadataProjection) != 0 {
		command.Stdin = bytes.NewReader(runtime.projectMetadataProjection)
	}
	stdout := &profileRuntimeBoundedBuffer{limit: profileRuntimeOutputLimit}
	stderr := &profileRuntimeBoundedBuffer{limit: profileRuntimeOutputLimit}
	command.Stdout = stdout
	command.Stderr = stderr
	if action == "observe" {
		childwork.Probe(command)
		err = command.Run()
	} else {
		command.WaitDelay = 2 * time.Second
		err = childwork.RunScript(callContext, command)
	}
	if stdout.exceeded || stderr.exceeded {
		return nil, stderr.Bytes(), errors.New("profile runtime handler output exceeded limit")
	}
	if callContext.Err() != nil {
		return nil, stderr.Bytes(), fmt.Errorf("profile runtime handler cancelled: %w", callContext.Err())
	}
	if err != nil {
		return nil, stderr.Bytes(), fmt.Errorf("profile runtime handler %s failed: %w", action, err)
	}
	return bytes.Clone(stdout.Bytes()), bytes.Clone(stderr.Bytes()), nil
}

func (runtime Runtime) readProfileHook(definition profile.Definition, handler string) ([]byte, error) {
	return definition.ReadExecutable(handler)
}

func decodeProfileRuntimeObservation(payload []byte) (ports.RuntimeObservation, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var observation ports.RuntimeObservation
	if err := decoder.Decode(&observation); err != nil {
		return ports.RuntimeObservation{}, fmt.Errorf("decode runtime observation: %w", err)
	}
	if observation.HookBinding != "" && !profileRuntimeDigest.MatchString(observation.HookBinding) {
		return ports.RuntimeObservation{}, errors.New("runtime observation has an invalid hook binding")
	}
	if observation.OwnershipAbsent && observation.State != ports.RuntimeStateCurrent {
		return ports.RuntimeObservation{}, errors.New("runtime ownership absence requires current state")
	}
	if observation.Consequence != "" && (observation.State != ports.RuntimeStateStale && observation.State != ports.RuntimeStateDeferred ||
		len(observation.Consequence) > profileRuntimeConsequenceBytes || !profileRuntimeConsequence.MatchString(observation.Consequence) ||
		strings.HasSuffix(observation.Consequence, " ")) {
		return ports.RuntimeObservation{}, errors.New("runtime observation has an invalid consequence")
	}
	if words := strings.Split(observation.RootCommand, " "); observation.RootCommand != "" && (observation.State != ports.RuntimeStateStale ||
		len(words) > profileRuntimeRootCommandWords ||
		slices.ContainsFunc(words, func(word string) bool { return !profileRuntimeRootCommandWord.MatchString(word) })) {
		return ports.RuntimeObservation{}, errors.New("runtime observation has an invalid root command")
	}
	if observation.Diagnostics != nil && (len(*observation.Diagnostics) > 128 || observation.State != ports.RuntimeStateStale) {
		return ports.RuntimeObservation{}, errors.New("runtime observation has invalid diagnostics")
	}
	seen := map[string]bool{}
	var diagnostics ports.RuntimeDiagnostics
	if observation.Diagnostics != nil {
		diagnostics = *observation.Diagnostics
	}
	for _, item := range diagnostics {
		if len(item.Parameter) > 96 || !domain.SafeID(item.Parameter) || seen[item.Parameter] || !domain.ValidRuntimeDiagnosticValue(item.Installed) || !domain.ValidRuntimeDiagnosticValue(item.Desired) {
			return ports.RuntimeObservation{}, errors.New("runtime observation has invalid diagnostics")
		}
		seen[item.Parameter] = true
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return ports.RuntimeObservation{}, errors.New("runtime observation contains trailing data")
	}
	switch observation.State {
	case ports.RuntimeStateAbsent, ports.RuntimeStateDeferred:
		if observation.Actual != "" || observation.Desired != "" {
			return ports.RuntimeObservation{}, fmt.Errorf("runtime state %q contains digests", observation.State)
		}
	case ports.RuntimeStateCurrent:
		if !profileRuntimeDigest.MatchString(observation.Actual) || observation.Actual != observation.Desired {
			return ports.RuntimeObservation{}, errors.New("current runtime observation has invalid digests")
		}
	case ports.RuntimeStateStale:
		if (observation.Actual != "" && !profileRuntimeDigest.MatchString(observation.Actual)) ||
			!profileRuntimeDigest.MatchString(observation.Desired) {
			return ports.RuntimeObservation{}, errors.New("stale runtime observation has invalid digests")
		}
	default:
		return ports.RuntimeObservation{}, fmt.Errorf("unknown runtime state %q", observation.State)
	}
	return observation, nil
}

// reportProfileRuntimeDeferred names a deferred runtime. One that discloses
// work of the yard's next init says that work instead: its yard may be running.
func (runtime Runtime) reportProfileRuntimeDeferred(activationID string, observation ports.RuntimeObservation) {
	if runtime.Stderr == nil {
		return
	}
	if observation.Consequence != "" {
		fmt.Fprintf(runtime.Stderr, "  [ .. ] Profile runtime %s: %s\n", activationID, observation.Consequence)
		return
	}
	fmt.Fprintf(runtime.Stderr, "  [ .. ] Profile runtime %s refresh deferred while the yard is stopped; it will be inspected after the yard starts\n", activationID)
}

type profileRuntimeBoundedBuffer struct {
	bytes.Buffer
	limit    int
	exceeded bool
}

// io.Copy must use Write rather than the embedded buffer's unbounded ReadFrom.
func (buffer *profileRuntimeBoundedBuffer) ReadFrom(reader io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{buffer}, reader)
}

func (buffer *profileRuntimeBoundedBuffer) Write(value []byte) (int, error) {
	if buffer.exceeded {
		return len(value), nil
	}
	remaining := buffer.limit - buffer.Len()
	if len(value) > remaining {
		buffer.exceeded = true
		if remaining > 0 {
			_, _ = buffer.Buffer.Write(value[:remaining])
		}
		return len(value), nil
	}
	return buffer.Buffer.Write(value)
}

// ProfileServiceBinding binds scoped service approval to its declared runtime,
// including pending work. Profiles without a runtime retain their existing hook.
func (runtime Runtime) ProfileServiceBinding(ctx context.Context, name string) (string, error) {
	definitions, err := runtime.profileRuntimeDefinitions()
	if err != nil {
		return "", err
	}
	for _, definition := range definitions {
		if definition.Name != name {
			continue
		}
		observations, err := runtime.observeProfileRuntimes(ctx, []profile.Definition{definition})
		if err != nil {
			return "", err
		}
		payload, err := json.Marshal(observations[definition.Runtime.ActivationID])
		return string(payload), err
	}
	return "", nil
}
