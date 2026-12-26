package reconcileruntime

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/testkit/interrupt"
)

func TestDeveloperIdentityInstalledRuntimePredicate(t *testing.T) {
	for _, scenario := range []struct {
		observation ports.RuntimeObservation
		installed   bool
	}{
		{ports.RuntimeObservation{State: ports.RuntimeStateAbsent}, false},
		{ports.RuntimeObservation{State: ports.RuntimeStateCurrent, Actual: "a", Desired: "a", OwnershipAbsent: true}, false},
		{ports.RuntimeObservation{State: ports.RuntimeStateCurrent, Actual: "a", Desired: "a"}, true},
		{ports.RuntimeObservation{State: ports.RuntimeStateStale, Actual: "a", Desired: "b"}, true},
		{ports.RuntimeObservation{State: ports.RuntimeStateStale, Desired: "b"}, true},
		{ports.RuntimeObservation{State: ports.RuntimeStateDeferred}, true},
	} {
		if got := installedRuntime(scenario.observation); got != scenario.installed {
			t.Errorf("%+v: installed %v, want %v", scenario.observation, got, scenario.installed)
		}
	}
}

func identityAppliedSelection(names ...string) *identitySelectionAnswer {
	payload, _ := json.Marshal(append([]string{}, names...))
	return &identitySelectionAnswer{result: ports.InstanceExecResult{Stdout: payload}}
}

func identitySelectionExit(code int) *identitySelectionAnswer {
	return &identitySelectionAnswer{result: ports.InstanceExecResult{ExitCode: code}, err: &ports.GuestExitError{Code: code}}
}

// newScopedIdentityFixture adds a second rebind owner, extra, guest facts that
// answer the applied selection, and a running native instance.
func newScopedIdentityFixture(t *testing.T, desired string, selection *identitySelectionAnswer) identityFixture {
	t.Helper()
	f := newIdentityFixture(t, "scope")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(f.repository, guestFactsSource)), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(f.repository, guestFactsSource), []byte("# synthetic guest facts\n"), 0o600)
	f.addOwner(t, "extra", identityOwnerHandler(f.repository, f.guest, "extra", f.cgroup, f.uid, f.gid))
	f.runtime.Incus = &testkit.Incus{Instances: map[string]ports.InstanceInfo{"sample-project/sample-yard": {Name: "sample-yard", Project: "sample-project", Status: "Running", Config: map[string]string{"volatile.uuid": "11111111-2222-3333-4444-555555555555"}}}}
	f.runtime = f.runtime.withEnvironmentValue("ENVIRONMENT_PROFILES", desired)
	f.executor().selection = selection
	return f
}

func (f *identityFixture) executor() *identityNativeExecutor {
	return f.runtime.Executor.(*identityNativeExecutor)
}

func (f *identityFixture) addOwner(t *testing.T, name string, handler []byte) {
	t.Helper()
	root := filepath.Join(f.repository, "config/profiles", name)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(root, "runtime.sh"), handler, 0o700)
	testkit.WriteFile(t, filepath.Join(root, "developer-identity.json"), []byte(`{"schema":1,"mode":"rebind"}`), 0o600)
	f.write("etc/"+name+"-owner", "user=dev\nhome=/home/dev\n", 0o644)
	f.write("etc/"+name+"-owner-state.json", `{"active":true}`, 0o600)
	f.runtime.Profiles = append(f.runtime.Profiles, profile.Definition{Name: name, Root: root, Runtime: &profile.RuntimeHook{ActivationID: name + "-runtime", Handler: "runtime.sh"}})
}

func (f *identityFixture) plan(t *testing.T) (*DeveloperIdentityPlan, error) {
	t.Helper()
	source, err := f.runtime.developerIdentityInputs()
	if err != nil {
		t.Fatal(err)
	}
	return f.runtime.prepareDeveloperIdentity(context.Background(), source, ports.AppliedIntegrationConfiguration{Identity: map[string]string{"DEV_USER": "dev", "DEV_UID": strconv.Itoa(f.uid)}}, developerIdentityObservation{})
}

// hookCalls lists the owner hook calls as "name action selection".
func (f *identityFixture) hookCalls(t *testing.T) []string {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join(f.guest, "hooks.log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(payload), "\n"), "\n")
}

func (f *identityFixture) rebound(t *testing.T, name string) bool {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join(f.guest, "etc", name+"-owner"))
	if err != nil {
		t.Fatal(err)
	}
	return string(payload) == "user=next\nhome=/home/next\n"
}

