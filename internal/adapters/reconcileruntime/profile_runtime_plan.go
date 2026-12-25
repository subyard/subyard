package reconcileruntime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

// ProfileRuntimePlan retains owner-native observations, including explicit slots
// for declared activations that cannot be observed until approved prerequisites run.
type ProfileRuntimePlan struct {
	definitions []profile.Definition
	approved    map[string]ports.RuntimeObservation
	current     map[string]ports.RuntimeObservation
	conditional map[string]bool
	inputs      string
	resolved    map[string]ports.RuntimeObservation
	unavailable bool
}

func (runtime Runtime) PrepareProfileRuntimes(ctx context.Context, unavailable, reconstruct bool, dependent ...bool) (*ProfileRuntimePlan, error) {
	definitions, err := runtime.profileRuntimeDefinitions()
	if err != nil {
		return nil, err
	}
	plan := &ProfileRuntimePlan{definitions: definitions, approved: map[string]ports.RuntimeObservation{}, current: map[string]ports.RuntimeObservation{}, conditional: map[string]bool{}, resolved: map[string]ports.RuntimeObservation{}}
	plan.inputs, err = runtime.profileRuntimeInputs(definitions)
	if err != nil {
		return nil, err
	}
	observations, err := runtime.observeProfileRuntimes(ctx, definitions)
	if err != nil && (!unavailable || !runtime.nativeObservationUnavailable(err)) {
		return nil, err
	}
	if err != nil {
		plan.unavailable = true
		observations = map[string]ports.RuntimeObservation{}
		for _, definition := range definitions {
			observations[definition.Runtime.ActivationID] = ports.RuntimeObservation{State: ports.RuntimeStateDeferred}
		}
	}
	plan.approved = observations
	guestUnavailable := false
	for _, observation := range observations {
		if observation.State == ports.RuntimeStateAbsent {
			instance, err := runtime.Incus.Instance(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName)
			if err != nil {
				if errors.Is(err, ports.ErrInstanceNotFound) {
					guestUnavailable = true
				} else {
					return nil, err
				}
			} else {
				guestUnavailable = !strings.EqualFold(instance.Status, "running")
			}
			break
		}
	}
	for id, observation := range observations {
		plan.conditional[id] = reconstruct || observation.State == ports.RuntimeStateDeferred || observation.State == ports.RuntimeStateAbsent && (guestUnavailable || len(dependent) != 0 && dependent[0])
	}

	for id, observation := range plan.approved {
		plan.current[id] = observation
	}
	return plan, nil
}

func (runtime Runtime) profileRuntimeInputs(definitions []profile.Definition) (string, error) {
	environment := runtime.bindingEnvironment(runtime.Environment)
	// Authorization bookkeeping changes after consent; it is not a desired
	// runtime, handler or guest input. The sudo adapter validates it separately.
	environment = slices.DeleteFunc(environment, func(value string) bool {
		return strings.HasPrefix(value, "SUBYARD_OPERATION_ID=") || strings.HasPrefix(value, "SUBYARD_SUDO_PREAUTHORIZED=")
	})
	slices.Sort(environment)
	handlers := map[string][]byte{}
	for _, definition := range definitions {
		path, err := definition.ExecutablePath(definition.Runtime.Handler)
		if err != nil {
			return "", err
		}
		payload, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		handlers[definition.Runtime.ActivationID] = payload
	}
	sources := map[string]string{}
	count := 0
	var bytes int64
	for _, root := range []string{filepath.Join(runtime.RepositoryRoot, "config"), filepath.Join(runtime.RepositoryRoot, "scripts")} {
		if _, err := os.Stat(root); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "tests" || entry.Name() == "__pycache__" || entry.Name() == ".git" {
					return filepath.SkipDir
				}
			}
			if strings.HasSuffix(entry.Name(), ".pyc") {
				return nil
			}
			count++
			if count > 4096 {
				return fmt.Errorf("native runtime source scope exceeds observation limit")
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}
				sources[runtime.bindingPath(path)] = "symlink:" + runtime.bindingPath(target)
				return nil
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return fmt.Errorf("native source metadata is unavailable")
			}
			if info.IsDir() {
				sources[runtime.bindingPath(path)] = fmt.Sprintf("directory:%o:%d:%d:%d:%d", info.Mode(), stat.Dev, stat.Ino, stat.Uid, stat.Gid)
				return nil
			}
			if !info.Mode().IsRegular() {
				return errors.New("native source is not a regular file")
			}
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			hash := sha256.New()
			size, err := io.Copy(hash, io.LimitReader(file, (128<<20)+1))
			file.Close()
			if err != nil {
				return err
			}
			bytes += size
			if size > 128<<20 || bytes > 256<<20 {
				return errors.New("native source byte bound")
			}
			sources[runtime.bindingPath(path)] = fmt.Sprintf("%o:%d:%d:%d:%d:%d:%v:%v:%x", info.Mode(), info.Size(), stat.Dev, stat.Ino, stat.Uid, stat.Gid, stat.Mtim, stat.Ctim, hash.Sum(nil))
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	payload, err := json.Marshal(struct {
		Definitions []profile.Definition
		Environment []string
		Handlers    map[string][]byte
		Sources     map[string]string
	}{definitions, environment, handlers, sources})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(payload)), nil
}

func (plan *ProfileRuntimePlan) Binding() string {
	if plan == nil {
		return ""
	}
	// A root step reports host session facts, not the approved runtime contract.
	approved := make(map[string]ports.RuntimeObservation, len(plan.approved))
	for id, observation := range plan.approved {
		observation.RootCommand = ""
		approved[id] = observation
	}
	payload, _ := json.Marshal(struct {
		Inputs      string
		Approved    map[string]ports.RuntimeObservation
		Conditional map[string]bool
		Unavailable bool
	}{plan.inputs, approved, plan.conditional, plan.unavailable})
	return fmt.Sprintf("%x", sha256.Sum256(payload))
}

