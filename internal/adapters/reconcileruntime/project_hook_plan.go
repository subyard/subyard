package reconcileruntime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
)

// ProjectHookPlan binds the guest's dispatcher inputs without exposing private
// metadata or hook payloads in the public operation plan.
type ProjectHookPlan struct {
	approved          hookObservation
	current           hookObservation
	conditional       bool
	allowedHooks      []string
	source            string
	ownerProjects     []domain.ProjectRecord
	executionWiring   string
	hookBindings      map[string]string
	unavailable       bool
	integrationScope  string
	provisionedHooks  hookObservation
	completed         bool
	stopped           bool
	metadata          *projectMetadataPlan
	metadataCompleted bool
	publishedMetadata json.RawMessage
}

type hookObservation struct {
	Projects string            `json:"projects"`
	Wiring   string            `json:"wiring"`
	Hooks    []string          `json:"hooks"`
	Roots    []string          `json:"roots"`
	Facts    map[string]string `json:"facts"`
	Resolved map[string]string `json:"resolved"`
}

func (runtime Runtime) observeProjectHookInputs(ctx context.Context) (hookObservation, error) {
	if runtime.Executor == nil {
		return hookObservation{}, fmt.Errorf("project hook observation requires an executor")
	}
	return observeProjectHookInputs(ctx, runtime.RepositoryRoot, runtime.Yard, func(ctx context.Context, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
		return runtime.Executor.Exec(ctx, runtime.Yard.IncusProject, runtime.Yard.YardInstanceName, request)
	})
}