func (f *identityFixture) complete(t *testing.T, plan *DeveloperIdentityPlan) {
	t.Helper()
	if err := f.runtime.AdvanceDeveloperIdentity(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.FinishDeveloperIdentity(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.VerifyCompletedDeveloperIdentity(context.Background(), plan.CompletionProof(), plan.Binding()); err != nil {
		t.Fatal(err)
	}
}

func TestDeveloperIdentityOwnersFollowAppliedSelection(t *testing.T) {
	absent := `{"state":"absent","actual":"","desired":""}`
	for _, scenario := range []struct {
		name, desired string
		selection     *identitySelectionAnswer
		observe       map[string]string
		owners        []string
		profiles      []string
		calls         []string
	}{
		{
			// The applied selection, not the desired one, scopes the hooks; an
			// unselected owner with nothing installed is only observed.
			name: "applied", desired: "extra", selection: identityAppliedSelection("sample"), observe: map[string]string{"extra": absent},
			owners: []string{"sample"}, profiles: []string{"sample"},
			calls: []string{"extra observe sample", "sample identity-observe sample"},
		},
		{
			name: "ownership-absent", desired: "extra", selection: identityAppliedSelection("sample"), observe: map[string]string{"extra": `{"state":"current","actual":"` + strings.Repeat("a", 64) + `","desired":"` + strings.Repeat("a", 64) + `","ownership_absent":true}`},
			owners: []string{"sample"}, profiles: []string{"sample"},
			calls: []string{"extra observe sample", "sample identity-observe sample"},
		},
		{
			// Deselected owners whose state is still installed take part and see themselves unselected.
			name: "deselected-installed", desired: "sample extra", selection: identityAppliedSelection(),
			owners: []string{"extra", "sample"},
			calls:  []string{"extra identity-observe ", "extra observe ", "sample identity-observe ", "sample observe "},
		},
		{
			name: "deferred", desired: "", selection: identityAppliedSelection("sample"), observe: map[string]string{"extra": `{"state":"deferred","actual":"","desired":""}`},
			owners: []string{"extra", "sample"}, profiles: []string{"sample"},
			calls: []string{"extra identity-observe sample", "extra observe sample", "sample identity-observe sample"},
		},
		{
			// Unknown or unreadable records keep the desired scope: every owner takes part.
			name: "missing-record", desired: "extra", selection: identitySelectionExit(10),
			owners: []string{"extra", "sample"}, profiles: []string{"extra"},
			calls: []string{"extra identity-observe extra", "sample identity-observe extra"},
		},
		{
			name: "unfinished-record", desired: "extra", selection: identitySelectionExit(21),
			owners: []string{"extra", "sample"}, profiles: []string{"extra"},
			calls: []string{"extra identity-observe extra", "sample identity-observe extra"},
		},
		{
			name: "foreign-record", desired: "extra", selection: identitySelectionExit(20),
			owners: []string{"extra", "sample"}, profiles: []string{"extra"},
			calls: []string{"extra identity-observe extra", "sample identity-observe extra"},
		},
		{
			// facts.py exits 1 on a corrupt, foreign or wrong-schema facts file.
			name: "unreadable-record", desired: "extra", selection: identitySelectionExit(1),
			owners: []string{"extra", "sample"}, profiles: []string{"extra"},
			calls: []string{"extra identity-observe extra", "sample identity-observe extra"},
		},
		{
			name: "invalid-selection", desired: "extra", selection: &identitySelectionAnswer{result: ports.InstanceExecResult{Stdout: []byte(`["../x"]`)}},
			owners: []string{"extra", "sample"}, profiles: []string{"extra"},
			calls: []string{"extra identity-observe extra", "sample identity-observe extra"},
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newScopedIdentityFixture(t, scenario.desired, scenario.selection)
			for name, observation := range scenario.observe {
				f.write(name+"-observe.json", observation, 0o600)
			}
			plan, err := f.plan(t)
			if err != nil || plan == nil {
				t.Fatalf("plan: %v", err)
			}
			if owners := slices.Sorted(maps.Keys(plan.core.Owners)); !slices.Equal(owners, scenario.owners) {
				t.Fatalf("participants %q, want %q", owners, scenario.owners)
			}
			if !slices.Equal(plan.core.Profiles, scenario.profiles) {
				t.Fatalf("recorded selection %q, want %q", plan.core.Profiles, scenario.profiles)
			}
			planning := f.hookCalls(t)
			slices.Sort(planning)
			if !slices.Equal(planning, scenario.calls) {
				t.Fatalf("planning hook calls %q, want %q", planning, scenario.calls)
			}
			f.complete(t, plan)
			want := strings.Join(scenario.profiles, " ")
			for _, call := range f.hookCalls(t) {
				fields := strings.SplitN(call, " ", 3)
				if fields[2] != want {
					t.Fatalf("hook call %q saw a selection other than %q", call, want)
				}
				if fields[1] != "observe" && !slices.Contains(scenario.owners, fields[0]) {
					t.Fatalf("non-participant ran %q", call)
				}
			}
			for _, name := range []string{"sample", "extra"} {
				if f.rebound(t, name) != slices.Contains(scenario.owners, name) {
					t.Fatalf("owner %s rebound state does not match its participation", name)
				}
			}
			if reads := f.executor().reads; reads != 1 {
				t.Fatalf("applied selection read %d times, want once", reads)
			}
		})
	}
}

func TestDeveloperIdentitySelectionReadFailureIsReturned(t *testing.T) {
	transport := errors.New("fixture transport failed")
	for _, cause := range []error{transport, context.Canceled} {
		f := newScopedIdentityFixture(t, "extra", &identitySelectionAnswer{err: cause})
		if _, err := f.plan(t); !errors.Is(err, cause) {
			t.Fatalf("selection read failure %v lost: %v", cause, err)
		}
		if calls := f.hookCalls(t); len(calls) != 0 {
			t.Fatalf("owners ran without a selection: %q", calls)
		}
	}
}

func TestDeveloperIdentityWithoutOwnersCompletes(t *testing.T) {
	f := newScopedIdentityFixture(t, "", identityAppliedSelection())
	for _, name := range []string{"sample", "extra"} {
		f.write(name+"-observe.json", `{"state":"absent","actual":"","desired":""}`, 0o600)
	}
	// The fixture account tool requires an idle sample service.
	f.write("etc/sample-owner-state.json", `{"active":false}`, 0o600)
	plan, err := f.plan(t)
	if err != nil || plan == nil || len(plan.core.Owners) != 0 || len(plan.core.Profiles) != 0 {
		t.Fatalf("plan without owners: %v", err)
	}
	if strings.Contains(plan.CompletionProof(), `"owners"`) || strings.Contains(plan.CompletionProof(), `"profiles"`) {
		t.Fatalf("empty owners or selection reached the proof: %s", plan.CompletionProof())
	}
	f.complete(t, plan)
	if f.rebound(t, "sample") || f.rebound(t, "extra") {
		t.Fatal("a non-participant was rebound")
	}
}

// Recovery from the journal reads neither the guest facts nor installed state:
// a changed applied selection and settings after the cut do not matter.
func TestDeveloperIdentityRecoveryKeepsPlannedOwners(t *testing.T) {
	f := newScopedIdentityFixture(t, "extra", identityAppliedSelection("sample"))
	f.write("extra-observe.json", `{"state":"absent","actual":"","desired":""}`, 0o600)
	plan, err := f.plan(t)
	if err != nil {
		t.Fatal(err)
	}
	f.executor().cut = "account"
	if err := f.runtime.AdvanceDeveloperIdentity(context.Background(), plan); err == nil {
		t.Fatal("interruption did not reach the account boundary")
	}
	f.executor().selection = identityAppliedSelection("extra")
	f.write("extra-observe.json", `{"state":"current","actual":"a","desired":"a"}`, 0o600)
	f.runtime = f.runtime.withEnvironmentValue("ENVIRONMENT_PROFILES", "drifted")
	planned := len(f.hookCalls(t))
	recovered, err := f.runtime.PrepareDeveloperIdentity(context.Background(), true)
	if err != nil || recovered == nil || recovered.Binding() != plan.Binding() {
		t.Fatalf("journal recovery: %v", err)
	}
	f.complete(t, recovered)
	for _, call := range f.hookCalls(t)[planned:] {
		if !strings.HasPrefix(call, "sample identity-") || !strings.HasSuffix(call, " sample") {
			t.Fatalf("recovery ran %q outside the plan", call)
		}
	}
	if reads := f.executor().reads; reads != 1 {
		t.Fatalf("applied selection read %d times, want once", reads)
	}
	if f.rebound(t, "extra") {
		t.Fatal("recovery added an owner")
	}
}

// Independent refusals of selected owners, a deselected owner's failed probe
// and the native assessment are all reported, owners in name order.
func TestDeveloperIdentityScopedRefusalsAreCollected(t *testing.T) {
	f := newScopedIdentityFixture(t, "", identityAppliedSelection("sample", "second"))
	testkit.WriteFile(t, filepath.Join(f.repository, "config/profiles/sample/runtime.sh"), []byte("#!/bin/sh\nexit 64\n"), 0o700)
	f.addOwner(t, "second", []byte("#!/bin/sh\necho null\n"))
	f.write("extra-observe.json", `not an observation`, 0o600)
	if err := os.MkdirAll(filepath.Join(f.guest, "home/next"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := f.plan(t)
	if err == nil {
		t.Fatal("refusals were not reported")
	}
	text := err.Error()
	order := []string{"profile extra:", "profile sample:", "profile second: invalid profile identity recipe", "destination home already exists"}
	last := -1
	for _, want := range order {
		at := strings.Index(text, want)
		if at < 0 || at < last {
			t.Fatalf("refusal %q missing or out of order in %q", want, text)
		}
		last = at
	}
}

type identitySweepState struct {
	f              identityFixture
	proof, binding string
}

// Every native call of the rename is a cut point; resuming through the host
// marker proof converges with the planned owners and selection only.
func TestDeveloperIdentityScopedInterruptionSweep(t *testing.T) {
	interrupt.Sweep(t, interrupt.Case[*identitySweepState]{
		Setup: func(t *testing.T) *identitySweepState {
			f := newScopedIdentityFixture(t, "extra", identityAppliedSelection("sample"))
			f.write("extra-observe.json", `{"state":"absent","actual":"","desired":""}`, 0o600)
			plan, err := f.plan(t)
			if err != nil {
				t.Fatal(err)
			}
			// Recovery must not consult the guest facts again.
			f.executor().selection = identitySelectionExit(1)
			return &identitySweepState{f: f, proof: plan.CompletionProof(), binding: plan.Binding()}
		},
		Run: func(t *testing.T, s *identitySweepState, in *interrupt.Injector) interrupt.Outcome {
			executor := s.f.executor()
			executor.hit = in.Hit
			defer func() { executor.hit = nil }()
			plan, err := s.f.runtime.PrepareDeveloperIdentityProof(context.Background(), s.proof, s.binding)
			if err == nil && plan != nil {
				if err = s.f.runtime.AdvanceDeveloperIdentity(context.Background(), plan); err == nil {
					err = s.f.runtime.FinishDeveloperIdentity(context.Background(), plan)
				}
			}
			return interrupt.Outcome{Err: err}
		},
		Signature: func(t *testing.T, s *identitySweepState) any {
			read := func(name string) string {
				payload, err := os.ReadFile(filepath.Join(s.f.guest, name))
				if err != nil {
					return "<" + err.Error() + ">"
				}
				return string(payload)
			}
			var selections []string
			for _, call := range s.f.hookCalls(t) {
				if fields := strings.SplitN(call, " ", 3); !slices.Contains(selections, fields[0]+" "+fields[2]) {
					selections = append(selections, fields[0]+" "+fields[2])
				}
			}
			slices.Sort(selections)
			_, journal := os.Lstat(filepath.Join(s.f.guest, "var/lib/subyard/developer-identity/transition.json"))
			return []string{read("etc/passwd"), read("etc/group"), read("etc/sample-owner"), read("etc/extra-owner"), read("account-tools.log"), strings.Join(selections, ","), strconv.FormatBool(os.IsNotExist(journal)), strconv.Itoa(s.f.executor().reads)}
		},
		Completed: func(t *testing.T, s *identitySweepState, o interrupt.Outcome) {
			if o.Err != nil {
				t.Fatal(o.Err)
			}
			if !s.f.rebound(t, "sample") || s.f.rebound(t, "extra") {
				t.Fatal("rename did not rebind exactly the planned owner")
			}
		},
		Interrupted: func(t *testing.T, _ *identitySweepState, p interrupt.Point, o interrupt.Outcome) {
			if !errors.Is(o.Err, interrupt.ErrInjected) {
				t.Fatalf("%s: %v", p, o.Err)
			}
		},
		Resumed: func(t *testing.T, _ *identitySweepState, p interrupt.Point, o interrupt.Outcome) {
			if o.Err != nil {
				t.Fatalf("%s: resume: %v", p, o.Err)
			}
		},
		MinPoints: 8,
		Require:   []string{"recover-observe", "begin", "account", "commit", "finish"},
	})
}