func (runtime Runtime) CheckProfileRuntimePlan(ctx context.Context) error {
	plan := runtime.RuntimePlan
	if plan == nil {
		return nil
	}
	definitions, err := runtime.profileRuntimeDefinitions()
	if err != nil {
		return err
	}
	inputs, err := runtime.profileRuntimeInputs(definitions)
	if err != nil {
		return err
	}
	if inputs != plan.inputs {
		return fmt.Errorf("%w: profile runtime inputs changed", domain.ErrPlanStale)
	}
	observations, err := runtime.observeProfileRuntimes(ctx, definitions)
	if err != nil {
		if plan.unavailable && runtime.nativeObservationUnavailable(err) {
			return nil
		}
		return err
	}

	return plan.checkObservations(observations)
}

// CheckedProfileRuntimesConverged consumes the observations just validated by
// CheckProfileRuntimePlan within the same assessment, before any native effect.
func (runtime Runtime) CheckedProfileRuntimesConverged(plan *ProfileRuntimePlan) bool {
	return runtime.profileRuntimesConverged(plan.current)
}

// checkObservations applies stale-plan policy to captured native facts only.
func (plan *ProfileRuntimePlan) checkObservations(observations map[string]ports.RuntimeObservation) error {

	for _, definition := range plan.definitions {
		id := definition.Runtime.ActivationID
		approved, current := plan.approved[id], observations[id]
		if resolved, ok := plan.resolved[id]; ok {
			approved = resolved
		}
		// A root step reports host session facts, not the approved runtime contract.
		approved.RootCommand, current.RootCommand = "", ""
		_, resolved := plan.resolved[id]
		if (!plan.conditional[id] || resolved) && current != approved && !(approved.State == ports.RuntimeStateStale && current.State == ports.RuntimeStateCurrent && current.Actual == approved.Desired && current.Desired == approved.Desired) {
			return fmt.Errorf("%w: profile runtime %s assessment changed (approved %s, observed %s)", domain.ErrPlanStale, id,
				runtimeAssessment(approved), runtimeAssessment(current))
		}
	}
	plan.current = observations
	return nil
}

// runtimeAssessment names an observation by its state and digest prefixes.
func runtimeAssessment(observation ports.RuntimeObservation) string {
	short := func(digest string) string { return digest[:min(len(digest), 12)] }
	result := fmt.Sprintf("%s actual %s desired %s", observation.State, short(observation.Actual), short(observation.Desired))
	if observation.Diagnostics != nil {
		for _, diagnostic := range *observation.Diagnostics {
			result += "; " + diagnostic.Parameter + " " + diagnostic.Installed
		}
	}
	return result
}

func (plan *ProfileRuntimePlan) OperationSteps(target string) []domain.OperationStep {
	if plan == nil {
		return nil
	}
	steps := make([]domain.OperationStep, 0, len(plan.definitions))
	for _, definition := range plan.definitions {
		id := definition.Runtime.ActivationID
		approved, current := plan.approved[id], plan.current[id]
		decision := domain.StepSkip
		desired := approved.Desired
		if plan.conditional[id] {
			desired = "native contract from captured runtime declarations and inputs"
			decision = domain.StepConditional
		} else if current.State == ports.RuntimeStateStale {
			decision = domain.StepApply
		}
		if desired == "" {
			desired = "absent"
		}
		observed := string(current.State)
		if current.Actual != "" {
			observed += " " + current.Actual
		}
		consequence := "refresh installed profile runtime " + id
		if decision == domain.StepApply && current.Consequence != "" {
			consequence += "; " + current.Consequence
		}
		steps = append(steps, domain.OperationStep{ID: "init.runtime." + id, Target: target + ":" + id, Observed: observed, Desired: desired, Decision: decision,
			Preconditions: []string{"captured native runtime declarations, handlers and configuration are unchanged", "an observed converged runtime cannot acquire new work"},
			Verify:        "native observe returns the approved desired contract after apply", Consequence: consequence})
	}
	return steps
}

// Consequences returns the owner-stated effects of applying the observed stale runtimes.
func (plan *ProfileRuntimePlan) Consequences() []string {
	if plan == nil {
		return nil
	}
	result := []string{}
	for _, definition := range plan.definitions {
		id := definition.Runtime.ActivationID
		if current := plan.current[id]; !plan.conditional[id] && current.State == ports.RuntimeStateStale && current.Consequence != "" {
			result = append(result, "profile runtime "+id+": "+current.Consequence)
		}
	}
	return result
}

func (runtime Runtime) resolveProfileRuntimePlan() {
	if runtime.RuntimePlan == nil {
		return
	}
	plan := runtime.RuntimePlan
	for id, observation := range plan.current {
		if plan.conditional[id] && (observation.State == ports.RuntimeStateCurrent || observation.State == ports.RuntimeStateStale) {
			if _, exists := plan.resolved[id]; !exists {
				plan.resolved[id] = observation
			}
		}
	}
}

func (runtime Runtime) nativeObservationUnavailable(err error) bool {
	// The Incus stage installs a missing host tool before it is needed.
	var missing *MissingHostToolError
	if ports.LocalInstallationAbsent(runtime.Incus) || errors.As(err, &missing) {
		return true
	}
	var networkError *net.OpError
	return errors.Is(err, os.ErrPermission) && errors.As(err, &networkError) && networkError.Op == "dial" && networkError.Net == "unix"
}