// CaptureProjectHookPaths snapshots advisory labels before a project action changes
// guest metadata. Unavailable observations leave the action with its generic warning.
func CaptureProjectHookPaths(ctx context.Context, root string, yard domain.Context, data ports.YardExecutor) []string {
	observation, err := observeProjectHookInputs(ctx, root, yard, func(ctx context.Context, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
		return data.Execute(ctx, yard, request)
	})
	if err != nil {
		return nil
	}
	var paths []string
	for _, hook := range observation.Hooks {
		path := observation.Resolved[hook]
		if filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsFunc(path, unicode.IsControl) {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

func observeProjectHookInputs(ctx context.Context, root string, yard domain.Context,
	execute func(context.Context, ports.InstanceExecRequest) (ports.InstanceExecResult, error),
) (hookObservation, error) {
	callContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	source, err := os.ReadFile(filepath.Join(root, "config", "projects-changed.sh"))
	if err != nil {
		return hookObservation{}, err
	}
	parsedUID, err := strconv.ParseUint(strconv.Itoa(yard.DevUID), 10, 32)
	if err != nil {
		return hookObservation{}, fmt.Errorf("project hook observation requires a UID in the uint32 range")
	}
	uid := uint32(parsedUID)
	result, err := execute(callContext, ports.InstanceExecRequest{Command: []string{"bash", "-s", "--", "--observe"}, Stdin: source, User: uid, Group: uid})
	if err != nil || result.ExitCode != 0 {
		return hookObservation{}, fmt.Errorf("project hook inputs could not be observed")
	}
	if len(result.Stdout) > 64<<10 {
		return hookObservation{}, fmt.Errorf("project hook observation exceeds output limit")
	}
	var observation hookObservation
	decoder := json.NewDecoder(strings.NewReader(string(result.Stdout)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&observation); err != nil || !profileRuntimeDigest.MatchString(observation.Projects) || !profileRuntimeDigest.MatchString(observation.Wiring) {
		return hookObservation{}, fmt.Errorf("invalid project hook observation")
	}
	return observation, nil
}

func (runtime Runtime) PrepareProjectHooks(ctx context.Context, unavailable bool, temporaryPower ...bool) (*ProjectHookPlan, error) {
	plan := &ProjectHookPlan{conditional: unavailable, hookBindings: map[string]string{}}
	definitions, err := runtime.profileRuntimeDefinitions()
	if err != nil {
		return nil, err
	}
	for _, definition := range definitions {
		plan.allowedHooks = append(plan.allowedHooks, definition.Runtime.ProjectsChangedHooks...)
		binding := "conditional"
		if runtime.RuntimePlan != nil {
			if captured := runtime.RuntimePlan.approved[definition.Runtime.ActivationID]; captured.HookBinding != "" {
				binding = captured.HookBinding
			}
		}
		for _, hook := range definition.Runtime.ProjectsChangedHooks {
			plan.hookBindings[hook] = binding
		}
	}
	for _, agent := range strings.Fields(runtime.environmentValue("CODING_TOOL_INTEGRATIONS")) {
		if hook := runtime.environmentValue("AGENT_" + agent + "_PROJECTS_CHANGED"); hook != "" {
			plan.allowedHooks = append(plan.allowedHooks, hook)
		}
	}
	slices.Sort(plan.allowedHooks)
	plan.allowedHooks = slices.Compact(plan.allowedHooks)
	source, err := os.ReadFile(filepath.Join(runtime.RepositoryRoot, "config", "projects-changed.sh"))
	if err != nil {
		return nil, err
	}
	plan.source = fmt.Sprintf("%x", sha256.Sum256(source))
	plan.integrationScope, _, err = runtime.IntegrationScope()
	if err != nil {
		return nil, err
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil {
		if !unavailable || !runtime.nativeObservationUnavailable(err) {
			return nil, err
		}
		plan.unavailable = true
		plan.approved.Projects = fmt.Sprintf("%x", sha256.Sum256(nil))
		return plan, nil
	}
	// A guest that init never provisioned has no project hooks yet; it is
	// planned conditionally like a yard init still has to create.
	never := false
	if state.InstanceFound {
		if never, err = runtime.guestNeverProvisioned(ctx, state.Instance); err != nil {
			return nil, err
		}
	}
	if !state.InstanceFound || !strings.EqualFold(state.Instance.Status, "running") || never {
		if state.InstanceFound && !never && !strings.EqualFold(state.Instance.Status, "stopped") {
			return nil, fmt.Errorf("project hook observation requires a running or stopped yard")
		}
		if state.InstanceFound && instanceIntentionallyStopped(state.Instance) {
			// Cold/reset plans already authorize reconstruction; preserve the
			// existing power intent only for repair of this captured instance.
			plan.stopped = !unavailable
			if !unavailable && !(len(temporaryPower) != 0 && temporaryPower[0]) {
				plan.conditional = false
				return plan, nil
			}
		}
		plan.conditional = true
		plan.approved.Projects = fmt.Sprintf("%x", sha256.Sum256(nil))
		return plan, nil
	}
	plan.conditional = false

	plan.approved, err = runtime.observeProjectHookInputs(ctx)
	if err != nil {
		return nil, err
	}
	// Freeze already installed native and unmanaged hooks as well as declared cold slots.
	plan.allowedHooks = append(plan.allowedHooks, plan.approved.Hooks...)
	slices.Sort(plan.allowedHooks)
	plan.allowedHooks = slices.Compact(plan.allowedHooks)
	plan.current = plan.approved
	return plan, nil
}

func (runtime Runtime) CheckProjectHookPlan(ctx context.Context, beforeWrites bool) error {
	plan := runtime.HookPlan
	if plan == nil {
		return nil
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil {
		if beforeWrites && plan.unavailable && runtime.nativeObservationUnavailable(err) {
			return nil
		}
		return err
	}
	if plan.stopped {
		if !state.InstanceFound || !application.ProjectHookStoppedIntentPreserved(state.Instance) ||
			beforeWrites && !instanceIntentionallyStopped(state.Instance) {
			return fmt.Errorf("%w: captured stopped project hook power intent changed", domain.ErrPlanStale)
		}
	}
	// Before writes, a conditional plan of a guest that init never
	// provisioned still has no hooks to check; init provisions it first.
	if beforeWrites && plan.conditional && state.InstanceFound {
		if never, err := runtime.guestNeverProvisioned(ctx, state.Instance); err != nil || never {
			return err
		}
	}
	if !state.InstanceFound || !strings.EqualFold(state.Instance.Status, "running") {
		if state.InstanceFound && instanceIntentionallyStopped(state.Instance) {
			return nil
		}
		if beforeWrites && plan.conditional {
			return nil
		}
		return fmt.Errorf("project hooks unavailable: yard is not running")
	}

	observation, err := runtime.observeProjectHookInputs(ctx)
	if err != nil {
		return err
	}
	for _, hook := range observation.Hooks {
		if !slices.Contains(plan.allowedHooks, hook) {
			return fmt.Errorf("%w: installed project hook scope expanded", domain.ErrPlanStale)
		}
	}
	for _, hook := range observation.Hooks {
		_, provisioned := plan.provisionedHooks.Facts[hook]
		changed := observation.Facts[hook] != plan.approved.Facts[hook] || observation.Resolved[hook] != plan.approved.Resolved[hook]
		if changed || provisioned {
			if changed && beforeWrites && !plan.conditional {
				return fmt.Errorf("%w: captured project hook source changed", domain.ErrPlanStale)
			}
			owned, err := runtime.verifiedProjectHookSource(ctx, hook, observation)
			if err != nil {
				return err
			}
			if !owned {
				return fmt.Errorf("%w: unmanaged project hook source changed", domain.ErrPlanStale)
			}
		}
	}
	if plan.approved.Projects == "" {
		return fmt.Errorf("%w: project hooks acquired new guest work", domain.ErrPlanStale)
	}
	// Agents change workspace listings and timestamps at any time; the guard binds the
	// registered roots, hooks, wiring and dispatcher, not that volatile digest.
	if beforeWrites && !plan.conditional && observation.Wiring != plan.approved.Wiring {
		return fmt.Errorf("%w: project hook wiring changed", domain.ErrPlanStale)
	}
	if err := plan.checkRegisteredRoots(observation.Roots); err != nil {
		return err
	}
	if err := runtime.checkProjectMetadataScope(ctx); err != nil {
		return err
	}
	if !beforeWrites {
		if plan.executionWiring != "" && observation.Wiring != plan.executionWiring {
			return fmt.Errorf("project hook wiring changed during execution")
		}
		plan.executionWiring = observation.Wiring
		source, err := os.ReadFile(filepath.Join(runtime.RepositoryRoot, "config", "projects-changed.sh"))
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(source)) != plan.source {
			return fmt.Errorf("%w: project dispatcher source changed", domain.ErrPlanStale)
		}
		converged, err := runtime.projectHooksConverged(ctx)
		if err != nil {
			return err
		}
		if !converged {
			return fmt.Errorf("project hook dispatcher did not converge")
		}
	}
	plan.current = observation
	return nil
}

func (plan *ProjectHookPlan) Binding() string {
	if plan == nil {
		return ""
	}
	payload, _ := json.Marshal(struct {
		Approved         hookObservation
		Conditional      bool
		Stopped          bool
		Hooks            []string
		Source           string
		Owners           []domain.ProjectRecord
		HookBindings     map[string]string
		IntegrationScope string
		Metadata         *projectMetadataPlan
	}{plan.approved, plan.conditional, plan.stopped, plan.allowedHooks, plan.source, plan.ownerProjects, plan.hookBindings, plan.integrationScope, plan.metadata})
	return fmt.Sprintf("%x", sha256.Sum256(payload))
}

// NoProjectHookWork describes captured inputs only; callers must refresh the
// plan at their execution boundary before treating the operation as unchanged.
func (plan *ProjectHookPlan) NoProjectHookWork() bool {
	if plan == nil || plan.conditional || plan.unavailable || plan.stopped ||
		plan.current.Projects == "" || plan.current.Wiring == "" || len(plan.current.Hooks) != 0 {
		return false
	}
	if plan.metadata == nil {
		return plan.ownerProjects != nil && len(plan.ownerProjects) == 0
	}
	if len(plan.metadata.Expected) == 0 {
		return false
	}
	step := plan.MetadataOperationStep("")
	return step != nil && step.Decision == domain.StepSkip
}

func (plan *ProjectHookPlan) OperationStep(target string) domain.OperationStep {
	decision := domain.StepApply
	observed := "captured guest project and installed dispatcher inputs"
	if plan.conditional {
		decision = domain.StepConditional
		observed = "guest inputs unavailable"
	} else if plan.approved.Projects == "" {
		decision = domain.StepSkip
		observed = "intentionally stopped"
	} else if plan.NoProjectHookWork() {
		decision = domain.StepSkip
		observed = "captured metadata present and no installed project hooks"
	}
	ids := []string{}
	for _, record := range plan.ownerProjects {
		ids = append(ids, record.ProjectID)
	}
	for _, root := range plan.approved.Roots {
		if id := filepath.Base(root); domain.SafeProjectName(id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	observed += fmt.Sprintf("; %d captured projects; %d captured hook paths", len(ids), len(plan.allowedHooks))
	return domain.OperationStep{ID: "init.project-hooks", Target: target, Observed: observed, Desired: "successful installed hooks for captured owner project roots", Decision: decision,
		Preconditions: []string{"captured project inventory and hook inputs remain unchanged", "guest hook paths remain inside the captured installed and declared scope"}, Verify: "native dispatcher exits successfully and captured project inputs remain unchanged", Consequence: "retry installed project hooks once for active resources"}
}

// checkRegisteredRoots binds the agent-writable workspace listing by membership of
// the captured owner roots: unregistered siblings neither stale nor widen the plan.
func (plan *ProjectHookPlan) checkRegisteredRoots(listed []string) error {
	for _, root := range plan.ownerRoots() {
		if !slices.Contains(listed, root) {
			return fmt.Errorf("%w: registered project root %s is missing", domain.ErrPlanStale, root)
		}
	}
	return nil
}

func (plan *ProjectHookPlan) ownerRoots() []string {
	roots := []string{}
	for _, record := range plan.ownerProjects {
		roots = append(roots, filepath.Dir(record.YardPath))
	}
	slices.Sort(roots)
	return slices.Compact(roots)
}

func (plan *ProjectHookPlan) CaptureOwnerProjects(records []domain.ProjectRecord) {
	if plan != nil {
		plan.ownerProjects = slices.Clone(records)
	}
}

// CheckContinuationScope binds a freshly observed continuation to the same
// disclosed hooks and registered workspace roots while permitting their owned
// bytes to change during an approved prerequisite.
func (plan *ProjectHookPlan) CheckContinuationScope(continuation ports.InitPlan) error {
	current, _ := continuation.(*ProjectHookPlan)
	if plan == nil || current == nil {
		return fmt.Errorf("%w: project hook continuation scope unavailable", domain.ErrPlanStale)
	}
	// An unobserved continuation cannot show the registered roots.
	if current.conditional && len(plan.ownerProjects) != 0 || !slices.Equal(plan.allowedHooks, current.allowedHooks) || installedRuntimeDigest(plan.ownerProjects) != installedRuntimeDigest(current.ownerProjects) {
		return fmt.Errorf("%w: project hook continuation scope changed", domain.ErrPlanStale)
	}
	return plan.checkRegisteredRoots(current.approved.Roots)
}

func (plan *ProjectHookPlan) Environment() map[string]string {
	if plan == nil {
		return nil
	}
	// The dispatcher iterates the approved hooks; an empty set stays a JSON list.
	hooks := append([]string{}, plan.allowedHooks...)
	payload, _ := json.Marshal(struct {
		Hooks    []string          `json:"hooks"`
		Projects string            `json:"projects"`
		Roots    []string          `json:"roots"`
		Bindings map[string]string `json:"bindings"`
		Facts    map[string]string `json:"facts"`
		Resolved map[string]string `json:"resolved"`
	}{hooks, plan.current.Projects, plan.current.Roots, plan.hookBindings, plan.current.Facts, plan.current.Resolved})
	return map[string]string{"SUBYARD_PROJECT_HOOK_SCOPE": string(payload)}
}

func (runtime Runtime) checkIntegrationHookScope() error {
	if runtime.HookPlan == nil {
		return nil
	}
	scope, _, err := runtime.IntegrationScope()
	if err != nil {
		return err
	}
	if scope != runtime.HookPlan.integrationScope {
		return fmt.Errorf("%w: integration hook provision inputs changed", domain.ErrPlanStale)
	}
	return nil
}

// Capture only outputs of a successful, source-bound package provision. The
// ownership inventory must remain pending until these hooks also succeed.
func (runtime Runtime) captureProvisionedProjectHooks(ctx context.Context) error {
	if runtime.HookPlan == nil {
		return nil
	}
	if err := runtime.checkIntegrationHookScope(); err != nil {
		return err
	}
	hooks := map[string]string{}
	for _, agent := range strings.Fields(runtime.environmentValue("CODING_TOOL_INTEGRATIONS")) {
		if runtime.environmentValue("AGENT_"+agent+"_PROVISION") == "" {
			continue
		}
		if hook := runtime.environmentValue("AGENT_" + agent + "_PROJECTS_CHANGED"); hook != "" {
			hooks[agent] = hook
		}
	}
	if len(hooks) == 0 {
		return nil
	}
	observation, err := runtime.observeProjectHookInputs(ctx)
	if err != nil {
		return err
	}
	sources := hookObservation{Facts: map[string]string{}, Resolved: map[string]string{}}
	var refusals []error
	for agent, hook := range hooks {
		if !slices.Contains(observation.Hooks, hook) || !profileRuntimeDigest.MatchString(observation.Facts[hook]) || !filepath.IsAbs(observation.Resolved[hook]) {
			refusals = append(refusals, owned(agent, fmt.Errorf("%w: provisioned integration hook source of %s unavailable", domain.ErrPlanStale, agent)))
			continue
		}
		sources.Facts[hook] = observation.Facts[hook]
		sources.Resolved[hook] = observation.Resolved[hook]
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return err
	}
	runtime.HookPlan.provisionedHooks = sources
	return nil
}

func (runtime Runtime) verifiedProjectHookSource(ctx context.Context, hook string, source hookObservation) (bool, error) {
	if runtime.RuntimePlan != nil {
		plan := runtime.RuntimePlan
		inputs, err := runtime.profileRuntimeInputs(plan.definitions)
		if err != nil {
			return false, err
		}
		if inputs != plan.inputs {
			return false, fmt.Errorf("%w: native hook source inputs changed", domain.ErrPlanStale)
		}
		for _, definition := range plan.definitions {
			if !slices.Contains(definition.Runtime.ProjectsChangedHooks, hook) {
				continue
			}
			observations, err := runtime.observeProfileRuntimes(ctx, []profile.Definition{definition})
			if err != nil {
				return false, err
			}
			observation := observations[definition.Runtime.ActivationID]
			desired := plan.approved[definition.Runtime.ActivationID].Desired
			if resolved, ok := plan.resolved[definition.Runtime.ActivationID]; ok {
				desired = resolved.Desired
			}
			return observation.State == ports.RuntimeStateCurrent && observation.Actual == observation.Desired && (desired == "" || observation.Desired == desired), nil
		}
	}
	for _, agent := range strings.Fields(runtime.environmentValue("CODING_TOOL_INTEGRATIONS")) {
		if runtime.environmentValue("AGENT_"+agent+"_PROJECTS_CHANGED") == hook {
			if runtime.HookPlan != nil {
				if err := runtime.checkIntegrationHookScope(); err != nil {
					return false, err
				}
				if fingerprint, captured := runtime.HookPlan.provisionedHooks.Facts[hook]; captured {
					return fingerprint == source.Facts[hook] && runtime.HookPlan.provisionedHooks.Resolved[hook] == source.Resolved[hook], nil
				}
			}
			plan, err := runtime.IntegrationPlan(ctx)
			return err == nil && !plan.Changed, err
		}
	}
	return false, nil
}
