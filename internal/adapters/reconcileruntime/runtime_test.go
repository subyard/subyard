package reconcileruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/incusclient"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/setup"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/previewroute"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

func TestSecurityAssessmentDoesNotRenderDrift(t *testing.T) {
	var stdout, stderr bytes.Buffer
	runtime := Runtime{
		RepositoryRoot: testkit.TempDir(t), Stdout: &stdout, Stderr: &stderr,
		Yard: domain.Context{YardName: "sample", IncusProject: "subyard-sample", YardInstanceName: "yard-sample"},
		Incus: &testkit.Incus{Reconcile: ports.ReconcileState{
			ProjectFound: true, InstanceFound: true,
			Instance: ports.InstanceInfo{Devices: map[string]map[string]string{
				"sample-relay": {"type": "proxy", "listen": "udp:192.0.2.1:41999", "connect": "udp:10.80.0.2:41999"},
			}},
		}},
	}
	converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageSecurity)
	if err != nil || converged {
		t.Fatalf("security drift: converged=%v, err=%v", converged, err)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("assessment rendered drift: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageSecurity); err == nil {
		t.Fatal("security operation accepted an undeclared public proxy")
	}
	if !strings.Contains(stderr.String(), `proxy device "sample-relay" is not loopback-only or declared by an active resource`) {
		t.Fatalf("security operation omitted its diagnostic: %q", stderr.String())
	}
}

func TestProfileServiceObservationSeparatesDriftFromProbeFailure(t *testing.T) {
	root := testkit.TempDir(t)
	script := filepath.Join(root, "scripts/profile-services.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
		t.Fatal(err)
	}
	events := filepath.Join(root, "events")
	testkit.WriteFile(t, script, []byte("#!/bin/bash\nprintf '%s:%s%s' \"$1\" \"$SUBYARD_PROFILE_STOPPED\" \"$SUBYARD_PROFILE_POST_APPLY\" >> \"$EVENTS\"\n[ \"$SUBYARD_PROFILE_DIAGNOSTICS\" = 1 ] || exit 2\necho 'profile service check owner=sample native-exit=1 reason=boot-dependency-unloaded' >&2\nexit 1\n"), 0o700)
	runtime := Runtime{RepositoryRoot: root, Environment: []string{"PATH=" + os.Getenv("PATH"), "EVENTS=" + events}, Incus: &testkit.Incus{Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Status: "stopped", Config: map[string]string{"user.subyard.managed": "true", "user.subyard.initialized": "true", "user.subyard.desired_power": "stopped"}}}}}
	observed, failure := runtime.ObserveStage(context.Background(), ports.ReconcileStageProfileServices)
	data, readErr := os.ReadFile(events)
	if failure != nil || observed.Owner != "sample" || observed.NativeExit != 1 || observed.Reason != "boot-dependency-unloaded" || readErr != nil || string(data) != "--check:1" {
		t.Fatalf("original single stopped check changed: %#v %v %q %v", observed, failure, data, readErr)
	}
	if converged, err := runtime.VerifyStage(context.Background(), ports.ReconcileStageProfileServices); err != nil || converged {
		t.Fatalf("post-apply check lost drift: %t %v", converged, err)
	}
	if data, _ = os.ReadFile(events); string(data) != "--check:1--check:11" {
		t.Fatalf("post-apply check environment: %q", data)
	}
	for _, code := range []int{1, 17} {
		err := exec.Command("bash", "-c", "exit "+strconv.Itoa(code)).Run()
		output := fmt.Sprintf("profile service check owner=sample native-exit=%d\n", code)
		observation, observedErr := profileServiceObservation(output, false, err)
		if observation.Converged || observation.Owner != "sample" || observation.NativeExit != code || (observedErr == nil) != (code == 1) {
			t.Fatalf("native disposition lost: %#v %v", observation, observedErr)
		}
		for _, reason := range []string{"boot-link-missing", "boot-link-target-mismatch", "unit-fragment-mismatch", "boot-dependency-unloaded", "unit-inactive", "transport-unavailable", "loaded-configuration-mismatch"} {
			withReason := strings.TrimSuffix(output, "\n") + " reason=" + reason + "\n"
			observation, observedErr := profileServiceObservation(withReason, false, err)
			if observation.Reason != reason || observation.NativeExit != code || (observedErr == nil) != (code == 1) {
				t.Fatalf("readiness reason lost: %#v %v", observation, observedErr)
			}
		}
		for _, invalid := range []string{"private-canary", output + "private-canary\n", "profile service check owner=../private-canary native-exit=1"} {
			_, failure := profileServiceObservation(invalid, false, err)
			if failure == nil || strings.Contains(failure.Error(), "private-canary") {
				t.Fatalf("dispatcher failure classified as drift or leaked: %v", failure)
			}
		}
		for _, suffix := range []string{" reason=private-canary", " reason=unit-inactive reason=unit-inactive", " unit-inactive", " reason="} {
			_, failure := profileServiceObservation(strings.TrimSuffix(output, "\n")+suffix, false, err)
			if failure == nil || strings.Contains(failure.Error(), "private-canary") {
				t.Fatalf("invalid readiness record admitted or leaked: %v", failure)
			}
		}
		if _, failure := profileServiceObservation(output, true, err); failure == nil {
			t.Fatal("oversized readiness record admitted")
		}
	}
	observation, err := profileServiceObservation("", false, nil)
	if err != nil || !observation.Converged || observation.Advisories != nil {
		t.Fatalf("successful check changed: %#v %v", observation, err)
	}
	advisories := "profile service advisory owner=telemetry code=storage-capacity\nprofile service advisory owner=telemetry code=private-canary\nprivate-canary\n"
	observation, err = profileServiceObservation(advisories, false, nil)
	if err != nil || !observation.Converged || len(observation.Advisories) != 1 || observation.Advisories[0] != (ports.ProfileAdvisory{Owner: "telemetry", Code: "storage-capacity"}) {
		t.Fatalf("converged advisory: %#v %v", observation, err)
	}
	if observation, _ = profileServiceObservation(advisories, true, nil); observation.Advisories != nil {
		t.Fatal("oversized advisory output admitted")
	}
}

func TestScopedProfileServiceObservationRetainsOneBoundedCheck(t *testing.T) {
	root := testkit.TempDir(t)
	script := filepath.Join(root, "scripts/profile-services.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
		t.Fatal(err)
	}
	events := filepath.Join(root, "events")
	testkit.WriteFile(t, script, []byte("#!/bin/bash\nprintf '%s:%s:%s%s\\n' \"$1\" \"$2\" \"$SUBYARD_PROFILE_DIAGNOSTICS\" \"$SUBYARD_PROFILE_POST_APPLY\" >> \"$EVENTS\"\necho 'profile service check owner=sample native-exit=1 reason=unit-inactive' >&2\nexit 1\n"), 0o700)
	runtime := Runtime{RepositoryRoot: root, Environment: []string{"PATH=" + os.Getenv("PATH"), "EVENTS=" + events}}
	observation, err := runtime.ProfileServiceObservation(context.Background(), "sample")
	data, readErr := os.ReadFile(events)
	if err != nil || observation.Converged || observation.Reason != "unit-inactive" || readErr != nil || string(data) != "--check:sample:1\n" {
		t.Fatalf("scoped observation=%#v err=%v events=%q read=%v", observation, err, data, readErr)
	}
	converged, err := runtime.ProfileServiceConverged(context.Background(), "sample")
	if err != nil || converged {
		t.Fatalf("scoped convergence lost drift: %t %v", converged, err)
	}
	converged, err = runtime.ProfileServicePostApplyConverged(context.Background(), "sample")
	if data, _ = os.ReadFile(events); err != nil || converged || !strings.HasSuffix(string(data), "--check:sample:1\n--check:sample:11\n") {
		t.Fatalf("scoped post-apply check: %t %v %q", converged, err, data)
	}
}

func TestApplyProfileServiceRemovesOnlyTheNamedProfileWithItsArtifacts(t *testing.T) {
	root := testkit.TempDir(t)
	script := filepath.Join(root, "scripts/profile-services.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
		t.Fatal(err)
	}
	events := filepath.Join(root, "events")
	testkit.WriteFile(t, script, []byte("#!/bin/bash\nprintf '%s|%s\\n' \"$*\" \"${SUBYARD_TEARDOWN_ARTIFACTS-unset}\" >> \"$EVENTS\"\n"), 0o700)
	runtime := Runtime{RepositoryRoot: root, Environment: []string{"PATH=" + os.Getenv("PATH"), "EVENTS=" + events}, Stderr: &bytes.Buffer{}}
	if err := runtime.ApplyProfileService(context.Background(), "sample", []ports.TeardownArtifact{{Path: "/synthetic/sample.json"}}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ApplyProfileService(context.Background(), "sample", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(events)
	if err != nil || !strings.HasPrefix(string(data), "--remove sample|[{") || !strings.Contains(string(data), "/synthetic/sample.json") || !strings.HasSuffix(string(data), "\n--yes sample|unset\n") {
		t.Fatalf("profile service applies: %q %v", data, err)
	}
}

func TestRefreshProfilesRunsTheInitRefreshAction(t *testing.T) {
	root := testkit.TempDir(t)
	script := filepath.Join(root, "scripts/profile-services.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, script, []byte("#!/bin/bash\nprintf 'refresh %s\\n' \"$*\" >&2\nexit 1\n"), 0o700)
	var stderr bytes.Buffer
	runtime := Runtime{RepositoryRoot: root, Environment: []string{"PATH=" + os.Getenv("PATH")}, Stderr: &stderr}
	if err := runtime.RefreshProfiles(context.Background()); err == nil || stderr.String() != "refresh --init-refresh\n" {
		t.Fatalf("refresh: err=%v stderr=%q", err, stderr.String())
	}
}

type networkPolicyFixture struct {
	checkErr  error
	ensureErr error
	startErr  error
	checked   []yardnetwork.Yard
	ensured   []yardnetwork.Yard
	started   []yardnetwork.Yard
}

func (fixture *networkPolicyFixture) Check(_ context.Context, yard yardnetwork.Yard) error {
	fixture.checked = append(fixture.checked, yard)
	return fixture.checkErr
}

func (fixture *networkPolicyFixture) Ensure(_ context.Context, yard yardnetwork.Yard) error {
	fixture.ensured = append(fixture.ensured, yard)
	return fixture.ensureErr
}

func (fixture *networkPolicyFixture) WithStart(
	_ context.Context,
	yard yardnetwork.Yard,
	start func() error,
) error {
	fixture.started = append(fixture.started, yard)
	if fixture.startErr != nil {
		return fixture.startErr
	}
	return start()
}

func TestNetworkPolicyStageMapsDriftAndUsesResolvedYard(t *testing.T) {
	yard := domain.Context{
		YardName: "demo", IncusProject: "subyard-demo",
		YardInstanceName: "yard-demo", IncusBridge: "incusbr0",
	}
	want := yardnetwork.Yard{
		Name: "demo", Project: "subyard-demo", Instance: "yard-demo", Network: "incusbr0",
	}
	policy := &networkPolicyFixture{checkErr: yardnetwork.ErrNotConverged}
	runtime := Runtime{Yard: yard, NetworkPolicy: policy, Incus: &testkit.Incus{}}

	converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageNetworkPolicy)
	if err != nil || converged {
		t.Fatalf("drift result = converged %v, err %v", converged, err)
	}
	if len(policy.checked) != 1 || policy.checked[0] != want {
		t.Fatalf("checked yards = %#v, want %#v", policy.checked, want)
	}
	// Host egress rules behind the policy, such as a removed service still
	// applied, are drift too.
	policy.checkErr = fmt.Errorf("%w: host egress rules differ", yardnetwork.ErrEgressNotConverged)
	if converged, err = runtime.CheckStage(context.Background(), ports.ReconcileStageNetworkPolicy); err != nil || converged {
		t.Fatalf("egress drift result = converged %v, err %v", converged, err)
	}

	policy.checkErr = nil
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageNetworkPolicy); err != nil {
		t.Fatal(err)
	}
	if len(policy.ensured) != 1 || policy.ensured[0] != want {
		t.Fatalf("ensured yards = %#v, want %#v", policy.ensured, want)
	}
	converged, err = runtime.VerifyStage(context.Background(), ports.ReconcileStageNetworkPolicy)
	if err != nil || !converged {
		t.Fatalf("verified result = converged %v, err %v", converged, err)
	}
}

type stagedNetworkPolicyFixture struct {
	networkPolicyFixture
	stage yardnetwork.StagePlan
}

func (fixture *stagedNetworkPolicyFixture) PlanStage(context.Context, yardnetwork.Yard) (yardnetwork.StagePlan, error) {
	return fixture.stage, nil
}

func (fixture *stagedNetworkPolicyFixture) EnsureInit(ctx context.Context, yard yardnetwork.Yard) error {
	return fixture.Ensure(ctx, yard)
}

// The stage plan decides the network-policy stage: unsaved declared pairs
// keep it pending, so init plans the pairs it saves, and its refusals refuse.
func TestNetworkPolicyStageFollowsItsPlan(t *testing.T) {
	policy := &stagedNetworkPolicyFixture{stage: yardnetwork.StagePlan{Work: true,
		Pairs: [2][]yardnetwork.Pair{{{From: "demo", To: "broker", Protocol: "tcp", Port: 22, Profile: "client"}}}}}
	runtime := Runtime{Yard: domain.Context{YardName: "demo", IncusProject: "subyard-demo", YardInstanceName: "yard-demo", IncusBridge: "incusbr0"},
		NetworkPolicy: policy, Incus: &testkit.Incus{}}
	if converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageNetworkPolicy); err != nil || converged {
		t.Fatalf("unsaved pair: converged %v, err %v", converged, err)
	}
	refusal := errors.New("planner refusal")
	policy.stage = yardnetwork.StagePlan{Refusal: refusal}
	if converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageNetworkPolicy); err != refusal || converged {
		t.Fatalf("refusal: converged %v, err %v", converged, err)
	}
	policy.stage = yardnetwork.StagePlan{}
	if converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageNetworkPolicy); err != nil || !converged {
		t.Fatalf("saved pairs: converged %v, err %v", converged, err)
	}
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageNetworkPolicy); err != nil || len(policy.ensured) != 1 {
		t.Fatalf("apply = %v, ensured %v", err, policy.ensured)
	}
}

func TestNetworkPolicyApplyWaitsForRunningTargetVMOnly(t *testing.T) {
	ensureErr := errors.New("network policy apply failed")
	for _, scenario := range []struct {
		name, status        string
		kind                domain.YardKind
		instanceErr, ensure error
		probes              int
	}{
		{name: "running VM", kind: domain.YardVM, status: "Running", probes: 1},
		{name: "container", kind: domain.YardContainer, status: "Running"},
		{name: "stopped VM", kind: domain.YardVM, status: "Stopped"},
		{name: "absent VM", kind: domain.YardVM, instanceErr: ports.ErrInstanceNotFound},
		{name: "failed ensure", kind: domain.YardVM, status: "Running", ensure: ensureErr},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			previewLoopbackFixture(t)
			policy := &networkPolicyFixture{ensureErr: scenario.ensure}
			fixture := &vmAgentFixture{
				probe: func(context.Context, int) error {
					if len(policy.ensured) != 1 || policy.ensureErr != nil {
						t.Fatalf("agent probed before successful network apply: %+v", policy)
					}
					return nil
				},
				state: func(int) (string, error) { return scenario.status, scenario.instanceErr },
			}
			runtime := vmAgentFixtureRuntime(fixture)
			runtime.Yard.YardKind = scenario.kind
			runtime.NetworkPolicy = policy
			err := runtime.ApplyStage(context.Background(), ports.ReconcileStageNetworkPolicy)
			if err != scenario.ensure || fixture.probes != scenario.probes || len(policy.ensured) != 1 {
				t.Fatalf("network apply: error=%v probes=%d ensured=%v", err, fixture.probes, policy.ensured)
			}
		})
	}
}

func TestProvisionCheckReturnsAgentErrorWithoutWaiting(t *testing.T) {
	runtime, incus, _ := provisionDiagnosticFixture(t)
	runtime.Yard.YardKind = domain.YardVM
	incus.Reconcile.Instance.Type = domain.YardVM
	agentErr := errors.New("VM agent isn't currently running")
	incus.ExecSteps = []testkit.IncusExecStep{{Err: agentErr}}
	fixture := &vmAgentFixture{
		Incus: incus,
		probe: func(context.Context, int) error {
			t.Fatal("read-only provision check waited for the agent")
			return nil
		},
	}
	runtime.Executor = fixture
	ready, err := runtime.CheckStage(context.Background(), ports.ReconcileStageProvision)
	if ready || err != agentErr || len(incus.ExecCalls) != 1 || fixture.probes != 0 {
		t.Fatalf("provision check: ready=%v error=%v commands=%d probes=%d", ready, err, len(incus.ExecCalls), fixture.probes)
	}
}

func TestNetworkStartWrapperChecksPolicyBeforeCallback(t *testing.T) {
	policy := &networkPolicyFixture{}
	runtime := Runtime{
		NetworkPolicy: policy,
		Yard: domain.Context{
			YardName: "default", IncusProject: "subyard",
			YardInstanceName: "yard", IncusBridge: "incusbr0",
		},
	}
	called := false
	if err := runtime.withNetworkStart(context.Background(), func() error {
		called = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !called || len(policy.started) != 1 {
		t.Fatalf("start callback=%v policy starts=%#v", called, policy.started)
	}

	policy.startErr = errors.New("unsafe policy")
	called = false
	if err := runtime.withNetworkStart(context.Background(), func() error {
		called = true
		return nil
	}); err == nil || called {
		t.Fatalf("policy failure reached start callback: called=%v err=%v", called, err)
	}
}

func TestResetTeardownUsesNetworkPolicyBoundary(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "teardown-called")
	if err := os.WriteFile(filepath.Join(root, "scripts", "teardown-physical.sh"), []byte(
		"#!/bin/sh\n[ \"$SUBYARD_TEARDOWN_ARTIFACTS\" = \"$EXPECTED_TEARDOWN_ARTIFACTS\" ] || exit 91\n: > \"$TEARDOWN_MARKER\"\n",
	), 0o700); err != nil {
		t.Fatal(err)
	}
	policy := &networkPolicyFixture{startErr: errors.New("policy incomplete")}
	runtime := Runtime{
		RepositoryRoot: root, Environment: []string{"TEARDOWN_MARKER=" + marker, "EXPECTED_TEARDOWN_ARTIFACTS=[]"}, NetworkPolicy: policy,
		Incus: &testkit.Incus{}, TeardownResources: []ports.TeardownResource{},
		TeardownArtifacts: []ports.TeardownArtifact{},
		Yard: domain.Context{
			YardName: "default", IncusProject: "subyard",
			YardInstanceName: "yard", IncusBridge: "incusbr0",
		},
	}
	if err := runtime.Teardown(context.Background()); err == nil || !strings.Contains(err.Error(), "policy incomplete") {
		t.Fatalf("reset teardown policy failure = %v", err)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("policy failure reached teardown script: %v", err)
	}

	policy.startErr = nil
	if err := runtime.Teardown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil || len(policy.started) != 2 {
		t.Fatalf("guarded teardown marker=%v policy calls=%#v", err, policy.started)
	}
	testkit.WriteFile(t, filepath.Join(root, "scripts", "teardown-physical.sh"), []byte("#!/bin/sh\nexit 75\n"), 0700)
	if err := runtime.Teardown(context.Background()); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("physical stale refusal lost its error type: %v", err)
	}
}

type resetSharedInventoryFixture struct {
	*testkit.Incus
	before, after []ports.TeardownResource
	reads         int
}

func (fixture *resetSharedInventoryFixture) TeardownSharedInventory(context.Context, string, string) ([]ports.TeardownResource, error) {
	fixture.reads++
	if fixture.reads == 1 {
		return fixture.before, nil
	}
	return fixture.after, nil
}

func TestResetTeardownRetainsApprovedBackupPoolAndHostProfile(t *testing.T) {
	pool := ports.TeardownResource{Kind: "pool", Name: "default", Binding: "pool-original", UsedBy: []string{"/1.0/storage-pools/default/volumes/custom/cleanup-backup?project=default"}}
	profile := ports.TeardownResource{Kind: "host-profile", Name: "default", Binding: "profile-original", Bindings: []string{"root-removed", "nic-removed", "both-removed"}}
	for _, test := range []struct {
		name    string
		change  func([]ports.TeardownResource) []ports.TeardownResource
		wantErr bool
	}{
		{name: "unchanged"},
		{name: "approved-device-removal", change: func(resources []ports.TeardownResource) []ports.TeardownResource {
			resources[1].Binding = "both-removed"
			return resources
		}},
		{name: "foreign-profile-change", wantErr: true, change: func(resources []ports.TeardownResource) []ports.TeardownResource {
			resources[1].Binding = "foreign-profile"
			return resources
		}},
		{name: "foreign-profile-added", wantErr: true, change: func(resources []ports.TeardownResource) []ports.TeardownResource {
			resources[1].Name = "foreign"
			return resources
		}},
		{name: "pool-changed", wantErr: true, change: func(resources []ports.TeardownResource) []ports.TeardownResource {
			resources[0].Binding = "foreign-pool"
			return resources
		}},
		{name: "selected-resource-remains", wantErr: true, change: func(resources []ports.TeardownResource) []ports.TeardownResource {
			return append(resources, ports.TeardownResource{Kind: "project", Name: "selected", Binding: "project-original"})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := testkit.TempDir(t)
			if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(root, "scripts", "teardown-physical.sh"), []byte("#!/bin/sh\nexit 0\n"), 0700)
			approved := []ports.TeardownResource{pool, profile, {Kind: "project", Name: "selected", Binding: "project-original"}}
			remaining := []ports.TeardownResource{pool, profile}
			if test.change != nil {
				remaining = test.change(remaining)
			}
			incus := &resetSharedInventoryFixture{Incus: &testkit.Incus{}, before: approved, after: remaining}
			policy := &networkPolicyFixture{}
			runtime := Runtime{RepositoryRoot: root, Incus: incus, NetworkPolicy: policy,
				TeardownResources: approved, TeardownArtifacts: []ports.TeardownArtifact{},
				Yard: domain.Context{YardName: "selected", IncusProject: "subyard-selected", YardInstanceName: "yard-selected"}}
			err := runtime.Teardown(context.Background())
			if (err != nil) != test.wantErr || incus.reads != 2 || len(policy.started) != 1 {
				t.Fatalf("reset retention: err=%v wantErr=%v reads=%d starts=%d", err, test.wantErr, incus.reads, len(policy.started))
			}
		})
	}
}

func TestTestVMBackendStartUsesNetworkPolicy(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "lifecycle-guard.sh"), []byte(
		"#!/bin/sh\nexit 0\n",
	), 0o700); err != nil {
		t.Fatal(err)
	}
	policy := &networkPolicyFixture{}
	runtime := Runtime{
		RepositoryRoot: root, NetworkPolicy: policy,
		Yard: domain.Context{
			YardName: "default", IncusProject: "subyard",
			YardInstanceName: "yard", IncusBridge: "incusbr0",
		},
	}
	backend, err := runtime.testVMBackend(domain.PowerRunning)
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(policy.started) != 1 {
		t.Fatalf("test VM backend start was not network-gated: %#v", policy.started)
	}
}

func TestProbeConvergedClassifiesExitStatus(t *testing.T) {
	exit := func(code string) error {
		return exec.Command("sh", "-c", "exit "+code).Run()
	}
	tests := []struct {
		name    string
		err     error
		want    bool
		wantErr bool
	}{
		{name: "success", want: true},
		{name: "drift", err: exit("1")},
		{name: "other exit", err: exit("17"), wantErr: true},
		{name: "non-exit error", err: errors.New("probe unavailable"), wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			converged, err := probeConverged(test.err)
			if converged != test.want || (err != nil) != test.wantErr {
				t.Fatalf("converged=%v error=%v, want converged=%v error=%v",
					converged, err, test.want, test.wantErr)
			}
		})
	}
}

func TestInstallIncusUsesConfiguredSRVPool(t *testing.T) {
	actor, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	root := testkit.TempDir(t)
	scripts := filepath.Join(root, "scripts")
	if err := os.Mkdir(scripts, 0o700); err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(root, "storage-pool")
	testkit.WriteFile(t, filepath.Join(scripts, "01-install-incus.sh"), []byte(
		"#!/bin/sh\nprintf '%s\\n' \"${STORAGE_POOL:-}\" \"${SUBYARD_USER:-${SUDO_USER:-${USER:-root}}}\" \"$@\" > \"$CAPTURE\"\n",
	), 0o700)
	runtime := Runtime{
		RepositoryRoot: root,
		Environment:    []string{"CAPTURE=" + capture, "SUDO_USER=subyard-no-such-operator", "USER=root"},
		Incus:          &testkit.Incus{},
		SRVPool:        "nested-e2e",
	}
	if err := runtime.installIncus(context.Background()); err != nil {
		t.Fatal(err)
	}
	pool, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if string(pool) != "nested-e2e\n"+actor.Username+"\n--yes\n--operator-uid="+strconv.Itoa(os.Getuid())+"\n" {
		t.Fatalf("installer did not retain configured storage pool and kernel actor: %q", pool)
	}
}

func TestPowerImportIsNativeAcrossRegisteredLocalYards(t *testing.T) {
	incus := &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus"},
		Instances: map[string]ports.InstanceInfo{
			"subyard/yard": {Name: "yard", Project: "subyard", Status: "Running"},
			"subyard-demo/yard-demo": {
				Name: "yard-demo", Project: "subyard-demo", Status: "Stopped",
				Config: map[string]string{
					"user.subyard.managed": "true", "user.subyard.initialized": "false",
					"user.subyard.desired_power": "stopped", "user.subyard.name": "demo",
					"user.subyard.bridge": "old", "boot.autostart": "true",
				},
			},
		},
	}
	runtime := Runtime{
		Incus: incus, ConfigWriter: incus,
		PowerYards: []domain.Context{
			{YardName: "default", IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0"},
			{YardName: "demo", IncusProject: "subyard-demo", YardInstanceName: "yard-demo", IncusBridge: "incusbr1"},
			{YardName: "remote", AccessKind: domain.AccessRemote},
		},
	}
	assertStage(t, runtime, "power-import", false, "pending native import")
	if err := runtime.ApplyStage(context.Background(), "power-import"); err != nil {
		t.Fatal(err)
	}
	if len(incus.ConfigUpdates) != 2 ||
		incus.Instances["subyard/yard"].Config["user.subyard.desired_power"] != "running" ||
		incus.Instances["subyard-demo/yard-demo"].Config["user.subyard.name"] != "demo" {
		t.Fatalf("registered power state was not imported atomically: %#v", incus.ConfigUpdates)
	}
	assertStage(t, runtime, "power-import", true, "completed native import")
	broken := incus.Instances["subyard-demo/yard-demo"]
	broken.Config["user.subyard.managed"] = "invalid"
	incus.Instances["subyard-demo/yard-demo"] = broken
	if _, err := runtime.CheckStage(context.Background(), "power-import"); err == nil {
		t.Fatal("invalid managed metadata was treated as convergence")
	}
}

func TestGitIdentityProbeUsesTypedInstanceState(t *testing.T) {
	incus := &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus"},
		Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{
			Status: "Running",
		}},
		ExecSteps: []testkit.IncusExecStep{{Result: ports.InstanceExecResult{}}},
	}
	runtime := Runtime{
		Incus: incus, Executor: incus,
		Yard:        domain.Context{IncusProject: "subyard", YardInstanceName: "yard"},
		Environment: []string{"DEV_USER=developer"},
	}
	assertStage(t, runtime, "git-identity", true, "running yard with git config")
	if calls := incus.ExecCalls; len(calls) != 1 ||
		!slices.Equal(calls[0].Request.Command, []string{"git", "config", "--global", "--fixed-value", "--get-all", "safe.directory", "*"}) ||
		calls[0].Request.Environment["HOME"] != "/home/developer" || calls[0].Request.User != 1000 {
		t.Fatalf("unexpected git identity probe: %#v", calls)
	}
	incus.ExecSteps = []testkit.IncusExecStep{{
		Result: ports.InstanceExecResult{ExitCode: 1}, Err: errors.New("missing"),
	}}
	assertStage(t, runtime, "git-identity", false, "running yard without git config")

	incus.Reconcile.Instance = ports.InstanceInfo{Status: "Stopped", Config: map[string]string{
		"user.subyard.managed": "true", "user.subyard.initialized": "true",
		"user.subyard.desired_power": "stopped",
	}}
	assertStage(t, runtime, "git-identity", true, "intentionally stopped yard")
	incus.Reconcile.Instance.Config["user.subyard.desired_power"] = "running"
	assertStage(t, runtime, "git-identity", false, "unexpected stopped yard")
}

func TestIntentionallyStoppedShortcutPhaseMatrix(t *testing.T) {
	tests := []struct {
		name    string
		status  string
		managed string
		init    string
		desired string
		want    bool
	}{
		{name: "exact stopped intent", status: "Stopped", managed: "true", init: "true", desired: "stopped", want: true},
		{name: "running physical state", status: "Running", managed: "true", init: "true", desired: "stopped"},
		{name: "managed absent", status: "Stopped", init: "true", desired: "stopped"},
		{name: "managed empty", status: "Stopped", init: "true", desired: "stopped"},
		{name: "initialized false", status: "Stopped", managed: "true", init: "false", desired: "stopped"},
		{name: "desired running", status: "Stopped", managed: "true", init: "true", desired: "running"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			instance := ports.InstanceInfo{Status: test.status, Config: map[string]string{
				"user.subyard.managed":       test.managed,
				"user.subyard.initialized":   test.init,
				"user.subyard.desired_power": test.desired,
				"user.subyard.bridge":        "",
				"boot.autostart":             "true",
			}}
			if test.name == "managed absent" {
				delete(instance.Config, "user.subyard.managed")
			}
			if got := instanceIntentionallyStopped(instance); got != test.want {
				t.Fatalf("shortcut=%v, want %v", got, test.want)
			}
		})
	}
}

func TestPowerProbeSeparatesInstallFromFinalMetadata(t *testing.T) {
	root := testkit.TempDir(t)
	bin := filepath.Join(root, "bin")
	installed := filepath.Join(root, "installed")
	for _, directory := range []string{
		bin, installed, filepath.Join(root, "config", "systemd"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, contents string, mode os.FileMode) {
		t.Helper()
		testkit.WriteFile(t, path, []byte(contents), mode)
	}
	reconcilerSource := filepath.Join(root, "yard-engine")
	reconciler := filepath.Join(installed, "yard-boot-reconcile")
	unit := filepath.Join(installed, "subyard-power-reconcile.service")
	repository, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	templateBytes, err := os.ReadFile(filepath.Join(repository, "config", "systemd", "subyard-power-reconcile.service.in"))
	if err != nil {
		t.Fatal(err)
	}
	template := string(templateBytes)
	write(filepath.Join(root, "config", "systemd", "subyard-power-reconcile.service.in"),
		template, 0o600)
	dropInTemplate, err := os.ReadFile(filepath.Join(repository, "config", "systemd", "subyard-nftables-egress.conf.in"))
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(root, "config", "systemd", "subyard-nftables-egress.conf.in"), string(dropInTemplate), 0o600)
	watchTemplate, err := os.ReadFile(filepath.Join(repository, "config", "systemd", "subyard-guest-reset-watch.service.in"))
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(root, "config", "systemd", "subyard-guest-reset-watch.service.in"), string(watchTemplate), 0o600)
	contracts, err := ownerpublication.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := ownerpublication.Encode(contracts)
	if err != nil {
		t.Fatal(err)
	}
	write(reconcilerSource, `#!/bin/sh
set -eu
case "$*" in
  _publication-contracts) printf '%s\n' '`+snapshot+`' ;;
  "_network-lock ensure" | "_network-egress apply") ;;
  *) exit 64 ;;
esac
`, 0o700)
	write(filepath.Join(bin, "id"), `#!/bin/sh
if [ "${1:-}" = -u ]; then printf '0\n'; else exec /usr/bin/id "$@"; fi
`, 0o700)
	write(filepath.Join(bin, "install"), `#!/bin/bash
set -eu
args=()
while [ "$#" -gt 0 ]; do
  case "$1" in -o|-g) shift 2 ;; *) args+=("$1"); shift ;; esac
done
exec /usr/bin/install "${args[@]}"
`, 0o700)
	write(filepath.Join(bin, "systemctl"), `#!/bin/sh
set -eu
case "$*" in
  "show subyard-power-reconcile.service --property=LoadState --property=NeedDaemonReload")
    printf 'LoadState=%s\nNeedDaemonReload=%s\n' "$POWER_LOAD_STATE" "$POWER_NEED_RELOAD"
    ;;
  "show subyard-guest-reset-watch.service --property=LoadState --property=NeedDaemonReload")
    printf 'LoadState=loaded\nNeedDaemonReload=no\n'
    ;;
  "is-enabled --quiet subyard-power-reconcile.service" | "is-enabled --quiet subyard-guest-reset-watch.service") ;;
  "is-active --quiet incus.service") exit 3 ;;
  daemon-reload) ;;
  *) exit 2 ;;
esac
`, 0o700)

	incus := &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus"},
		Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{
			Config: map[string]string{
				"user.subyard.managed": "true", "user.subyard.initialized": "true",
				"user.subyard.desired_power": "running", "user.subyard.bridge": "incusbr0",
				"boot.autostart": "false",
			},
		}},
	}
	runtime := Runtime{RepositoryRoot: root, Incus: incus, Environment: []string{
		"PATH=" + bin, "SUBYARD_POWER_RECONCILER_PATH=" + reconciler,
		"SUBYARD_POWER_ENGINE_SOURCE=" + reconcilerSource, "SUBYARD_POWER_UNIT_PATH=" + unit,
		"POWER_LOAD_STATE=loaded", "POWER_NEED_RELOAD=no",
	}}
	// Run the real installer with a fixture engine and manager, keeping every
	// write under the private root and never invoking host sudo or systemd.
	installer := exec.Command("bash", "-c", `
set -euo pipefail
. "$1/tests/helpers/test-context.sh"
setup_test_context "$2/context"
export SUBYARD_USER=root
exec bash "$1/scripts/install-power-reconciler.sh" --yes
`, "_", repository, root)
	installer.Env = append(os.Environ(), runtime.Environment...)
	installer.Env = append(installer.Env, "PATH="+bin+":"+os.Getenv("PATH"),
		"SUBYARD_POWER_LIBEXEC_DIR="+installed)
	if output, err := installer.CombinedOutput(); err != nil {
		t.Fatalf("fixture install: %v\n%s", err, output)
	}
	bare := strings.ReplaceAll(template, "@SUBYARD_POWER_RECONCILER@", reconciler)
	installedUnit, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	expectedUnit := string(installedUnit)
	assertStage(t, runtime, "power", true, "installed and finalized power state")
	emptySnapshot, err := ownerpublication.Encode(nil)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := base64.StdEncoding.DecodeString(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	wrongEpoch := base64.StdEncoding.EncodeToString([]byte(strings.Replace(string(payload), `"readerEpoch":2`, `"readerEpoch":1`, 1)))
	for _, test := range []struct{ name, contents string }{
		{"bare unit", bare},
		{"wrong contracts", strings.Replace(expectedUnit, snapshot, emptySnapshot, 1)},
		{"wrong reader epoch", strings.Replace(expectedUnit, snapshot, wrongEpoch, 1)},
		{"foreign override", expectedUnit + "ExecStart=/bin/true\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			write(unit, test.contents, 0o644)
			verified, err := runtime.VerifyStage(context.Background(), "power")
			if err != nil || verified {
				t.Fatalf("divergent unit verified=%v error=%v", verified, err)
			}
		})
	}
	write(unit, expectedUnit, 0o644)
	// A missing nftables.service drop-in, as an install interrupted before it
	// or a manual removal leaves, is not converged.
	dropIn := filepath.Join(installed, "nftables.service.d", "subyard-egress.conf")
	installedDropIn, err := os.ReadFile(dropIn)
	if err != nil || string(installedDropIn) != strings.ReplaceAll(string(dropInTemplate), "@SUBYARD_POWER_RECONCILER@", reconciler) {
		t.Fatalf("installed drop-in = %q, %v", installedDropIn, err)
	}
	if err := os.Remove(dropIn); err != nil {
		t.Fatal(err)
	}
	if verified, err := runtime.VerifyStage(context.Background(), "power"); err != nil || verified {
		t.Fatalf("missing drop-in verified=%v error=%v", verified, err)
	}
	write(dropIn, string(installedDropIn), 0o644)
	for _, test := range []struct {
		name       string
		loadState  string
		needReload string
		want       bool
	}{
		{name: "bad setting", loadState: "bad-setting", needReload: "no"},
		{name: "daemon reload pending", loadState: "loaded", needReload: "yes"},
		{name: "fresh loaded unit", loadState: "loaded", needReload: "no", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime.Environment[4] = "POWER_LOAD_STATE=" + test.loadState
			runtime.Environment[5] = "POWER_NEED_RELOAD=" + test.needReload
			verified, err := runtime.VerifyStage(context.Background(), "power")
			if err != nil || verified != test.want {
				t.Fatalf("manager state verified=%v error=%v, want %v", verified, err, test.want)
			}
		})
	}
	runtime.Environment[4] = "POWER_LOAD_STATE=loaded"
	runtime.Environment[5] = "POWER_NEED_RELOAD=no"
	// A released guard keeps only the separate network-guard stage pending: update
	// activation migrates it there, while host-power stays converged.
	guardDirectory := testkit.TempDir(t)
	defer func(previous string) { networkManagerGuardPath = previous }(networkManagerGuardPath)
	networkManagerGuardPath = filepath.Join(guardDirectory, "zz-subyard-unmanaged.conf")
	for _, test := range []struct {
		name, guard string
		want        bool
	}{
		{name: "released guard", guard: "[keyfile]\nunmanaged-devices=type:veth\n\n[device-subyard]\nmatch-device=type:veth\nmanaged=0\n"},
		{name: "current guard", guard: "[device-subyard]\nmatch-device=type:veth,driver:veth\nmanaged=0\n", want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			write(networkManagerGuardPath, test.guard, 0o644)
			verified, err := runtime.VerifyStage(context.Background(), ports.ReconcileStageNetworkGuard)
			if err != nil || verified != test.want {
				t.Fatalf("guard verified=%v error=%v, want %v", verified, err, test.want)
			}
			if power, err := runtime.VerifyStage(context.Background(), "power"); err != nil || !power {
				t.Fatalf("the guard changed host-power convergence: %v %v", power, err)
			}
		})
	}
	incus.Reconcile.Instance.Config["user.subyard.initialized"] = "false"
	assertStage(t, runtime, "power", false, "unfinished desired-power transaction")
	verified, err := runtime.VerifyStage(context.Background(), "power")
	if err != nil || !verified {
		t.Fatalf("fresh install did not verify before finalization: %v, %v", verified, err)
	}
	incus.Reconcile = ports.ReconcileState{}
	verified, err = runtime.VerifyStage(context.Background(), "power")
	if err != nil || !verified {
		t.Fatalf("host service did not verify without the selected yard instance: %v, %v", verified, err)
	}
	incus.Reconcile = ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{
		Config: map[string]string{
			"user.subyard.managed": "true", "user.subyard.initialized": "false",
			"user.subyard.desired_power": "running", "user.subyard.bridge": "incusbr0",
			"boot.autostart": "false",
		},
	}}
	incus.Reconcile.Instance.Config["user.subyard.initialized"] = "true"
	incus.Reconcile.Instance.Config["user.subyard.desired_power"] = "paused"
	assertStage(t, runtime, "power", false, "malformed desired power")
	incus.Reconcile.Instance.Config["user.subyard.desired_power"] = "running"
	incus.Reconcile.Instance.Config["user.subyard.name"] = "ignored-by-init"
	assertStage(t, runtime, "power", true, "init power check ignores yard name")
	incus.Reconcile.Instance.Config["user.subyard.bridge"] = "incusbr1"
	assertStage(t, runtime, "power", false, "wrong effective bridge")
	incus.Reconcile.Instance.Config["user.subyard.bridge"] = "incusbr0"
	incus.Reconcile.Instance.Config["boot.autostart"] = "true"
	assertStage(t, runtime, "power", false, "autostart enabled")
	incus.Reconcile.Instance.Config["boot.autostart"] = "false"
	write(reconciler, "drift\n", 0o700)
	verified, err = runtime.VerifyStage(context.Background(), "power")
	if err != nil || verified {
		t.Fatalf("drifted reconciler passed verification: %v, %v", verified, err)
	}
}

func TestTestVMStageInstallsHostSinkBeforeProducer(t *testing.T) {
	for _, sinkFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("sink-fails-%t", sinkFails), func(t *testing.T) {
			root := testkit.TempDir(t)
			calls := filepath.Join(root, "calls")
			engine := filepath.Join(root, "engine")
			for _, name := range []string{"scripts/e2e-lab", "scripts/lib", "bin"} {
				if err := os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("CALLS", calls)
			testkit.WriteFile(t, engine, []byte("fixture engine\n"), 0700)
			// Supply only the immutable assets the backend hashes before its first native request.
			for _, name := range []string{
				"scripts/e2e-lab/provision.sh", "scripts/e2e-lab/base.sh", "scripts/01-install-incus.sh",
				"scripts/lib/runtime.sh", "scripts/lib/engine-context.sh", "scripts/lib/ui.sh",
				"scripts/lib/host.sh", "scripts/lib/download.sh", "scripts/lib-power.sh",
			} {
				testkit.WriteFile(t, filepath.Join(root, name), []byte("fixture\n"), 0600)
			}
			testkit.WriteFile(t, filepath.Join(root, "scripts/install-test-vms-host-sink.sh"), []byte(`#!/bin/sh
[ "$SUBYARD_TEST_VMS_SINK_ENGINE_SOURCE" = "$SUBYARD_DISPATCHER_PATH" ] || exit 91
printf 'sink\n' >> "$CALLS"
exit "$SINK_RC"
`), 0700)
			testkit.WriteFile(t, filepath.Join(root, "bin/incus"), []byte(`#!/bin/sh
printf 'producer\n' >> "$CALLS"
exit 19
`), 0700)
			// ProcessRunner resolves executable names through the process PATH.
			t.Setenv("PATH", filepath.Join(root, "bin")+":"+os.Getenv("PATH"))
			incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"subyard-test/yard-test": {Name: "yard-test", Project: "subyard-test", Status: "RUNNING",
					Config: map[string]string{}},
			}}
			sinkRC := "0"
			if sinkFails {
				sinkRC = "18"
			}
			runtime := Runtime{RepositoryRoot: root, Incus: incus, ConfigWriter: incus,
				Environment: []string{"PATH=" + os.Getenv("PATH"), "CALLS=" + calls,
					"SINK_RC=" + sinkRC, "SUBYARD_DISPATCHER_PATH=" + engine, "NESTED_E2E_VMS=1"},
				Yard: domain.Context{YardName: "test", IncusProject: "subyard-test", YardInstanceName: "yard-test",
					NestedE2EVMs: true, Paths: domain.RuntimePaths{DataHome: filepath.Join(root, "data")}},
			}
			stageErr := runtime.ApplyStage(context.Background(), ports.ReconcileStageTestVMs)
			if stageErr == nil {
				t.Fatal("native fixture failure was lost")
			}
			got, err := os.ReadFile(calls)
			if err != nil {
				t.Fatalf("stage never reached sink: %v (read calls: %v)", stageErr, err)
			}
			want := "sink\nproducer\n"
			if sinkFails {
				want = "sink\n"
			}
			if string(got) != want {
				t.Fatalf("test-vms stage calls = %q, want %q", got, want)
			}
		})
	}
}

func TestTestVMHostSinkProbeRequiresSelectedEngineUnitAndTimer(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	engine := filepath.Join(root, "yard-engine")
	sink := filepath.Join(root, "test-vms-host-sink")
	service := filepath.Join(root, "subyard-test-vms-host-sink.service")
	timer := filepath.Join(root, "subyard-test-vms-host-sink.timer")
	for _, path := range []string{engine, sink} {
		if err := os.WriteFile(path, []byte("selected runtime\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(service, []byte(
		"[Service]\n"+
			`Environment="SUBYARD_HOME=/data"`+"\n"+
			`Environment="SUBYARD_CONFIG_HOME=/config"`+"\n"+
			"ExecStart="+sink+" _test-vms-host-sink sync\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(timer, []byte("[Timer]\nOnUnitActiveSec=1min\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(bin, "systemctl"),
		[]byte("#!/bin/sh\nexit 0\n"),
		0o700,
	); err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{
		Yard: domain.Context{Paths: domain.RuntimePaths{DataHome: "/data", ConfigHome: "/config"}},
		Environment: []string{
			"PATH=" + bin,
			"SUBYARD_DISPATCHER_PATH=" + engine,
			"SUBYARD_TEST_VMS_SINK_PATH=" + sink,
			"SUBYARD_TEST_VMS_SINK_SERVICE_PATH=" + service,
			"SUBYARD_TEST_VMS_SINK_TIMER_PATH=" + timer,
		},
	}
	if runtime.testVMHostSinkFailure(context.Background()) != nil {
		t.Fatal("matching test-vms host sink was not converged")
	}
	if err := os.WriteFile(sink, []byte("stale runtime\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A unit from before grants lacks the configuration root.
	runtime.Yard.Paths.ConfigHome = "/other"
	if runtime.testVMHostSinkFailure(context.Background()) == nil {
		t.Fatal("a host sink without the grant root was accepted")
	}
	runtime.Yard.Paths.ConfigHome = "/config"
	if runtime.testVMHostSinkFailure(context.Background()) == nil {
		t.Fatal("stale test-vms host sink runtime was accepted")
	}
	var diagnostic interface{ ActivationDiagnostic() (string, string) }
	if err := runtime.testVMHostSinkFailure(context.Background()); !errors.As(err, &diagnostic) {
		t.Fatalf("stale sink lacks a public cause: %v", err)
	}
	message, _ := diagnostic.ActivationDiagnostic()
	if !strings.Contains(message, "physical-host sink engine differs from the selected release") ||
		strings.Contains(message, root) {
		t.Fatalf("sink diagnostic lost its cause or exposed private paths: %q", message)
	}
}

func TestFinalizeMapsDesiredPowerToLifecycleAction(t *testing.T) {
	for _, test := range []struct {
		desired string
		action  string
	}{
		{desired: "running", action: "start --reconcile"},
		{desired: "stopped", action: "stop --reconcile"},
	} {
		t.Run(test.desired, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "scripts"), 0o700); err != nil {
				t.Fatal(err)
			}
			arguments := filepath.Join(root, "arguments")
			if err := os.WriteFile(filepath.Join(root, "scripts", "lifecycle-guard.sh"), []byte(
				"#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$ARGUMENTS\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{
				"subyard/yard": {
					Name: "yard", Project: "subyard", Status: test.desired,
					Config: map[string]string{
						"user.subyard.managed": "true", "user.subyard.initialized": "false",
						"user.subyard.desired_power": test.desired, "user.subyard.name": "default",
						"user.subyard.bridge": "incusbr0", "boot.autostart": "false",
					},
				},
			}}
			policy := &networkPolicyFixture{}
			runtime := Runtime{
				RepositoryRoot: root, Environment: append(os.Environ(), "ARGUMENTS="+arguments),
				Incus: incus, ConfigWriter: incus,
				NetworkPolicy: policy,
				Yard:          domain.Context{IncusProject: "subyard", YardInstanceName: "yard"},
			}
			if err := runtime.ApplyStage(context.Background(), "finalize"); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(arguments)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != test.action+"\n" {
				t.Fatalf("lifecycle arguments = %q, want %q", got, test.action)
			}
			if incus.Instances["subyard/yard"].Config["user.subyard.initialized"] != "true" {
				t.Fatal("final power state was not committed")
			}
			wantStarts := 0
			if test.desired == "running" {
				wantStarts = 1
			}
			if len(policy.started) != wantStarts {
				t.Fatalf("network-gated starts = %d, want %d", len(policy.started), wantStarts)
			}
		})
	}
}

// convergedSSHFixture is a stopped container yard whose SSH stage is converged.
func convergedSSHFixture(t *testing.T) (root string, runtime Runtime, incus *testkit.Incus) {
	t.Helper()
	root = t.TempDir()
	home := filepath.Join(root, "home")
	subyardHome := filepath.Join(root, "subyard")
	bin := filepath.Join(root, "bin")
	for _, directory := range []string{filepath.Join(home, ".ssh"), filepath.Join(subyardHome, "ssh"), bin} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	identity := filepath.Join(subyardHome, "ssh", "id_ed25519")
	if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", identity).CombinedOutput(); err != nil {
		t.Fatalf("generate transport identity: %v: %s", err, output)
	}
	if err := os.Chmod(identity, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(identity+".pub", 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "subyard.config"), []byte(
		"Host yard\n    Port 2222\n    IdentityFile \""+identity+"\"\n"+
			"    IdentitiesOnly yes\n    StrictHostKeyChecking yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("Include subyard.config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subyardHome, "ssh", "known_hosts"), []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ssh-keygen"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	incus = &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus"},
		Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{
			Status: "Stopped", Config: map[string]string{
				"user.subyard.managed": "true", "user.subyard.initialized": "true",
				"user.subyard.desired_power": "stopped",
			}, LocalDevices: map[string]map[string]string{"ssh": {
				"type": "proxy", "listen": "tcp:127.0.0.1:2222", "connect": "tcp:127.0.0.1:22",
			}},
		}},
	}
	runtime = Runtime{
		Incus: incus, Executor: incus,
		Yard: domain.Context{
			YardName: "default", IncusProject: "subyard", YardInstanceName: "yard",
			SSHHost: "yard", SSHPort: 2222, YardKind: domain.YardContainer,
			Paths: domain.RuntimePaths{OperatorHome: home, DataHome: subyardHome},
		},
		Environment: []string{"PATH=" + bin},
	}
	return root, runtime, incus
}

func TestStoppedYardStartsForPendingGuestWork(t *testing.T) {
	root, runtime, incus := convergedSSHFixture(t)
	previewLoopbackFixture(t)
	runtime.RepositoryRoot = "../../.."
	runtime.HostDeviceRoot, runtime.ProcRoot = root, filepath.Join(root, "proc")
	writeUIDMap(t, runtime.ProcRoot, identityUIDMap)
	runtime.Environment = append(runtime.Environment, "CCUSAGE_VERSION=1.2.3")
	incus.Reconcile.VolumeFound = true
	instance := &incus.Reconcile.Instance
	instance.LocalConfig = map[string]string{"security.nesting": "true"}
	instance.LocalDevices["srv"] = map[string]string{"source": "yard-srv", "path": "/srv", "pool": "default"}
	helper, err := runtime.previewSourceHash()
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := runtime.previewEndpointHash(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	instance.Config["user.subyard.disk_tmp"] = "v1"
	instance.Config["user.subyard.ccusage_version"] = "1.2.3"
	instance.Config["user.subyard.preview_sha256"] = helper
	instance.Config[previewroute.EndpointKey] = endpoint
	assertStageConverged(t, runtime, true, "stopped yard without pending guest work")

	if !runtime.IntentionallyStopped(context.Background()) {
		t.Fatal("the plan would not name the temporary start")
	}
	instance.Config[previewroute.EndpointKey] = "pending"
	assertStageConverged(t, runtime, false, "stopped yard with pending provisioning")
	instance.Config[previewroute.EndpointKey] = endpoint
	runtime.Yard.ForwardSSHAgent = true
	assertStageConverged(t, runtime, false, "stopped yard with pending SSH access")
	runtime.Yard.ForwardSSHAgent = false

	// A selection that provisioning refuses is refused before the yard starts.
	runtime.Environment = append(runtime.Environment, "BWRAP_APPARMOR=off", "CODING_TOOL_INTEGRATIONS=codex")
	if converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageInstance); converged || err == nil {
		t.Fatalf("refused selection: converged=%v err=%v", converged, err)
	}
}

func TestSSHProbeOwnsProxyAndClientConfig(t *testing.T) {
	root, runtime, incus := convergedSSHFixture(t)
	home := runtime.Yard.Paths.OperatorHome
	identity := filepath.Join(runtime.Yard.Paths.DataHome, "ssh", "id_ed25519")
	assertStage(t, runtime, "ssh", true, "matching SSH state")
	snippetPath := filepath.Join(home, ".ssh", "subyard.config")
	ordinarySnippet, err := os.ReadFile(snippetPath)
	if err != nil {
		t.Fatal(err)
	}
	legacySnippet := "Host yard.code\n    LocalForward 127.0.0.1:8765 127.0.0.1:8765\n" +
		"    ExitOnForwardFailure yes\n    ControlPath ~/.ssh/subyard-code-cm-%C\n    ControlPersist no\n" +
		strings.Replace(string(ordinarySnippet), "Host yard\n", "Host yard yard.code\n", 1)
	testkit.WriteFile(t, snippetPath, []byte(legacySnippet), 0o600)
	assertStage(t, runtime, "ssh", false, "legacy preview alias needs reconciliation")
	testkit.WriteFile(t, snippetPath, ordinarySnippet, 0o600)
	assertStage(t, runtime, "ssh", true, "ordinary alias converges after preview removal")
	if err := os.Chmod(identity, 0o640); err != nil {
		t.Fatal(err)
	}
	assertStage(t, runtime, "ssh", true, "operator-owned broader transport identity is repaired")
	if info, err := os.Stat(identity); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("transport identity mode = %v (%v)", info.Mode(), err)
	}
	if err := os.Chmod(identity, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(identity, identity+".alias"); err != nil {
		t.Fatal(err)
	}
	assertStage(t, runtime, "ssh", false, "shared broader transport identity")
	if err := os.Remove(identity + ".alias"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(identity, 0o600); err != nil {
		t.Fatal(err)
	}
	incus.Reconcile.Instance.LocalDevices["ssh"]["listen"] = "tcp:127.0.0.1:2299"
	assertStage(t, runtime, "ssh", false, "drifted SSH proxy")
	incus.Reconcile.Instance.LocalDevices["ssh"]["listen"] = "tcp:127.0.0.1:2222"
	if err := os.Rename(
		filepath.Join(home, ".ssh", "subyard.config"),
		filepath.Join(home, ".ssh", "subyard-demo.config"),
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(home, ".ssh", "config"), []byte("Include subyard-demo.config\n"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	runtime.Yard.YardName = "demo"
	assertStage(t, runtime, "ssh", true, "matching named-yard SSH state")

	runtime.Yard.YardKind = domain.YardVM
	incus.Reconcile.Instance.LocalDevices["eth0"] = map[string]string{"ipv4.address": "10.0.0.2"}
	incus.Reconcile.Instance.Devices = map[string]map[string]string{"eth0": incus.Reconcile.Instance.LocalDevices["eth0"]}
	unitDir := filepath.Join(root, "systemd")
	if err := os.Mkdir(unitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(unitDir, "subyard-ssh-relay-2222.socket"), []byte(
		"[Socket]\nListenStream=127.0.0.1:2222\nAccept=no\n"), 0o644)
	service := filepath.Join(unitDir, "subyard-ssh-relay-2222.service")
	testkit.WriteFile(t, service, []byte(
		"[Service]\nExecStart=/usr/lib/systemd/systemd-socket-proxyd 10.0.0.2:22\n"), 0o644)
	runtime.Environment = append(runtime.Environment, "SUBYARD_SSH_RELAY_UNIT_DIR="+unitDir,
		fmt.Sprintf("SUBYARD_SSH_RELAY_EXPECTED_UID=%d", os.Geteuid()))
	assertStage(t, runtime, "ssh", true, "matching VM loopback relay")
	if err := os.WriteFile(service, []byte(
		"[Service]\nExecStart=/usr/lib/systemd/systemd-socket-proxyd 10.0.0.3:22\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertStage(t, runtime, "ssh", false, "VM relay targets another address")
	if err := os.WriteFile(service, []byte(
		"[Service]\nExecStart=/usr/lib/systemd/systemd-socket-proxyd 10.0.0.2:22\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	incus.Reconcile.Instance.Status = "Running"
	incus.ExecSteps = []testkit.IncusExecStep{{Result: ports.InstanceExecResult{ExitCode: 1}}}
	assertStage(t, runtime, "ssh", false, "guest missing canonical public key")
	runtime.RepositoryRoot = filepath.Join("..", "..", "..")
	runtime.Profiles = []profile.Definition{}
	incus.ExecSteps = []testkit.IncusExecStep{{}, {Result: ports.InstanceExecResult{ExitCode: 1}}}
	assertStage(t, runtime, "ssh", false, "guest missing SSH agent environment")
	incus.ExecSteps = []testkit.IncusExecStep{{}, {}, {Result: ports.InstanceExecResult{ExitCode: 1}, Err: &ports.GuestExitError{Code: 1}}}
	assertStage(t, runtime, "ssh", false, "guest missing ClientAlive policy")
	transport := errors.New("keepalive probe transport failure")
	incus.ExecSteps = []testkit.IncusExecStep{{}, {}, {Result: ports.InstanceExecResult{ExitCode: 1}, Err: transport}}
	if converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageSSH); converged || !errors.Is(err, transport) {
		t.Fatalf("keepalive transport failure: converged=%v err=%v", converged, err)
	}
	incus.ExecSteps = []testkit.IncusExecStep{{}, {}, {}, {Result: ports.InstanceExecResult{ExitCode: 1}}}
	assertStage(t, runtime, "ssh", false, "retained owner SSH route of an earlier release")
	incus.ExecSteps = []testkit.IncusExecStep{{}, {}, {}, {}}
	assertStage(t, runtime, "ssh", true, "guest authorizes canonical public key")
	probes := incus.ExecCalls
	bridge := incus.Reconcile.HostBridgeConfig
	incus.Reconcile.HostBridgeConfig = map[string]string{"ipv4.address": "10.7.0.1/24"}
	incus.ExecSteps = []testkit.IncusExecStep{{}, {Result: ports.InstanceExecResult{Stdout: []byte(
		`from="10.0.0.1",no-agent-forwarding ` + accessTestKey + " subyard-access:laptop\n")}}}
	assertStage(t, runtime, "ssh", false, "an added key is bound to the previous bridge address")
	incus.ExecCalls, incus.Reconcile.HostBridgeConfig = probes, bridge
	routeProbe := incus.ExecCalls[len(incus.ExecCalls)-1].Request
	if strings.Join(routeProbe.Command[:3], " ") != "sh -eu -c" || !strings.Contains(routeProbe.Command[3], "/etc/subyard/ssh.json") {
		t.Fatalf("retired owner SSH route probe = %q", routeProbe.Command)
	}
	keepaliveProbe := incus.ExecCalls[len(incus.ExecCalls)-2].Request
	if strings.Join(keepaliveProbe.Command, " ") != "sh -eu -s -- check" || !strings.Contains(string(keepaliveProbe.Stdin), "ClientAliveInterval 30") {
		t.Fatal("guest ClientAlive policy was not checked using the shared helper")
	}
	environmentProbe := incus.ExecCalls[len(incus.ExecCalls)-3].Request
	if strings.Join(environmentProbe.Command, " ") != "sh -eu -s -- check dev" || len(environmentProbe.Stdin) == 0 {
		t.Fatal("guest environment was not checked using the shared helper")
	}
	last := incus.ExecCalls[len(incus.ExecCalls)-4].Request.Command
	if len(last) < 4 || last[0] != "grep" || last[1] != "-qxF" {
		t.Fatalf("guest authorization probe does not match the canonical public key: %q", last)
	}
	profileRoot := filepath.Join(root, "profile")
	if err := os.Mkdir(profileRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	guestHook := filepath.Join(profileRoot, "guest-environment.sh")
	definition := profile.Definition{Name: "synthetic", Root: profileRoot,
		GuestEnvironment: &profile.GuestEnvironmentHook{Handler: "guest-environment.sh"}}
	runtime.Profiles = []profile.Definition{definition}
	testkit.WriteFile(t, guestHook, []byte("exit 1\n"), 0o700)
	incus.ExecSteps = []testkit.IncusExecStep{{}, {}, {Result: ports.InstanceExecResult{ExitCode: 1}}}
	assertStage(t, runtime, "ssh", false, "stale profile guest environment despite current generic helper")
	profileProbe := incus.ExecCalls[len(incus.ExecCalls)-1].Request
	if strings.Join(profileProbe.Command, " ") != "sh -eu -s -- check dev" || string(profileProbe.Stdin) != "exit 1\n" {
		t.Fatalf("profile guest environment probe = %#v", profileProbe)
	}
	testkit.WriteFile(t, guestHook, []byte("exit 0\n"), 0o700)
	incus.ExecSteps = []testkit.IncusExecStep{{}, {}, {}, {}, {}}
	assertStage(t, runtime, "ssh", true, "converged profile guest environment")
	runtime.Profiles = []profile.Definition{}
	runtime.Yard.NestedE2EVMs = true
	incus.ExecSteps = []testkit.IncusExecStep{{}, {}, {}, {}}
	assertStage(t, runtime, "ssh", true, "nested guest authorizes restricted canonical key")
	last = incus.ExecCalls[len(incus.ExecCalls)-4].Request.Command
	if len(last) < 4 || !strings.HasPrefix(last[3], `from="127.0.0.1,::1" ssh-ed25519 `) {
		t.Fatalf("nested authorization probe is not exact and restricted: %q", last)
	}
}

func TestProvisionProbeRequiresDockerBeforeIntegrationOwnership(t *testing.T) {
	previewLoopbackFixture(t)
	transport := errors.New("native transport unavailable")
	for _, test := range []struct {
		name    string
		step    testkit.IncusExecStep
		wantErr error
	}{
		{name: "command missing", step: testkit.IncusExecStep{Result: ports.InstanceExecResult{ExitCode: 127}, Err: errors.New("native exit")}},
		{name: "API not ready", step: testkit.IncusExecStep{Result: ports.InstanceExecResult{ExitCode: 1}, Err: errors.New("native exit")}},
		{name: "API deadline", step: testkit.IncusExecStep{Result: ports.InstanceExecResult{ExitCode: 124}, Err: errors.New("native timeout")}},
		{name: "transport unavailable", step: testkit.IncusExecStep{Err: transport}, wantErr: transport},
		{name: "caller cancelled", step: testkit.IncusExecStep{Err: context.Canceled}, wantErr: context.Canceled},
		{name: "caller deadline", step: testkit.IncusExecStep{Err: context.DeadlineExceeded}, wantErr: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := Runtime{Environment: []string{"CCUSAGE_VERSION=1.2.3"}}
			incus := &testkit.Incus{
				ServerInfo: ports.ServerInfo{Environment: "incus"},
				Reconcile:  ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Status: "Running"}},
				ExecSteps:  []testkit.IncusExecStep{test.step},
			}
			runtime.Incus, runtime.Executor = incus, incus
			converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageProvision)
			if converged || !errors.Is(err, test.wantErr) {
				t.Fatalf("provision check: converged=%v err=%v", converged, err)
			}
			if len(incus.ExecCalls) != 1 {
				t.Fatalf("Docker substrate checks = %d, want one", len(incus.ExecCalls))
			}
			if test.wantErr == nil {
				// Execute the captured guest probe: inventory is the required operation,
				// while daemon-wide info must not decide readiness or expose native output.
				bin := testkit.TempDir(t)
				testkit.WriteFile(t, filepath.Join(bin, "docker"), []byte(`#!/bin/sh
printf 'PRIVATE inventory names\n'
printf 'PRIVATE native diagnostics\n' >&2
case "${1:-}:${2:-}" in
container:ls) exit "$PROBE_EXIT" ;;
*) exit 99 ;;
esac
`), 0o700)
				command := incus.ExecCalls[0].Request.Command
				probe := exec.Command(command[0], command[1:]...)
				probe.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "PROBE_EXIT="+strconv.Itoa(test.step.Result.ExitCode))
				output, err := probe.CombinedOutput()
				exitCode := 0
				if err != nil {
					var exit *exec.ExitError
					if !errors.As(err, &exit) {
						t.Fatal(err)
					}
					exitCode = exit.ExitCode()
				}
				if exitCode != test.step.Result.ExitCode || len(output) != 0 {
					t.Fatalf("native inventory probe: exit=%d want=%d output_bytes=%d", exitCode, test.step.Result.ExitCode, len(output))
				}
			}
		})
	}
}

type provisionLifecycleExecutor struct{ *retryableIntegrationExecutor }

type provisionFactsExecutor struct {
	provisionLifecycleExecutor
	exit          int
	factsRequests []ports.InstanceExecRequest
	skills        string
	skillRequests []ports.InstanceExecRequest
}

// skillProbeRequest recognizes the read-only static skill probe by its request.
func skillProbeRequest(request ports.InstanceExecRequest) bool {
	var probe struct {
		Files    map[string][]byte `json:"files"`
		Profiles *string           `json:"profiles"`
	}
	return len(request.Command) == 4 && request.Command[0] == "python3" && request.Command[2] == "-c" &&
		json.Unmarshal(request.Stdin, &probe) == nil && probe.Profiles != nil && probe.Files["config/skills/probe.py"] != nil
}

func (fixture *provisionFactsExecutor) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	if len(request.Command) == 5 && request.Command[0] == "python3" && request.Command[4] == "check" {
		fixture.factsRequests = append(fixture.factsRequests, request)
		if fixture.exit != 0 {
			return ports.InstanceExecResult{ExitCode: fixture.exit}, &ports.GuestExitError{Code: fixture.exit}
		}
		return ports.InstanceExecResult{}, nil
	}
	if skillProbeRequest(request) && fixture.skills != "" {
		fixture.skillRequests = append(fixture.skillRequests, request)
		return ports.InstanceExecResult{Stdout: []byte(fixture.skills)}, nil
	}
	return fixture.provisionLifecycleExecutor.Exec(ctx, project, instance, request)
}

// A provider registered by profile provisioning and deselected before the next init
// returns the selection to the recorded facts; only its leftover skill shows the work.
func TestProvisionRequiresConvergedSkillsWhenFactsMatch(t *testing.T) {
	previewLoopbackFixture(t)
	runtime, _, _, _ := integrationSourceFixture(t)
	runtime.RepositoryRoot = "../../.."
	runtime.Environment = append(runtime.Environment, "INTEGRATION_HOST_LINKS=", "CCUSAGE_VERSION=1.2.3", "ENVIRONMENT_PROFILES=synthetic-kept", "YARD_VERSION=0.25.6-test")
	runtime.Yard = domain.Context{YardName: "synthetic", IncusProject: "fixture", YardInstanceName: "fixture", DevUser: "dev", DevUID: 1000}
	runtime.Incus = &testkit.Incus{ServerInfo: ports.ServerInfo{Environment: "incus"}, Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Status: "Running", Config: map[string]string{"user.subyard.ccusage_version": "1.2.3"}}}}
	executor := &provisionFactsExecutor{provisionLifecycleExecutor: provisionLifecycleExecutor{&retryableIntegrationExecutor{}}, skills: "skills-stale\n"}
	runtime.Executor = executor
	if ready, err := runtime.CheckStage(context.Background(), ports.ReconcileStageProvision); err != nil || ready {
		t.Fatalf("stale static skills skipped ordinary provisioning: ready=%v err=%v", ready, err)
	}
	var probe struct {
		Profiles string `json:"profiles"`
	}
	if len(executor.skillRequests) != 1 || json.Unmarshal(executor.skillRequests[0].Stdin, &probe) != nil || probe.Profiles != "synthetic-kept" {
		t.Fatalf("init did not probe skills for its exact selection: %d requests, profiles %q", len(executor.skillRequests), probe.Profiles)
	}
	executor.skills = "skills-current\n"
	if ready, err := runtime.VerifyStage(context.Background(), ports.ReconcileStageProvision); err != nil || !ready {
		t.Fatalf("refreshed skills did not verify: ready=%v err=%v", ready, err)
	}
	if len(executor.factsRequests) != 1 {
		t.Fatalf("matching facts were not the remaining check: %d", len(executor.factsRequests))
	}
	executor.skills = "unexpected\n"
	if ready, err := runtime.CheckStage(context.Background(), ports.ReconcileStageProvision); ready || err == nil {
		t.Fatalf("an invalid skill probe report was accepted: ready=%v err=%v", ready, err)
	}
}

func TestProvisionRequiresExactFactsAfterProfileSelectionChanges(t *testing.T) {
	previewLoopbackFixture(t)
	runtime, _, _, _ := integrationSourceFixture(t)
	runtime.RepositoryRoot = "../../.."
	runtime.Environment = append(runtime.Environment, "INTEGRATION_HOST_LINKS=", "CCUSAGE_VERSION=1.2.3", "ENVIRONMENT_PROFILES=", "YARD_VERSION=0.29.0-test")
	runtime.Yard = domain.Context{YardName: "synthetic", IncusProject: "fixture", YardInstanceName: "fixture", DevUser: "dev", DevUID: 1000}
	runtime.Incus = &testkit.Incus{ServerInfo: ports.ServerInfo{Environment: "incus"}, Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{Status: "Running", Config: map[string]string{"user.subyard.ccusage_version": "1.2.3"}}}}
	executor := &provisionFactsExecutor{provisionLifecycleExecutor: provisionLifecycleExecutor{&retryableIntegrationExecutor{}}}
	runtime.Executor = executor
	if ready, err := runtime.CheckStage(context.Background(), ports.ReconcileStageProvision); err != nil || !ready {
		t.Fatalf("otherwise converged fixture: ready=%v err=%v", ready, err)
	}
	executor.exit = 11
	executor.factsRequests = nil
	if ready, err := runtime.CheckStage(context.Background(), ports.ReconcileStageProvision); err != nil || ready {
		t.Fatalf("pending selection skipped ordinary provisioning: ready=%v err=%v", ready, err)
	}
	if len(executor.factsRequests) != 1 || string(executor.factsRequests[0].Stdin) != string(runtime.guestRuntimeFacts()) {
		t.Fatalf("init did not assess its exact target facts: %#v", executor.factsRequests)
	}
	// After the ordinary provision writer's begin/commit, only exact match
	// permits stage completion. The Python contract exercises that real writer.
	executor.exit = 0
	if ready, err := runtime.VerifyStage(context.Background(), ports.ReconcileStageProvision); err != nil || !ready {
		t.Fatalf("applied facts did not verify: ready=%v err=%v", ready, err)
	}
}

func (fixture provisionLifecycleExecutor) Exec(ctx context.Context, project, instance string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	command := request.Command
	if skillProbeRequest(request) {
		return ports.InstanceExecResult{Stdout: []byte("skills-current\n")}, nil
	}
	if slices.Equal(command, provisionPasswdProbe("dev")) {
		return ports.InstanceExecResult{Stdout: []byte("dev:x:1000:1000::/home/dev:/bin/bash\n")}, nil
	}
	if slices.Equal(command, provisionUsageProbe("/usr/local/bin/ccusage", "0:0")) {
		return ports.InstanceExecResult{Stdout: []byte("ccusage 1.2.3\n")}, nil
	}
	if len(command) != 0 {
		switch command[0] {
		case "readlink":
			return ports.InstanceExecResult{ExitCode: 1}, errors.New("not a link")
		}
	}
	return fixture.retryableIntegrationExecutor.Exec(ctx, project, instance, request)
}

func TestProvisionProbeChecksGuestAndStoppedMarker(t *testing.T) {
	previewLoopbackFixture(t)
	steps := func(stat, configHash string) []testkit.IncusExecStep {
		usage := testkit.IncusExecStep{Result: ports.InstanceExecResult{Stdout: []byte("ccusage 1.2.3\n")}}
		if stat != "regular file|755|0:0" {
			usage = testkit.IncusExecStep{Result: ports.InstanceExecResult{ExitCode: 1}, Err: errors.New("ccusage metadata drift")}
		}
		return []testkit.IncusExecStep{
			{}, {}, {Result: ports.InstanceExecResult{Stdout: []byte("dev:x:1000:1000::/home/dev:/bin/bash\n")}}, usage,
			{Result: ports.InstanceExecResult{Stdout: []byte(`{"files":[{"destination":"/home/dev/.config/opencode/repo.rules","token":"sha256:` + configHash + `"}]}`)}},
			{Result: ports.InstanceExecResult{Stdout: []byte("skills-current\n")}},
			{}, {Result: ports.InstanceExecResult{ExitCode: 1}, Err: errors.New("not a link")}, {}, {}, {}, {},
		}
	}
	rules := filepath.Join(testkit.TempDir(t), "repo.rules")
	payload := []byte("fixture\n")
	testkit.WriteFile(t, rules, payload, 0o600)
	effective, err := (guestConfigFile{source: rules}).readSource()
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(effective))
	incus := &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus"},
		ExecSteps:  steps("regular file|755|0:0", digest),
		Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{
			Status: "Running", Config: map[string]string{"user.subyard.ccusage_version": "1.2.3"},
		}},
	}
	runtime := Runtime{
		Integrations: []profile.IntegrationDefinition{{Name: "opencode", Artifacts: []profile.IntegrationArtifact{{ID: "rules", Kind: "config", Destination: ".config/opencode/repo.rules", Format: "raw"}}}},
		Incus:        incus, Executor: incus,
		RepositoryRoot: "../../..",
		Yard:           domain.Context{IncusProject: "subyard", YardInstanceName: "yard", DevUser: "dev"},
		Environment: []string{
			"CODING_TOOL_INTEGRATIONS=opencode", "CCUSAGE_VERSION=1.2.3",
			"AGENT_opencode_RULES=" + rules, "AGENT_opencode_RULES_DEST=.config/opencode/repo.rules",
		},
	}
	bindArtifactTestPackages(t, &runtime, filepath.Dir(rules))
	assertStage(t, runtime, "provision", true, "matching running provision state")
	if len(incus.ExecCalls) != 12 {
		t.Fatalf("running provision observations = %d, want twelve including static skills and exact guest facts", len(incus.ExecCalls))
	}
	if !skillProbeRequest(incus.ExecCalls[5].Request) {
		t.Fatalf("provision did not probe static skills after its configs: %#v", incus.ExecCalls[5].Request.Command[:3])
	}
	if call := incus.ExecCalls[10].Request; len(call.Command) != 5 || call.Command[0] != "python3" || call.Command[4] != "check" || string(call.Stdin) != string(runtime.guestRuntimeFacts()) {
		t.Fatalf("provision did not check its exact guest facts: %#v", call)
	}
	if command := incus.ExecCalls[4].Request.Command; !testkit.IsGuestTokenObservation(command) || !slices.Equal(command[6:], []string{"/home/dev/.config/opencode/repo.rules"}) {
		t.Fatalf("OpenCode rules were not checked natively: %#v", command)
	}
	transport := errors.New("native transport unavailable")
	for _, index := range []int{1, 2, 3} {
		for _, wantErr := range []error{nil, transport} {
			incus.ExecSteps = steps("regular file|755|0:0", digest)
			failure := testkit.IncusExecStep{Result: ports.InstanceExecResult{ExitCode: 1}, Err: errors.New("native drift")}
			if wantErr != nil {
				failure = testkit.IncusExecStep{Err: wantErr}
			}
			incus.ExecSteps[index] = failure
			incus.ExecCalls = nil
			converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageProvision)
			if converged || !errors.Is(err, wantErr) || len(incus.ExecCalls) != index+1 {
				t.Fatalf("combined probe %d changed drift/transport refusal: converged=%t err=%v calls=%d", index, converged, err, len(incus.ExecCalls))
			}
		}
	}
	testkit.WriteFile(t, rules, []byte("updated\n"), 0o600)
	incus.ExecSteps = steps("regular file|755|0:0", digest)
	assertStage(t, runtime, "provision", false, "stale materialized agent config")
	effective, err = (guestConfigFile{source: rules}).readSource()
	if err != nil {
		t.Fatal(err)
	}
	updatedDigest := fmt.Sprintf("%x", sha256.Sum256(effective))
	incus.ExecSteps = steps("regular file|755|0:0", updatedDigest)
	assertStage(t, runtime, "provision", true, "updated agent config")
	runtime.Environment = []string{
		"CODING_TOOL_INTEGRATIONS=opencode", "CCUSAGE_VERSION=1.2.3",
		"AGENT_opencode_RULES=" + rules, "AGENT_opencode_RULES_DEST=.config/opencode/repo.rules",
	}
	missing := steps("regular file|755|0:0", digest)
	missing[4] = testkit.IncusExecStep{Result: ports.InstanceExecResult{
		Stdout: []byte(`{"files":[{"destination":"/home/dev/.config/opencode/repo.rules","token":"absent"}]}`),
	}}
	incus.ExecSteps = missing
	assertStage(t, runtime, "provision", false, "missing materialized agent config")
	forwardDrop := steps("regular file|755|0:0", digest)
	forwardDrop[1] = testkit.IncusExecStep{
		Result: ports.InstanceExecResult{ExitCode: 1}, Err: errors.New("FORWARD DROP"),
	}
	incus.ExecSteps = forwardDrop
	assertStage(t, runtime, "provision", false, "stale Docker forwarding policy")

	incus.ExecSteps = steps("regular file|777|0:0", digest)
	assertStage(t, runtime, "provision", false, "wrong ccusage mode")
	incus.ExecSteps = steps("regular file|755|0:0", updatedDigest)
	assertStage(t, runtime, "provision", true, "other provisioning facts remain ready")

	factsTransport := errors.New("guest facts transport unavailable")
	for _, scenario := range []struct {
		name string
		step testkit.IncusExecStep
		want error
	}{
		{"guest facts drift", testkit.IncusExecStep{Result: ports.InstanceExecResult{ExitCode: 10}, Err: &ports.GuestExitError{Code: 10}}, nil},
		{"guest facts unavailable", testkit.IncusExecStep{Err: factsTransport}, factsTransport},
	} {
		incus.ExecSteps = steps("regular file|755|0:0", updatedDigest)
		incus.ExecSteps[10] = scenario.step
		ready, err := runtime.CheckStage(context.Background(), ports.ReconcileStageProvision)
		if ready || !errors.Is(err, scenario.want) {
			t.Fatalf("%s: ready=%v err=%v", scenario.name, ready, err)
		}
	}
	incus.ExecSteps = steps("regular file|755|0:0", updatedDigest)
	incus.ExecSteps[8] = testkit.IncusExecStep{
		Result: ports.InstanceExecResult{ExitCode: 1},
		Err:    errors.New("dispatcher drift"),
	}
	assertStage(t, runtime, "provision", false, "missing or stale project dispatcher")

	incus.Reconcile.Instance = ports.InstanceInfo{Status: "Stopped", Config: map[string]string{
		"user.subyard.managed": "true", "user.subyard.initialized": "true",
		"user.subyard.desired_power": "stopped", "user.subyard.ccusage_version": "1.2.3",
		"user.subyard.disk_tmp": "v1",
	}}
	previewHash, err := runtime.previewSourceHash()
	if err != nil {
		t.Fatal(err)
	}
	incus.Reconcile.Instance.Config["user.subyard.preview_sha256"] = previewHash
	endpointHash, err := runtime.previewEndpointHash(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	incus.Reconcile.Instance.Config[previewroute.EndpointKey] = endpointHash
	assertStage(t, runtime, "provision", true, "matching stopped provision marker")
	for _, marker := range []string{"", "pending", "stale"} {
		incus.Reconcile.Instance.Config["user.subyard.preview_sha256"] = marker
		assertStage(t, runtime, "provision", false, "stopped preview helper needs installation")
	}
	incus.Reconcile.Instance.Config["user.subyard.preview_sha256"] = previewHash
	for _, marker := range []string{"", "pending", "stale"} {
		incus.Reconcile.Instance.Config[previewroute.EndpointKey] = marker
		assertStage(t, runtime, "provision", false, "stopped preview endpoint needs installation")
	}
	incus.Reconcile.Instance.Config[previewroute.EndpointKey] = endpointHash
	runtime.Environment = []string{
		"CODING_TOOL_INTEGRATIONS=codex", "CCUSAGE_VERSION=1.2.3",
	}
	assertStage(t, runtime, "provision", true, "stopped Codex does not need a release pin")
	runtime.Environment = []string{
		"CODING_TOOL_INTEGRATIONS=opencode", "CCUSAGE_VERSION=1.2.4",
		"AGENT_opencode_RULES=" + rules, "AGENT_opencode_RULES_DEST=.config/opencode/repo.rules",
	}
	assertStage(t, runtime, "provision", false, "stale stopped provision marker")
}

func TestIncusProbeOwnsVersionPoolAndNetwork(t *testing.T) {
	incus := &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus", Version: "6.0.6-debian13"},
		Reconcile:  ports.ReconcileState{HostPoolFound: true, HostNetworkFound: true},
	}
	runtime := Runtime{Incus: incus, Yard: domain.Context{IncusBridge: "incusbr0"},
		ACLToolsAvailable: func() (bool, error) { return true, nil }}
	assertStage(t, runtime, "incus", true, "matching Incus bootstrap")
	incus.ServerInfo.Version = "6.0.5"
	assertStage(t, runtime, "incus", false, "old Incus")
	incus.ServerInfo.Version = "6.1.0"
	incus.Reconcile.HostNetworkFound = false
	assertStage(t, runtime, "incus", false, "missing bridge")
}

// ownedNestedBridge returns a nested-host runtime and a bridge carrying this
// installation's ownership markers with the Incus IPv4 filter on.
func ownedNestedBridge(t *testing.T) (Runtime, *testkit.Incus) {
	t.Helper()
	proc := testkit.TempDir(t)
	writeUIDMap(t, proc, "0 1000000 65536\n")
	yard := domain.Context{
		AccessKind: domain.AccessLocal, YardKind: domain.YardContainer, YardName: "default",
		YardInstanceName: "yard", IncusProject: "subyard", IncusBridge: "incusbr0",
		DevUser: "dev", ShiftMode: "shift", SSHHost: "yard", SSHPort: 2222,
		Paths: domain.RuntimePaths{DataHome: "/fixture/data", ConfigHome: "/fixture/config", HostBase: "/fixture/host", StoragePath: testkit.TempDir(t)},
	}
	raw, err := json.Marshal(yard)
	if err != nil {
		t.Fatal(err)
	}
	incus := &testkit.Incus{
		ServerInfo: ports.ServerInfo{Version: "6.0.7"},
		Reconcile: ports.ReconcileState{
			HostPoolFound: true, HostNetworkFound: true, HostNetworkStatus: "Created",
			HostBridgeConfig: map[string]string{
				"ipv4.address": "10.12.0.1/24", "user.subyard.operator_uid": strconv.Itoa(os.Getuid()),
				"user.subyard.data_home": yard.Paths.DataHome, "user.subyard.config_home": yard.Paths.ConfigHome,
				"user.subyard.context": string(raw),
			},
		},
	}
	return Runtime{Incus: incus, Yard: yard, ProcRoot: proc, Stdout: io.Discard, ACLToolsAvailable: func() (bool, error) { return true, nil }}, incus
}

func TestIncusProbeReconcilesNestedBridgeFilter(t *testing.T) {
	runtime, incus := ownedNestedBridge(t)
	config := incus.Reconcile.HostBridgeConfig
	assertStage(t, runtime, "incus", false, "owned nested bridge with the filter on is converted")
	assertBridgeConversion(t, runtime, setup.BridgeConversionNeeded, "owned bridge")
	incus.Err = errors.New("Incus is unreachable")
	assertBridgeConversion(t, runtime, setup.BridgeConversionPossible, "unreadable nested bridge")
	incus.Err = nil
	config["ipv4.firewall"] = "OFF"
	incus.Reconcile.HostNetworkStatus = "Unavailable"
	assertStage(t, runtime, "incus", false, "nested bridge is still waiting for Incus to start it")
	incus.Reconcile.HostNetworkStatus = "Created"
	assertStage(t, runtime, "incus", true, "nested bridge is usable without the filter")
	assertBridgeConversion(t, runtime, setup.BridgeConversionNone, "converted bridge")

	// A bridge from before the ownership markers, or another installation's,
	// is not drift while Incus reports it usable.
	delete(config, "ipv4.firewall")
	delete(config, "user.subyard.data_home")
	assertStage(t, runtime, "incus", true, "working unmarked bridge with the filter on")
	assertBridgeConversion(t, runtime, setup.BridgeConversionNone, "unmarked bridge")
	incus.Reconcile.HostNetworkStatus = "Unavailable"
	assertStage(t, runtime, "incus", false, "unusable unmarked bridge stays pending for the preflight refusal")

	writeUIDMap(t, runtime.ProcRoot, identityUIDMap)
	assertStage(t, runtime, "incus", true, "initial namespace can run the standard filter")
	assertBridgeConversion(t, runtime, setup.BridgeConversionNone, "initial-namespace")
}

func assertBridgeConversion(t *testing.T, runtime Runtime, want setup.BridgeConversion, label string) {
	t.Helper()
	if got, err := runtime.BridgeFirewallConversion(context.Background()); err != nil || got != want {
		t.Fatalf("%s: conversion = %v, %v; want %v", label, got, err, want)
	}
}

func TestInitPreflightRefusesOnlyAnUnusableUnownedNestedBridge(t *testing.T) {
	runtime, incus := ownedNestedBridge(t)
	config := incus.Reconcile.HostBridgeConfig
	delete(config, "user.subyard.data_home")
	config["ipv4.routing"] = "NO"
	runtime.Environment = []string{"MIN_DISK_GIB=2147483647"}
	err := runtime.Preflight(context.Background(), false)
	if err == nil || strings.Contains(err.Error(), "incusbr0") {
		t.Fatalf("working unowned bridge refused or storage refusal missing: %v", err)
	}
	incus.Reconcile.HostNetworkStatus = "Unavailable"
	err = runtime.Preflight(context.Background(), false)
	for _, finding := range []string{
		"need >= 2147483647 GiB",
		`bridge "incusbr0" is not usable (Incus state "Unavailable")`,
		"no matching Subyard installation ownership and it turns ipv4.routing off",
		"run 'incus network set local:incusbr0 ipv4.routing=true ipv4.firewall=false' (ipv4.routing must stay on without the filter)",
	} {
		if err == nil || !strings.Contains(err.Error(), finding) {
			t.Errorf("missing preflight refusal %q in %v", finding, err)
		}
	}
}

func TestProvisionAgentCommandsAreValidated(t *testing.T) {
	hook := filepath.Join(t.TempDir(), "provision.sh")
	if err := os.WriteFile(hook, []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{Environment: []string{
		"CODING_TOOL_INTEGRATIONS=opencode", "AGENT_opencode_PROVISION=" + hook, "AGENT_opencode_COMMAND=opencode",
	}}
	commands, err := runtime.provisionAgentCommands()
	if err != nil || len(commands) != 1 || commands[0] != "opencode" {
		t.Fatalf("valid agent command rejected: %v, %v", commands, err)
	}
	runtime.Environment[2] = "AGENT_opencode_COMMAND=bad command"
	if _, err := runtime.provisionAgentCommands(); err == nil {
		t.Fatal("unsafe agent command accepted")
	}
}

func TestProvisionAgentChecksAreValidated(t *testing.T) {
	runtime := Runtime{Environment: []string{
		"CODING_TOOL_INTEGRATIONS=relay", "AGENT_relay_CHECK=relay-check",
	}}
	checks, err := runtime.provisionAgentChecks()
	if err != nil || len(checks) != 1 || checks[0] != "relay-check" {
		t.Fatalf("valid agent check rejected: %v, %v", checks, err)
	}
	runtime.Environment[1] = "AGENT_relay_CHECK=bad check"
	if _, err := runtime.provisionAgentChecks(); err == nil {
		t.Fatal("unsafe agent check accepted")
	}
}

func TestConfigurationOnlyProvisionRequiresExplicitSafeCheck(t *testing.T) {
	hook := filepath.Join(testkit.TempDir(t), "provision.sh")
	testkit.WriteFile(t, hook, []byte("fixture\n"), 0o600)
	for _, test := range []struct {
		name, command, check string
		valid                bool
	}{
		{name: "policy check", check: "sample-policy-check", valid: true},
		{name: "no convergence check"},
		{name: "unsafe check", check: "bad check"},
		{name: "unsafe command with check", command: "bad command", check: "sample-policy-check"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := Runtime{Environment: []string{"CODING_TOOL_INTEGRATIONS=sample",
				"AGENT_sample_PROVISION=" + hook, "AGENT_sample_COMMAND=" + test.command,
				"AGENT_sample_CHECK=" + test.check}}
			commands, err := runtime.provisionAgentCommands()
			if (err == nil) != test.valid {
				t.Fatalf("commands = %v, error = %v", commands, err)
			}
			if test.valid {
				checks, err := runtime.provisionAgentChecks()
				if len(commands) != 0 || err != nil || len(checks) != 1 || checks[0] != test.check {
					t.Fatalf("configuration-only convergence = %v, %v, %v", commands, checks, err)
				}
			}
		})
	}
}

func TestProjectProbeOwnsRestrictedPolicy(t *testing.T) {
	incus := &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus"},
		Reconcile: ports.ReconcileState{
			ProjectFound: true, ProfileFound: true,
			ProjectConfig: map[string]string{
				"restricted": "true", "restricted.containers.nesting": "allow",
				"restricted.containers.privilege":    "unprivileged",
				"restricted.containers.interception": "block",
				"restricted.devices.disk":            "allow", "restricted.devices.disk.paths": "",
				"restricted.devices.unix-char": "allow", "restricted.devices.proxy": "allow",
			},
			ProfileDevices: map[string]map[string]string{
				"root": {"type": "disk"}, "eth0": {"type": "nic"},
			},
		},
	}
	runtime := Runtime{
		Incus:       incus,
		Environment: []string{"SUBYARD_HOME=/fixture-data", "SUBYARD_CONFIG_HOME=/fixture-config"},
		Yard:        domain.Context{IncusProject: "subyard", YardKind: domain.YardContainer},
	}
	for key, value := range map[string]string{"user.subyard.installation": "1", "user.subyard.operator_uid": strconv.Itoa(os.Getuid()), "user.subyard.data_home": "/fixture-data", "user.subyard.config_home": "/fixture-config"} {
		incus.Reconcile.ProjectConfig[key] = value
	}
	converged, err := runtime.CheckStage(context.Background(), "project")
	if err != nil || !converged {
		t.Fatalf("matching project rejected: %v, %v", converged, err)
	}
	incus.Reconcile.ProjectConfig["user.subyard.installation"] = domain.AdoptedInstallation
	incus.Reconcile.ProjectConfig["user.subyard.adopted_uuid"] = "historical-instance"
	incus.Reconcile.Instance.Config = map[string]string{"volatile.uuid": "authorized-successor"}
	if ready, err := runtime.CheckStage(context.Background(), "project"); err != nil || !ready {
		t.Fatal("adopted provenance blocked authorized instance recreation", ready, err)
	}
	delete(incus.Reconcile.ProjectConfig, "user.subyard.adopted_uuid")
	if _, err := runtime.CheckStage(context.Background(), "project"); err == nil {
		t.Fatal("adopted project without UUID accepted")
	}
	incus.Reconcile.ProjectConfig["user.subyard.installation"] = "1"
	incus.Reconcile.ProjectConfig["user.subyard.adopted_uuid"] = "historical-instance"
	if _, err := runtime.CheckStage(context.Background(), "project"); err == nil {
		t.Fatal("mixed creation and adoption ownership accepted")
	}
	delete(incus.Reconcile.ProjectConfig, "user.subyard.adopted_uuid")
	for _, key := range []string{"user.subyard.installation", "user.subyard.operator_uid", "user.subyard.data_home", "user.subyard.config_home"} {
		original := incus.Reconcile.ProjectConfig[key]
		incus.Reconcile.ProjectConfig[key] = "foreign"
		converged, err = runtime.CheckStage(context.Background(), "project")
		if err != nil || converged {
			t.Fatal("foreign project bypassed ownership apply guard", key, err)
		}
		incus.Reconcile.ProjectConfig[key] = original
	}
	incus.Reconcile.ProjectConfig["restricted"] = "false"
	converged, err = runtime.CheckStage(context.Background(), "project")
	if err != nil || converged {
		t.Fatalf("project policy drift accepted: %v, %v", converged, err)
	}
	incus.Reconcile.ProjectConfig["restricted"] = "true"
	runtime.Yard.NestedE2EVMs = true
	incus.Reconcile.ProjectConfig["restricted.containers.interception"] = "allow"
	converged, err = runtime.CheckStage(context.Background(), "project")
	if err != nil || !converged {
		t.Fatalf("trusted nested project rejected: %v, %v", converged, err)
	}
	delete(incus.Reconcile.ProfileDevices, "eth0")
	converged, err = runtime.CheckStage(context.Background(), "project")
	if err != nil || converged {
		t.Fatalf("missing project NIC accepted: %v, %v", converged, err)
	}
}

type vmPinIncusFixture struct {
	*testkit.Incus
	pinned   bool
	pinErr   error
	pinCalls []bool
}

func (fixture *vmPinIncusFixture) PinVMIPv4(_ context.Context, _ yardnetwork.Yard, apply bool) (bool, error) {
	fixture.pinCalls = append(fixture.pinCalls, apply)
	return fixture.pinned, fixture.pinErr
}

type pendingVMPinner struct {
	pending int
	calls   int
	err     error
}

func (pinner *pendingVMPinner) PinVMIPv4(context.Context, yardnetwork.Yard, bool) (bool, error) {
	pinner.calls++
	if pinner.calls <= pinner.pending {
		return false, fmt.Errorf("%w: guest eth0 has no unique IPv4 address matching its MAC", yardnetwork.ErrVMIPv4Pending)
	}
	return pinner.err == nil, pinner.err
}

// slowVMPinner answers once its probe deadline passes: with the deadline error
// when it honors it, otherwise with a success that arrives too late.
type slowVMPinner struct {
	honorDeadline bool
	calls         int
}

func (pinner *slowVMPinner) PinVMIPv4(ctx context.Context, _ yardnetwork.Yard, _ bool) (bool, error) {
	pinner.calls++
	deadline, bounded := ctx.Deadline()
	if !bounded {
		return false, errors.New("probe has no deadline")
	}
	if pinner.honorDeadline {
		<-ctx.Done()
		return false, ctx.Err()
	}
	time.Sleep(time.Until(deadline) + 50*time.Millisecond)
	return true, nil
}

// The first pin of a just-booted VM waits, bounded like the shell address wait,
// for the guest address; the failure names its cause and a working next step.
func TestVMIPv4PinWaitsBoundedForTheGuestAddress(t *testing.T) {
	interval := vmIPv4PollInterval
	vmIPv4PollInterval = 10 * time.Millisecond
	t.Cleanup(func() { vmIPv4PollInterval = interval })
	runtime := Runtime{Yard: domain.Context{YardName: "vpn", IncusProject: "subyard-vpn", YardInstanceName: "yard-vpn", YardKind: domain.YardVM},
		Environment: []string{"SUBYARD_VM_IPV4_TIMEOUT=60"}}
	late := &pendingVMPinner{pending: 3}
	if err := runtime.pinVMIPv4AfterBoot(context.Background(), late); err != nil || late.calls != 4 {
		t.Fatalf("pin did not wait for the guest address: calls=%d err=%v", late.calls, err)
	}
	runtime.Environment = []string{"SUBYARD_VM_IPV4_TIMEOUT=1"}
	never := &pendingVMPinner{pending: 1 << 30}
	started := time.Now()
	err := runtime.pinVMIPv4AfterBoot(context.Background(), never)
	if elapsed := time.Since(started); elapsed < time.Second || elapsed > 10*time.Second {
		t.Fatalf("pin wait ignored its bound: %s", elapsed)
	}
	if err == nil || !errors.Is(err, yardnetwork.ErrVMIPv4Pending) ||
		!strings.Contains(err.Error(), "VM subyard-vpn/yard-vpn has no pinnable IPv4 address after 1s") ||
		!strings.Contains(err.Error(), "no unique IPv4 address matching its MAC") ||
		!strings.Contains(err.Error(), "rerun yard -Y vpn init") {
		t.Fatalf("pin timeout lacks its cause or next step: %v", err)
	}
	// A refusal that waiting cannot change is returned at once.
	refused := &pendingVMPinner{err: errors.New("VM IPv4 \"10.0.0.2\" has another reservation owner")}
	if err := runtime.pinVMIPv4AfterBoot(context.Background(), refused); err == nil || refused.calls != 1 || !strings.Contains(err.Error(), "another reservation owner") {
		t.Fatalf("pin refusal was retried or lost: calls=%d err=%v", refused.calls, err)
	}
	// A slow probe gets only the remaining budget, and a late success is rejected.
	runtime.Environment = []string{"SUBYARD_VM_IPV4_TIMEOUT=1"}
	for _, slow := range []*slowVMPinner{{honorDeadline: true}, {}} {
		started = time.Now()
		err = runtime.pinVMIPv4AfterBoot(context.Background(), slow)
		if elapsed := time.Since(started); elapsed > 10*time.Second || slow.calls != 1 {
			t.Fatalf("slow probe exceeded the wait bound: honor=%v %s calls=%d", slow.honorDeadline, elapsed, slow.calls)
		}
		if err == nil || !strings.Contains(err.Error(), "no pinnable IPv4 address after 1s") {
			t.Fatalf("late or cancelled probe accepted: honor=%v %v", slow.honorDeadline, err)
		}
	}
	runtime.Environment = []string{"SUBYARD_VM_IPV4_TIMEOUT=0"}
	if err := runtime.pinVMIPv4AfterBoot(context.Background(), late); err == nil || !strings.Contains(err.Error(), "SUBYARD_VM_IPV4_TIMEOUT") {
		t.Fatalf("invalid wait bound accepted: %v", err)
	}
}

func TestVMPageReportingIsFixedAndScoped(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(root, "scripts", "03-create-subyard.sh"), []byte(
		"#!/bin/sh\ncase \"$1\" in --check-page-reporting-guest) exit \"${MOCK_GUEST_EXIT:-0}\" ;; esac\nexit 1\n"), 0o700)
	incus := &vmPinIncusFixture{pinned: true, Incus: &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus", Version: "6.0.6-debian13"},
		Reconcile: ports.ReconcileState{
			ProjectFound: true, ProfileFound: true, VolumeFound: true, InstanceFound: true,
			ProjectConfig: map[string]string{
				"restricted": "true", "restricted.containers.nesting": "allow",
				"restricted.containers.privilege":    "unprivileged",
				"restricted.containers.interception": "block",
				"restricted.devices.disk":            "allow", "restricted.devices.disk.paths": "",
				"restricted.devices.unix-char": "allow", "restricted.devices.proxy": "allow",
			},
			ProfileDevices: map[string]map[string]string{
				"root": {"type": "disk", "pool": "default", "path": "/", "size": "10GiB"},
				"eth0": {"type": "nic", "network": "incusbr0"},
			},
			Instance: ports.InstanceInfo{
				Status: "Running", Config: map[string]string{}, LocalConfig: map[string]string{
					"limits.cpu": "1", "limits.memory": "1GiB",
				},
				LocalDevices: map[string]map[string]string{
					"srv": {"type": "disk", "source": "yard-srv", "path": "/srv", "pool": "default"},
				},
				Devices: map[string]map[string]string{
					"root": {"type": "disk", "pool": "default", "path": "/", "size": "10GiB"},
					"eth0": {"type": "nic", "network": "incusbr0"},
					"srv":  {"source": "yard-srv", "path": "/srv", "pool": "default", "type": "disk"},
				},
			},
		},
	}}
	runtime := Runtime{
		Incus: incus, RepositoryRoot: root, Environment: []string{
			"SUBYARD_HOME=/fixture-data", "SUBYARD_CONFIG_HOME=/fixture-config",
			"VM_FREE_PAGE_REPORTING=1", "VM_PIN_IPV4=1", "ALLOWS_HOST_ACCESS=false",
			"LIMITS_CPU=1", "LIMITS_MEMORY=1GiB", "ROOT_DISK_SIZE=10GiB",
		},
		Yard: domain.Context{YardKind: domain.YardVM},
	}
	assertStage(t, runtime, "project", false, "missing low-level permission")
	incus.Reconcile.ProjectConfig["user.subyard.installation"] = "1"
	incus.Reconcile.ProjectConfig["user.subyard.operator_uid"] = strconv.Itoa(os.Getuid())
	incus.Reconcile.ProjectConfig["user.subyard.data_home"] = "/fixture-data"
	incus.Reconcile.ProjectConfig["user.subyard.config_home"] = "/fixture-config"
	// A previous release's project can lack the grant that the next start adds.
	// Exercise the ordered plan: project drift must not hide instance readiness.
	for _, reporting := range []string{"0", "1"} {
		t.Run("deferred grant reporting="+reporting, func(t *testing.T) {
			runtime.Environment[2] = "VM_FREE_PAGE_REPORTING=" + reporting
			raw := ""
			if reporting == "1" {
				raw = reportingOnlyQEMUConfig
			}
			incus.Reconcile.Instance.Config["raw.qemu.conf"] = raw
			incus.Reconcile.Instance.LocalConfig["raw.qemu.conf"] = raw
			stages := slices.DeleteFunc(application.InitStages(runtime.Yard), func(stage application.ReconcileStage) bool {
				return stage.ID != ports.ReconcileStageProject && stage.ID != ports.ReconcileStageInstance
			})
			plan, err := (application.Reconciler{Stages: stages, Runner: runtime}).Plan(context.Background())
			if err != nil || plan.Pending() != 0 || len(plan.Steps) != 2 || plan.Steps[1].Diagnostic != vmRawQEMUDeferred {
				t.Fatalf("previous owner state requires init or loses its diagnostic: plan=%+v err=%v", plan, err)
			}
			if incus.Reconcile.ProjectConfig["restricted.virtual-machines.lowlevel"] != "" {
				t.Fatal("readiness granted low-level permission")
			}
		})
	}
	runtime.Environment[2] = "VM_FREE_PAGE_REPORTING=0"
	delete(incus.Reconcile.Instance.Config, "raw.qemu.conf")
	delete(incus.Reconcile.Instance.LocalConfig, "raw.qemu.conf")
	incus.Reconcile.Instance.LocalConfig["limits.cpu"] = "2"
	assertStage(t, runtime, "project", false, "instance reconciliation needs the grant before writing its QEMU policy")
	incus.Reconcile.Instance.LocalConfig["limits.cpu"] = "1"
	incus.Reconcile.Instance.Config["raw.qemu.conf"] = domain.VMRawQEMUConfig(false)
	incus.Reconcile.Instance.LocalConfig["raw.qemu.conf"] = domain.VMRawQEMUConfig(false)
	assertStage(t, runtime, "project", false, "a current owner value does not trigger a start-time grant")
	incus.Reconcile.InstanceFound = false
	assertStage(t, runtime, "project", false, "new VM needs the grant before creation")
	incus.Reconcile.InstanceFound = true
	runtime.Environment[2] = "VM_FREE_PAGE_REPORTING=1"
	delete(incus.Reconcile.Instance.Config, "raw.qemu.conf")
	delete(incus.Reconcile.Instance.LocalConfig, "raw.qemu.conf")
	assertStage(t, runtime, "project", false, "reporting opt-in needs the grant before reconciliation")
	incus.Reconcile.ProjectConfig["restricted.virtual-machines.lowlevel"] = "allow"
	assertStage(t, runtime, "project", true, "dedicated project permission")
	assertStageConverged(t, runtime, false, "missing reporting override")
	incus.Reconcile.Instance.Config["raw.qemu.conf"] = domain.VMRawQEMUConfig(true)
	incus.Reconcile.Instance.LocalConfig["raw.qemu.conf"] = domain.VMRawQEMUConfig(true)
	assertStageConverged(t, runtime, true, "fixed reporting override")
	observation, err := runtime.ObserveStage(context.Background(), ports.ReconcileStageInstance)
	if err != nil || !observation.Converged || len(observation.Diagnostics) != 0 {
		t.Fatalf("current owner value reported a diagnostic: %#v, %v", observation, err)
	}
	incus.Reconcile.Instance.Config["raw.qemu.conf"] = "[device \"qemu_balloon\"]\nfree-page-reporting = \"on\""
	incus.Reconcile.Instance.LocalConfig["raw.qemu.conf"] = incus.Reconcile.Instance.Config["raw.qemu.conf"]
	observation, err = runtime.ObserveStage(context.Background(), ports.ReconcileStageInstance)
	if err != nil || !observation.Converged || !slices.Equal(observation.Diagnostics, []string{vmRawQEMUDeferred}) {
		t.Fatalf("running VM with its display is not converged with a next-start diagnostic: %#v, %v", observation, err)
	}
	incus.Reconcile.Instance.Config["raw.qemu.conf"] = domain.VMRawQEMUConfig(true)
	incus.Reconcile.Instance.LocalConfig["raw.qemu.conf"] = domain.VMRawQEMUConfig(true)
	runtime.Environment = append(runtime.Environment, "MOCK_GUEST_EXIT=10")
	assertStageConverged(t, runtime, false, "guest reporting feature unavailable")
	runtime.Environment[len(runtime.Environment)-1] = "MOCK_GUEST_EXIT=1"
	if _, err := runtime.CheckStage(context.Background(), "instance"); err == nil ||
		!strings.Contains(err.Error(), "Free Page Reporting guest check") {
		t.Fatalf("unexpected guest probe failure was not diagnosed: %v", err)
	}
	runtime.Environment = runtime.Environment[:len(runtime.Environment)-1]
	incus.pinned = false
	assertStageConverged(t, runtime, false, "missing pinned guest IPv4")
	incus.pinned = true
	incus.Reconcile.Instance.Devices["host-cache"] = map[string]string{"type": "disk", "source": "/srv/host-cache", "path": "/mnt/cache"}
	if _, err := runtime.CheckStage(context.Background(), "instance"); err == nil {
		t.Fatal("inherited host disk bypassed ALLOWS_HOST_ACCESS=false")
	}
	delete(incus.Reconcile.Instance.Devices, "host-cache")
	incus.Reconcile.Instance.Devices["host-kvm"] = map[string]string{"type": "unix-char", "source": "/dev/kvm", "path": "/dev/kvm"}
	if _, err := runtime.CheckStage(context.Background(), "instance"); err == nil {
		t.Fatal("inherited host device bypassed ALLOWS_HOST_ACCESS=false")
	}
	delete(incus.Reconcile.Instance.Devices, "host-kvm")
	incus.Reconcile.Instance.LocalDevices["root"] = map[string]string{"type": "disk", "pool": "other", "path": "/", "size": "20GiB"}
	incus.Reconcile.Instance.Devices["root"] = incus.Reconcile.Instance.LocalDevices["root"]
	if _, err := runtime.CheckStage(context.Background(), "instance"); err == nil {
		t.Fatal("local root override bypassed ROOT_DISK_SIZE")
	}
	delete(incus.Reconcile.Instance.LocalDevices, "root")
	incus.Reconcile.Instance.Devices["root"] = map[string]string{
		"type": "disk", "pool": "default", "path": "/", "size": "20GiB",
	}
	if _, err := runtime.CheckStage(context.Background(), "instance"); err == nil {
		t.Fatal("effective root size mismatch bypassed ROOT_DISK_SIZE")
	}
	incus.Reconcile.Instance.Devices["root"]["size"] = "10GiB"
	incus.Reconcile.Instance.Devices["subyard-e2e-routes"] = map[string]string{"type": "disk", "source": "/data/e2e/routes"}
	if _, err := runtime.CheckStage(context.Background(), "instance"); err == nil {
		t.Fatal("inherited shared route mount bypassed ALLOWS_HOST_ACCESS=false")
	}
	// The device boundary and the raw QEMU policy are reported together.
	incus.Reconcile.Instance.Config["raw.qemu.scriptlet"] = "foreign"
	if _, err := runtime.CheckStage(context.Background(), "instance"); err == nil ||
		!strings.Contains(err.Error(), "subyard-e2e-routes") || !strings.Contains(err.Error(), "unexpected effective raw.qemu.scriptlet on VM") {
		t.Fatalf("readiness dropped an independent device or raw QEMU finding: %v", err)
	}
	delete(incus.Reconcile.Instance.Config, "raw.qemu.scriptlet")
	delete(incus.Reconcile.Instance.Devices, "subyard-e2e-routes")
	assertStageConverged(t, runtime, true, "host device boundary restored")
	incus.Reconcile.Instance.LocalDevices["eth0"] = map[string]string{
		"type": "nic", "network": "incusbr0", "ipv4.address": "10.0.0.2",
	}
	incus.Reconcile.Instance.Devices["eth0"] = incus.Reconcile.Instance.LocalDevices["eth0"]
	if bounded, err := runtime.vmDeviceBoundary(incus.Reconcile); err != nil || !bounded {
		t.Fatalf("managed local IPv4 pin was rejected by host access boundary: %t, %v", bounded, err)
	}
	incus.Reconcile.Instance.Devices["eth0"]["network"] = "foreign"
	if bounded, err := runtime.vmDeviceBoundary(incus.Reconcile); err == nil || bounded {
		t.Fatalf("foreign primary NIC bypassed host access boundary: %t, %v", bounded, err)
	}
	delete(incus.Reconcile.Instance.LocalDevices, "eth0")
	incus.Reconcile.Instance.Devices["eth0"] = incus.Reconcile.ProfileDevices["eth0"]
	incus.Reconcile.Instance.Config["raw.qemu"] = "-device virtio-balloon-pci"
	if _, err := runtime.CheckStage(context.Background(), "instance"); err == nil {
		t.Fatal("foreign raw QEMU configuration accepted")
	}
	delete(incus.Reconcile.Instance.Config, "raw.qemu")
	delete(incus.Reconcile.Instance.LocalConfig, "raw.qemu.conf")
	if _, err := runtime.CheckStage(context.Background(), "instance"); err == nil {
		t.Fatal("inherited reporting override accepted")
	}
	incus.Reconcile.Instance.LocalConfig["raw.qemu.conf"] = domain.VMRawQEMUConfig(true)
	incus.Reconcile.ProfileConfig = map[string]string{"raw.qemu.conf": domain.VMRawQEMUConfig(true)}
	if _, err := runtime.CheckStage(context.Background(), "instance"); err == nil ||
		!strings.Contains(err.Error(), "unexpected inherited raw.qemu.conf") {
		t.Fatalf("profile reporting override shadowed by the managed local override was accepted: %v", err)
	}
	delete(incus.Reconcile.ProfileConfig, "raw.qemu.conf")
	incus.ServerInfo.Version = "6.19.1"
	assertStage(t, runtime, "project", true, "another Incus version supports project policy")
	assertStageConverged(t, runtime, true, "another Incus version supports reporting")
	runtime.Yard.YardKind = domain.YardContainer
	if _, err := runtime.CheckStage(context.Background(), "project"); err == nil {
		t.Fatal("VM container accepted")
	}
	runtime.Yard.YardKind = domain.YardVM
	testkit.WriteFile(t, filepath.Join(root, "scripts", "03-create-subyard.sh"), []byte(
		"#!/bin/sh\nexit 1\n"), 0o700)
	if err := runtime.ApplyStage(context.Background(), "instance"); err == nil ||
		!strings.Contains(err.Error(), "Free Page Reporting preflight") || len(incus.ConfigUpdates) != 0 {
		t.Fatalf("failed reporting preflight changed power metadata or gave no diagnostic: %v, %#v", err, incus.ConfigUpdates)
	}
	runtime.Environment = []string{"SUBYARD_HOME=/fixture-data", "SUBYARD_CONFIG_HOME=/fixture-config"}
	assertStage(t, runtime, "project", true, "ordinary yard ignores VM policy")
	runtime.Environment = []string{"VM_PIN_IPV4=1", "ALLOWS_HOST_ACCESS=false", "LIMITS_CPU=2", "LIMITS_MEMORY=2GiB"}
	incus.Reconcile.Instance.LocalConfig["limits.cpu"] = "2"
	incus.Reconcile.Instance.LocalConfig["limits.memory"] = "2GiB"
	assertStageConverged(t, runtime, true, "IPv4 pin and resource limits work without page reporting")
}

func TestVMMissingHostToolsAreRepairableIncusStageDrift(t *testing.T) {
	bin := t.TempDir()
	for _, tool := range []string{"jq", "git", "curl"} {
		testkit.WriteFile(t, filepath.Join(bin, tool), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	}
	incus := &testkit.Incus{ServerInfo: ports.ServerInfo{Version: "6.0.6"},
		Reconcile: ports.ReconcileState{HostPoolFound: true, HostNetworkFound: true}}
	runtime := Runtime{Incus: incus, Yard: domain.Context{YardKind: domain.YardVM},
		Environment:       []string{"VM_FREE_PAGE_REPORTING=1", "PATH=" + bin},
		ACLToolsAvailable: func() (bool, error) { return true, nil }}
	converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageIncus)
	if err != nil || converged {
		t.Fatalf("absent QEMU should be repairable stage drift: converged %t, err %v", converged, err)
	}
	testkit.WriteFile(t, filepath.Join(bin, "qemu-system-x86_64"), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	testkit.WriteFile(t, filepath.Join(bin, "conntrack"), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	converged, err = runtime.CheckStage(context.Background(), ports.ReconcileStageIncus)
	if err != nil || !converged {
		t.Fatalf("installed VM host tools should converge stage: converged %t, err %v", converged, err)
	}
	for _, kind := range []domain.YardKind{domain.YardVM, domain.YardContainer} {
		runtime.Yard.YardKind = kind
		runtime.ACLToolsAvailable = func() (bool, error) { return false, nil }
		converged, err = runtime.CheckStage(context.Background(), ports.ReconcileStageIncus)
		if err != nil || converged != (os.Getuid() == 0) {
			t.Fatalf("missing named-access tools should be repairable for %s: converged %t, err %v", kind, converged, err)
		}
		unsafe := errors.New("unsafe native ACL tool")
		runtime.ACLToolsAvailable = func() (bool, error) { return false, unsafe }
		converged, err = runtime.CheckStage(context.Background(), ports.ReconcileStageIncus)
		if os.Getuid() != 0 && (!errors.Is(err, unsafe) || converged) || os.Getuid() == 0 && (err != nil || !converged) {
			t.Fatalf("unsafe named-access tools should fail closed for %s: converged %t, err %v", kind, converged, err)
		}
		runtime.ACLToolsAvailable = func() (bool, error) { return true, nil }
		assertStage(t, runtime, "incus", true, "installed native ACL tools")
	}
}

func TestInstanceLimitApplyRejectsUnsafePowerBeforeMutation(t *testing.T) {
	for _, kind := range []domain.YardKind{domain.YardContainer, domain.YardVM} {
		for _, test := range []struct {
			name, status, cpu, memory string
			refused                   bool
		}{
			{name: "frozen CPU drift", status: "Frozen", cpu: "2", refused: true},
			{name: "unknown memory drift", status: "Unknown", memory: "4GiB", refused: true},
			{name: "missing power state", cpu: "2", memory: "4GiB", refused: true},
			{name: "running drift", status: "rUnNiNg", cpu: "2", memory: "4GiB"},
			{name: "stopped drift", status: "sToPpEd", cpu: "2", memory: "4GiB"},
			{name: "frozen empty limits", status: "Frozen"},
			{name: "unknown matching limits", status: "Unknown", cpu: "1", memory: "2GiB"},
		} {
			t.Run(string(kind)+"/"+test.name, func(t *testing.T) {
				runtime, incus := appArmorRuntime(t, "", false)
				runtime.Yard.YardKind = kind
				instance := incus.Instances["subyard/yard"]
				instance.Status = test.status
				instance.LocalConfig["limits.cpu"] = "1"
				instance.LocalConfig["limits.memory"] = "2GiB"
				incus.Instances["subyard/yard"] = instance
				called := filepath.Join(runtime.RepositoryRoot, "called")
				runtime.Environment = append(runtime.Environment, "LIMITS_CPU="+test.cpu,
					"LIMITS_MEMORY="+test.memory, "CALLED="+called)
				scripts := filepath.Join(runtime.RepositoryRoot, "scripts")
				if err := os.Mkdir(scripts, 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, filepath.Join(scripts, "03-create-subyard.sh"),
					[]byte("#!/bin/sh\nprintf 'called\\n' > \"$CALLED\"\n"), 0o700)
				err := runtime.ApplyStage(context.Background(), ports.ReconcileStageInstance)
				if test.refused {
					if len(incus.ConfigUpdates) != 0 || instance.Config["user.subyard.initialized"] != "true" {
						t.Fatal("unsafe limit update changed initialized power metadata")
					}
					if _, statErr := os.Stat(called); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatal("unsafe limit update invoked the shell adapter")
					}
					if err == nil || !strings.Contains(err.Error(), "power state") {
						t.Fatalf("unsafe limit update lacks a bounded diagnostic: %v", err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					if _, err := os.Stat(called); err != nil {
						t.Fatal("safe or unchanged limits did not reach the shell adapter")
					}
				}
			})
		}
	}
}

func TestInstanceLimitsDetectDriftForContainersAndVMs(t *testing.T) {
	bin := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	for _, kind := range []domain.YardKind{domain.YardContainer, domain.YardVM} {
		t.Run(string(kind), func(t *testing.T) {
			incus := &testkit.Incus{
				ServerInfo: ports.ServerInfo{Environment: "incus"},
				Reconcile: ports.ReconcileState{
					InstanceFound: true, VolumeFound: true,
					Instance: ports.InstanceInfo{
						Status: "Running", Config: map[string]string{},
						LocalConfig: map[string]string{
							"security.nesting": "true", "limits.cpu": "2", "limits.memory": "4GiB",
						},
						LocalDevices: map[string]map[string]string{
							"srv": {"source": "yard-srv", "path": "/srv", "pool": "default"},
						},
					},
				},
			}
			runtime := Runtime{Incus: incus, HostDeviceRoot: testkit.TempDir(t),
				Environment: []string{"PATH=" + bin, "LIMITS_CPU=2", "LIMITS_MEMORY=4GiB"},
				Yard:        domain.Context{YardKind: kind, Paths: domain.RuntimePaths{DataHome: "/data"}},
			}
			if kind == domain.YardVM {
				assertStageConverged(t, runtime, false, "VM needs an instance-owned IPv4 pin")
				incus.Reconcile.Instance.Devices = map[string]map[string]string{"eth0": {"ipv4.address": "10.0.0.2"}}
			}
			assertStageConverged(t, runtime, true, "matching requested limits")
			incus.Reconcile.Instance.LocalConfig["limits.cpu"] = "1"
			assertStageConverged(t, runtime, false, "CPU limit drift")
			incus.Reconcile.Instance.LocalConfig["limits.cpu"] = "2"
			incus.Reconcile.Instance.LocalConfig["limits.memory"] = "2GiB"
			assertStageConverged(t, runtime, false, "memory limit drift")
			runtime.Environment = []string{"PATH=" + bin, "LIMITS_CPU=", "LIMITS_MEMORY="}
			assertStageConverged(t, runtime, true, "empty settings preserve installed limits")
			delete(incus.Reconcile.Instance.LocalConfig, "limits.cpu")
			delete(incus.Reconcile.Instance.LocalConfig, "limits.memory")
			incus.Reconcile.Instance.Config["limits.cpu"] = "3"
			incus.Reconcile.Instance.Config["limits.memory"] = "6GiB"
			assertStageConverged(t, runtime, true, "empty settings preserve inherited limits")
			runtime.Environment = []string{"PATH=" + bin}
			assertStageConverged(t, runtime, true, "unset settings preserve inherited limits")
		})
	}
}

func TestInstanceProbeOwnsVolumeAndNestedBoundary(t *testing.T) {
	deviceRoot := t.TempDir()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(`#!/bin/sh
set -eu
[ "$*" = "show incus.service -p Environment --value" ] || exit 2
printf '%s\n' "${INCUS_SERVICE_ENV:-}"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	incus := &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus"},
		Reconcile: ports.ReconcileState{
			InstanceFound: true, VolumeFound: true,
			Instance: ports.InstanceInfo{
				Status:      "Running",
				Config:      map[string]string{},
				LocalConfig: map[string]string{"security.nesting": "true"},
				LocalDevices: map[string]map[string]string{
					"srv": {"source": "yard-srv", "path": "/srv", "pool": "default"},
				},
			},
		},
	}
	runtime := Runtime{
		Incus:       incus,
		Environment: []string{"PATH=" + bin, "INCUS_SERVICE_ENV="},
		Yard: domain.Context{
			IncusProject: "subyard", YardInstanceName: "yard", YardKind: domain.YardContainer,
			Paths: domain.RuntimePaths{DataHome: deviceRoot},
		},
		HostDeviceRoot: deviceRoot,
		ProcRoot:       filepath.Join(deviceRoot, "proc"),
	}
	writeUIDMap(t, runtime.ProcRoot, identityUIDMap)
	assertStageConverged(t, runtime, true, "matching instance")
	runtime.Environment[1] = "INCUS_SERVICE_ENV=INCUS_SECURITY_APPARMOR=false"
	assertStageConverged(t, runtime, false, "missing disabled-Incus AppArmor mask")
	maskFile := filepath.Join(deviceRoot, "docker-apparmor-disabled")
	incus.Reconcile.Instance.LocalDevices["subyard-docker-apparmor"] = map[string]string{
		"type": "disk", "source": "/dev/null",
		"path": "/sys/module/apparmor/parameters/enabled", "readonly": "true",
	}
	// An ordinary host keeps exactly the /dev/null mask that earlier releases expect.
	assertStageConverged(t, runtime, true, "disabled-Incus AppArmor mask on an ordinary host")
	testkit.WriteFile(t, maskFile, nil, 0644)
	incus.Reconcile.Instance.LocalDevices["subyard-docker-apparmor"]["source"] = maskFile
	assertStageConverged(t, runtime, false, "file-backed mask on an ordinary host")
	// A host inside a user namespace cannot bind /dev/null and needs the empty mask file.
	writeUIDMap(t, runtime.ProcRoot, "0 1000000 1000000000\n")
	assertStageConverged(t, runtime, true, "file-backed mask on a user-namespaced host")
	testkit.WriteFile(t, maskFile, []byte("foreign"), 0644)
	assertStageConverged(t, runtime, false, "non-empty mask file")
	if err := os.Remove(maskFile); err != nil {
		t.Fatal(err)
	}
	assertStageConverged(t, runtime, false, "missing mask file")
	empty := filepath.Join(deviceRoot, "empty")
	testkit.WriteFile(t, empty, nil, 0644)
	if err := os.Symlink(empty, maskFile); err != nil {
		t.Fatal(err)
	}
	assertStageConverged(t, runtime, false, "symlink at the mask path")
	if err := os.Remove(maskFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(maskFile, 0o755); err != nil {
		t.Fatal(err)
	}
	assertStageConverged(t, runtime, false, "directory at the mask path")
	if err := os.Remove(maskFile); err != nil {
		t.Fatal(err)
	}
	incus.Reconcile.Instance.LocalDevices["subyard-docker-apparmor"]["source"] = "/dev/null"
	assertStageConverged(t, runtime, false, "device-node mask on a user-namespaced host")
	writeUIDMap(t, runtime.ProcRoot, identityUIDMap)
	runtime.Environment[1] = "INCUS_SERVICE_ENV="
	assertStageConverged(t, runtime, false, "stale restored-Incus AppArmor mask")
	delete(incus.Reconcile.Instance.LocalDevices, "subyard-docker-apparmor")
	assertStageConverged(t, runtime, true, "restored Incus AppArmor")
	incus.Reconcile.Instance.Status = "Stopped"
	incus.Reconcile.Instance.Config["user.subyard.managed"] = "true"
	incus.Reconcile.Instance.Config["user.subyard.initialized"] = "true"
	incus.Reconcile.Instance.Config["user.subyard.desired_power"] = "running"
	assertStageConverged(t, runtime, false, "stopped desired-running power fence")
	incus.Reconcile.Instance.Status = "Running"
	incus.Reconcile.Instance.LocalDevices["srv"]["source"] = "wrong"
	assertStageConverged(t, runtime, false, "drifted volume")
	incus.Reconcile.Instance.LocalDevices["srv"]["source"] = "yard-srv"
	if err := os.WriteFile(filepath.Join(deviceRoot, "kvm"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// A host /dev/kvm alone does not reach the yard; a profile's
	// YARD_DEVICES=kvm attaches its own extras device.
	assertStageConverged(t, runtime, true, "host KVM without an owner")
	if runtime.CoreKVMDetached(context.Background()) {
		t.Fatal("plan names an absent core KVM device")
	}
	incus.Reconcile.Instance.LocalDevices["kvm"] = charDevice("/dev/kvm")
	assertStageConverged(t, runtime, false, "undeclared core KVM device")
	if !runtime.CoreKVMDetached(context.Background()) {
		t.Fatal("plan omits the undeclared core KVM device")
	}

	runtime.Yard.NestedE2EVMs = true
	incus.Reconcile.Instance.LocalConfig["security.syscalls.intercept.bpf"] = "true"
	incus.Reconcile.Instance.LocalConfig["security.syscalls.intercept.bpf.devices"] = "true"
	incus.Reconcile.Instance.LocalDevices["e2e-vsock"] = charDevice("/dev/vsock")
	incus.Reconcile.Instance.LocalDevices["e2e-vhost-vsock"] = charDevice("/dev/vhost-vsock")
	incus.Reconcile.Instance.LocalDevices["e2e-tun"] = charDevice("/dev/net/tun")
	assertStageConverged(t, runtime, true, "nested VM boundary")
	if runtime.CoreKVMDetached(context.Background()) {
		t.Fatal("plan detaches the nested KVM device")
	}
	delete(incus.Reconcile.Instance.LocalDevices, "e2e-vhost-vsock")
	assertStageConverged(t, runtime, false, "missing vhost-vsock mapping")
	incus.Reconcile.Instance.LocalDevices["e2e-vhost-vsock"] = charDevice("/dev/vhost-vsock")
	delete(incus.Reconcile.Instance.LocalDevices, "kvm")
	assertStageConverged(t, runtime, false, "missing nested KVM mapping")

	runtime.Yard.YardKind = domain.YardVM
	incus.Reconcile.Instance.LocalConfig = nil
	incus.Reconcile.Instance.LocalDevices = map[string]map[string]string{
		"srv": {"source": "yard-srv", "path": "/srv", "pool": "default"},
	}
	incus.Reconcile.Instance.Devices = map[string]map[string]string{"eth0": {"ipv4.address": "10.0.0.2"}}
	assertStageConverged(t, runtime, true, "VM volume")
	incus.Reconcile.Instance.LocalDevices["subyard-docker-apparmor"] = map[string]string{
		"type": "disk", "source": "/dev/null",
		"path": "/sys/module/apparmor/parameters/enabled", "readonly": "true",
	}
	assertStageConverged(t, runtime, false, "stale container AppArmor mask on VM")
}

func TestMountProbeDetectsMissingDriftedAndStaleDevices(t *testing.T) {
	incus := &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus"},
		Reconcile: ports.ReconcileState{InstanceFound: true, Instance: ports.InstanceInfo{
			LocalDevices: map[string]map[string]string{"host-cache": {
				"source": "/srv/subyard/host-cache", "path": "/mnt/cache",
			}},
		}},
	}
	runtime := Runtime{
		Incus: incus, Yard: domain.Context{Paths: domain.RuntimePaths{HostBase: "/srv/subyard"}},
		Environment: []string{"HOST_MOUNTS=host-cache:/mnt/cache:rw:0755"},
	}
	assertStage(t, runtime, "mounts", true, "matching mount")
	incus.Reconcile.Instance.LocalDevices["host-cache"]["path"] = "/wrong"
	assertStage(t, runtime, "mounts", false, "drifted mount")
	incus.Reconcile.Instance.LocalDevices["host-cache"]["path"] = "/mnt/cache"
	incus.Reconcile.Instance.LocalDevices["host-old"] = map[string]string{}
	assertStage(t, runtime, "mounts", false, "stale mount")
}

func TestExtrasDesiredStateIsParsedAndValidatedInGo(t *testing.T) {
	root := t.TempDir()
	writeProfile := func(name, contents string) {
		t.Helper()
		directory := filepath.Join(root, "config", "profiles", name)
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "profile.conf"),
			[]byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeProfile("a", "YARD_MOUNTS='cache:/srv/cache:rw:0755'\nYARD_CAPS='fuse'\n")
	writeProfile("b", "YARD_CAPS='rootless-docker fuse host-memory'\nYARD_DEVICES='gpu'\n")
	for _, environment := range [][]string{nil, {"ENVIRONMENT_PROFILES="}} {
		runtime := Runtime{RepositoryRoot: root, Environment: environment}
		values, err := runtime.extrasContext()
		if err != nil || values["SUBYARD_EXTRAS_MOUNTS"] != "" || values["SUBYARD_EXTRAS_CAPABILITIES"] != "" || values["SUBYARD_EXTRAS_DEVICES"] != "" || values["SUBYARD_EXTRAS_HOST_MEMORY"] != "0" {
			t.Fatalf("unselected packages supplied extras: %#v %v", values, err)
		}
	}
	runtime := Runtime{RepositoryRoot: root, Environment: []string{"ENVIRONMENT_PROFILES=a"}}
	values, err := runtime.extrasContext()
	if err != nil {
		t.Fatal(err)
	}
	if values["SUBYARD_EXTRAS_MOUNTS"] != "cache:/srv/cache:rw:0755" ||
		values["SUBYARD_EXTRAS_CAPABILITIES"] != "fuse" ||
		values["SUBYARD_EXTRAS_DEVICES"] != "" || values["SUBYARD_EXTRAS_HOST_MEMORY"] != "0" {
		t.Fatalf("unselected profile leaked extras: %#v", values)
	}
	runtime.Environment = []string{"ENVIRONMENT_PROFILES=a b"}
	values, err = runtime.extrasContext()
	if err != nil {
		t.Fatal(err)
	}
	if values["SUBYARD_EXTRAS_MOUNTS"] != "cache:/srv/cache:rw:0755" ||
		values["SUBYARD_EXTRAS_CAPABILITIES"] != "fuse rootless-docker" ||
		values["SUBYARD_EXTRAS_DEVICES"] != "gpu" || values["SUBYARD_EXTRAS_HOST_MEMORY"] != "1" {
		t.Fatalf("unexpected extras context: %#v", values)
	}
	// Operator values never reach a profile's evaluation, so an inheriting
	// profile declares nothing and an assigning one keeps its own value.
	writeProfile("inherit", "YARD_DEVICES=\"${YARD_DEVICES:-}\"\nYARD_MOUNTS=\"${YARD_MOUNTS:-}\"\nYARD_CAPS=\"${YARD_CAPS:-}\"\n")
	isolated := Runtime{RepositoryRoot: root, Environment: []string{"ENVIRONMENT_PROFILES=inherit b", "YARD_DEVICES=kvm fuse", "YARD_MOUNTS=other:/srv/other:ro:0700", "YARD_CAPS=nesting"}}
	values, err = isolated.extrasContext()
	if err != nil || values["SUBYARD_EXTRAS_DEVICES"] != "gpu" || values["SUBYARD_EXTRAS_MOUNTS"] != "" || values["SUBYARD_EXTRAS_CAPABILITIES"] != "fuse rootless-docker" {
		t.Fatalf("operator values reached profile extras: %#v, %v", values, err)
	}
	runtime.Yard.YardKind = domain.YardVM
	values, err = runtime.extrasContext()
	if err != nil || values["SUBYARD_EXTRAS_DEVICES"] != "" || values["SUBYARD_EXTRAS_HOST_MEMORY"] != "0" {
		t.Fatalf("VM inherited container-only device extras: %#v, %v", values, err)
	}
	// A VM yard reports a declared device as readiness state, not a silent skip.
	requests, err := runtime.profileRequests()
	if err != nil || len(requests.diagnostics) != 1 ||
		requests.diagnostics[0] != `YARD_DEVICES entry "gpu" in `+filepath.Join(root, "config", "profiles", "b", "profile.conf")+` is not applicable to VM yards` {
		t.Fatalf("VM device diagnostic = %#v, %v", requests.diagnostics, err)
	}
	observed := runtime
	observed.Incus = &testkit.Incus{}
	if observation, err := observed.ObserveStage(context.Background(), ports.ReconcileStageExtras); err != nil || !slices.Equal(observation.Diagnostics, requests.diagnostics) {
		t.Fatalf("extras observation diagnostics = %#v, %v", observation.Diagnostics, err)
	}
	for name, contents := range map[string]string{
		"mount":  "YARD_MOUNTS='cache:/srv/cache:rw:0755'\n",
		"cap":    "YARD_CAPS='fuse'\n",
		"device": "YARD_DEVICES='gpu'\n",
		"memory": "YARD_CAPS='host-memory'\n",
	} {
		writeProfile(name, contents)
		runtime.Environment = []string{"ENVIRONMENT_PROFILES=" + name, "ALLOWS_HOST_ACCESS=false"}
		if _, err := runtime.extrasContext(); err == nil {
			t.Fatalf("host-free role accepted %s from selected profile", name)
		}
	}
	writeProfile("bad", "YARD_MOUNTS='../escape:/srv/cache:rw:0755'\n")
	runtime.Environment = []string{"ENVIRONMENT_PROFILES=bad"}
	if _, err := runtime.extrasContext(); err == nil {
		t.Fatal("unsafe profile extras were accepted")
	}
	writeProfile("bad", "YARD_MOUNTS='cache:/srv/cache:rw:0755 cache:/srv/other:ro:0700'\n")
	if _, err := runtime.extrasContext(); err == nil {
		t.Fatal("ambiguous profile mount declarations were accepted")
	}
	// Every independent declaration refusal is reported, in stable order.
	writeProfile("bad", "YARD_CAPS='bogus'\nYARD_DEVICES='tape'\n")
	runtime.Environment = []string{"ENVIRONMENT_PROFILES=bad missing", "ALLOWS_HOST_ACCESS=false"}
	_, err = runtime.extrasContext()
	if err == nil {
		t.Fatal("invalid declarations were accepted")
	}
	for _, want := range []string{"forbids YARD_CAPS", "forbids YARD_DEVICES", `invalid YARD_CAPS entry "bogus"`, `invalid YARD_DEVICES entry "tape"`, "missing"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("collected refusal lacks %q: %v", want, err)
		}
	}
}

func TestExtrasAcceptsResourceOnlyProfileAndRejectsUnknownProfile(t *testing.T) {
	root := t.TempDir()
	resources := filepath.Join(root, "config", "profiles", "synthetic", "resources")
	if err := os.MkdirAll(resources, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resources, "sample.res"), []byte("resource\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{RepositoryRoot: root, Environment: []string{"ENVIRONMENT_PROFILES=synthetic"}}
	values, err := runtime.extrasContext()
	if err != nil {
		t.Fatalf("resource-only profile was rejected: %v", err)
	}
	if values["SUBYARD_EXTRAS_MOUNTS"] != "" ||
		values["SUBYARD_EXTRAS_CAPABILITIES"] != "" ||
		values["SUBYARD_EXTRAS_DEVICES"] != "" {
		t.Fatalf("resource-only profile produced extras: %#v", values)
	}

	runtime.Environment = []string{"ENVIRONMENT_PROFILES=missing"}
	if _, err := runtime.extrasContext(); err == nil {
		t.Fatal("unknown profile was accepted")
	}
}

func assertStageConverged(t *testing.T, runtime Runtime, want bool, label string) {
	assertStage(t, runtime, "instance", want, label)
}

func assertStage(t *testing.T, runtime Runtime, stage ports.ReconcileStageID, want bool, label string) {
	t.Helper()
	got, err := runtime.CheckStage(context.Background(), stage)
	if err != nil || got != want {
		t.Fatalf("%s: converged=%v, want %v, error=%v", label, got, want, err)
	}
}

func charDevice(path string) map[string]string {
	return map[string]string{"type": "unix-char", "source": path, "path": path}
}

func TestInstallIncusRejectsUnapprovedEndpointAndActorBeforeScript(t *testing.T) {
	for _, scenario := range []string{"custom socket", "custom directory", "unknown actor"} {
		t.Run(scenario, func(t *testing.T) {
			root := testkit.TempDir(t)
			if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(root, "installed")
			testkit.WriteFile(t, filepath.Join(root, "scripts", "01-install-incus.sh"), []byte("#!/bin/sh\nprintf mutation > '"+marker+"'\n"), 0700)
			runtime := Runtime{RepositoryRoot: root, Incus: &testkit.Incus{}}
			switch scenario {
			case "custom socket":
				runtime.Incus = incusclient.New(filepath.Join(root, "custom.socket"))
			case "custom directory":
				runtime.Environment = []string{"INCUS_DIR=" + root}
			case "unknown actor":
				runtime.Environment = []string{"SUBYARD_USER=subyard-no-such-operator"}
			}
			if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageIncus); err == nil {
				t.Fatal("unapproved installer inputs were accepted")
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unapproved installer wrote before refusal")
			}
		})
	}
}

func TestNetworkStageCapturesKernelActorBeforeElevatedScript(t *testing.T) {
	actor, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	root := testkit.TempDir(t)
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "arguments")
	testkit.WriteFile(t, filepath.Join(root, "scripts", "06-network.sh"), []byte("#!/bin/sh\nprintf '%s\\n' \"${SUBYARD_USER:-${SUDO_USER:-${USER:-root}}}\" \"$@\" > '"+marker+"'\n"), 0700)
	runtime := Runtime{RepositoryRoot: root, Environment: []string{"SUBYARD_USER=subyard-no-such-operator"}}
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageNetwork); err == nil {
		t.Fatal("unknown network actor accepted")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("network script ran before actor validation")
	}
	for _, environment := range [][]string{
		nil,
		{"SUBYARD_USER=" + actor.Username},
		{"SUDO_USER=subyard-no-such-operator", "USER=root"},
		{"SUBYARD_USER=" + actor.Username, "SUDO_USER=subyard-no-such-operator", "USER=root"},
	} {
		runtime.Environment = environment
		if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageNetwork); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(marker)
		if err != nil || string(data) != actor.Username+"\n--yes\n--operator-uid="+strconv.Itoa(os.Getuid())+"\n" {
			t.Fatalf("kernel actor not retained in script identity and argv: %v", err)
		}
	}
	// yard update names itself in the stage's next steps.
	runtime.Environment, runtime.FromUpdate = nil, true
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStageNetwork); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(marker); err != nil || !strings.HasSuffix(string(data), "\n--from-update\n") {
		t.Fatalf("update context not passed to the network stage: %q %v", data, err)
	}
}

func TestPowerStageKeepsCurrentActorAndPinnedRepository(t *testing.T) {
	actor, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	foreignUID := "0"
	if os.Getuid() == 0 {
		foreignUID = "65534"
	}
	foreign, err := user.LookupId(foreignUID)
	if err != nil {
		t.Fatal(err)
	}
	fixture := testkit.TempDir(t)
	repository := filepath.Join(fixture, "repository")
	if err := os.MkdirAll(filepath.Join(repository, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(fixture, "actor")
	testkit.WriteFile(t, filepath.Join(repository, "scripts", "install-power-reconciler.sh"), []byte(
		"#!/bin/sh\nprintf '%s\\n' \"$SUBYARD_USER\" \"$SUBYARD_CONFIG_HOME\" > \"$ACTOR_MARKER\"\n"), 0o700)
	pin, err := os.Open(repository)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	if err := os.Rename(repository, filepath.Join(fixture, "retained")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repository, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(repository, "scripts", "install-power-reconciler.sh"), []byte("#!/bin/sh\nexit 99\n"), 0o700)
	configHome := filepath.Join(fixture, "config")
	if err := os.Mkdir(configHome, 0o700); err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{
		RepositoryRoot: fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), pin.Fd()),
		Environment: []string{"SUDO_USER=" + foreign.Username, "USER=" + foreign.Username,
			"SUBYARD_CONFIG_HOME=" + configHome, "ACTOR_MARKER=" + marker},
	}
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStagePower); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != actor.Username+"\n"+configHome+"\n" {
		t.Fatalf("pinned power adapter did not retain the approved actor and config: %q, %v", data, err)
	}
}

func TestPowerStageRefusesDifferentExplicitActorBeforeScript(t *testing.T) {
	foreignUID := "0"
	if os.Getuid() == 0 {
		foreignUID = "65534"
	}
	foreign, err := user.LookupId(foreignUID)
	if err != nil {
		t.Fatal(err)
	}
	root := testkit.TempDir(t)
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "mutation")
	testkit.WriteFile(t, filepath.Join(root, "scripts", "install-power-reconciler.sh"), []byte(
		"#!/bin/sh\nprintf mutation > \"$ACTOR_MARKER\"\n"), 0o700)
	runtime := Runtime{RepositoryRoot: root, Environment: []string{
		"SUBYARD_USER=" + foreign.Username, "ACTOR_MARKER=" + marker,
	}}
	if err := runtime.ApplyStage(context.Background(), ports.ReconcileStagePower); err == nil ||
		!strings.Contains(err.Error(), "differs from the current caller") {
		t.Fatalf("different explicit power actor was not refused: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("power adapter executed before actor refusal")
	}
}

func TestVMDeviceBoundaryReportsEveryFinding(t *testing.T) {
	profile := map[string]map[string]string{
		"root": {"type": "disk", "path": "/", "pool": "default"},
		"eth0": {"type": "nic", "network": "incusbr0"},
	}
	state := ports.ReconcileState{ProfileDevices: profile, Instance: ports.InstanceInfo{
		LocalDevices: map[string]map[string]string{"root": {"type": "disk", "path": "/", "pool": "default", "size": "99GiB"}},
		Devices: map[string]map[string]string{
			"root":    {"type": "disk", "path": "/", "pool": "default", "size": "99GiB"},
			"eth0":    {"type": "nic", "network": "foreign"},
			"foreign": {"type": "unix-char", "source": "/dev/ttyUSB0"},
		},
	}}
	bounded, err := Runtime{Environment: []string{"ALLOWS_HOST_ACCESS=false"}}.vmDeviceBoundary(state)
	want := `effective device "foreign" violates ALLOWS_HOST_ACCESS=false; effective eth0 differs from the managed project profile; local root disk overrides the managed project profile`
	if bounded || err == nil || err.Error() != want {
		t.Fatalf("bounded=%t err=%v", bounded, err)
	}
}

func TestPowerImportCollectsForeignOwnersAndContinuesOtherYards(t *testing.T) {
	native := &testkit.Incus{Instances: map[string]ports.InstanceInfo{}}
	runtime := Runtime{Incus: native, ConfigWriter: native}
	for _, name := range []string{"alpha", "beta", "gamma"} {
		instance := ports.InstanceInfo{Name: name, Project: name, Status: "Stopped", Config: map[string]string{"user.subyard.name": "unregistered"}}
		if name == "gamma" {
			instance.Config = nil
		}
		native.Instances[name+"/"+name] = instance
		runtime.PowerYards = append(runtime.PowerYards, domain.Context{YardName: name, IncusProject: name, YardInstanceName: name})
	}
	err := runtime.importPowerState(context.Background())
	if err == nil || !strings.Contains(err.Error(), "yard alpha:") || !strings.Contains(err.Error(), "yard beta:") || !strings.Contains(err.Error(), "set INCUS_PROJECT or YARD_INSTANCE_NAME at yard scope") {
		t.Fatalf("lost per-yard refusal or exit: %v", err)
	}
	if len(native.ConfigUpdates) != 1 || native.ConfigUpdates[0].Project != "gamma" || native.Instances["alpha/alpha"].Config["user.subyard.name"] != "unregistered" {
		t.Fatalf("other yards not imported: %#v", native.ConfigUpdates)
	}
}

// Every independent source and convergence refusal is reported, in stable
// order; a device whose host node cannot be read has no convergence finding.
func TestExtrasNativePolicyReportsEveryRefusal(t *testing.T) {
	devices := t.TempDir()
	if err := os.WriteFile(filepath.Join(devices, "kvm"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := Runtime{HostDeviceRoot: devices}
	state := ports.ReconcileState{Instance: ports.InstanceInfo{
		LocalDevices: map[string]map[string]string{"yx-stale": {"type": "disk"}},
		Devices:      map[string]map[string]string{"yx-stale": {"type": "disk"}},
	}}
	extras := map[string]string{"SUBYARD_EXTRAS_CAPABILITIES": "nesting", "SUBYARD_EXTRAS_DEVICES": "kvm"}
	want := strings.Join([]string{
		`profile capability configuration "security.idmap.size" is not converged`,
		`profile capability configuration "security.syscalls.intercept.mknod" is not converged`,
		`profile capability configuration "security.syscalls.intercept.setxattr" is not converged`,
		`profile device "yx-dev-kvm" is not converged`,
		`profile device source "/dev/kvm" is not a character device`,
		`unselected profile device "yx-stale" remains`,
	}, "; ")
	for range 8 {
		if err := runtime.extrasNativePolicy(state, extras, true, nil); err == nil || err.Error() != want {
			t.Fatalf("refusals = %v", err)
		}
	}
	// A device root that is a regular file fails the node read itself.
	runtime.HostDeviceRoot = filepath.Join(devices, "kvm")
	state.Instance = ports.InstanceInfo{}
	unread := "stat " + filepath.Join(devices, "kvm", "kvm") + ": not a directory"
	if err := runtime.extrasNativePolicy(state, map[string]string{"SUBYARD_EXTRAS_DEVICES": "kvm"}, true, nil); err == nil || err.Error() != unread {
		t.Fatalf("unread node refusals = %v", err)
	}
}

// The extras stage detaches every owned yx-* device no selected profile
// requests, including one an ignored operator assignment supplied before. The
// init plan names each such device.
func TestExtrasDetachPlannedNamesUnrequestedOwnedDevices(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "config", "profiles", "a")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "profile.conf"), []byte("YARD_MOUNTS='cache:/srv/cache:rw:0755'\nYARD_DEVICES='kvm'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	devices := t.TempDir()
	for _, node := range []string{"kvm", "fuse", "dri/renderD128"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(devices, node)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(devices, node), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{"subyard/yard": {Name: "yard", Project: "subyard", LocalDevices: map[string]map[string]string{
		"eth0": {}, "yx-cache": {}, "yx-dev-kvm": {}, "yx-dev-fuse": {}, "yx-dev-dri-renderD128": {},
	}}}}
	runtime := Runtime{RepositoryRoot: root, Incus: incus, HostDeviceRoot: devices, Yard: domain.Context{IncusProject: "subyard", YardInstanceName: "yard", YardKind: domain.YardContainer},
		Environment: []string{"ENVIRONMENT_PROFILES=a", "YARD_DEVICES=fuse gpu"}}
	// The fixture's host nodes and mount directory are unverified; their
	// devices are still requested.
	detach, err := runtime.ExtrasDetachPlanned(context.Background())
	if err != nil || detach.Unverified || strings.Join(detach.Devices, " ") != "yx-dev-dri-renderD128 yx-dev-fuse" {
		t.Fatalf("detach = %#v, %v", detach, err)
	}
	// An unreadable instance names no device.
	incus.Err = errors.New("Incus is stopped")
	if detach, err := runtime.ExtrasDetachPlanned(context.Background()); err != nil || !detach.Unverified || len(detach.Devices) != 0 {
		t.Fatalf("unreadable detach = %#v, %v", detach, err)
	}
	// A declaration refusal surfaces even when the instance is unreadable.
	if err := os.WriteFile(filepath.Join(directory, "profile.conf"), []byte("YARD_DEVICES='tape'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.ExtrasDetachPlanned(context.Background()); err == nil || !strings.Contains(err.Error(), `invalid YARD_DEVICES entry "tape"`) {
		t.Fatalf("declaration refusal hidden: %v", err)
	}
	incus.Err = nil
	runtime.Yard.YardInstanceName = "absent"
	if err := os.WriteFile(filepath.Join(directory, "profile.conf"), []byte("YARD_DEVICES='kvm'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if detach, err := runtime.ExtrasDetachPlanned(context.Background()); err != nil || len(detach.Devices) != 0 {
		t.Fatalf("absent yard detaches %#v, %v", detach, err)
	}
}

// The runtime reports the test-vms engine of its exact broker instance; other
// stages have no engine to report.
func TestStageEngineChangedReadsTheBrokerEngine(t *testing.T) {
	root := testkit.TempDir(t)
	calls := filepath.Join(root, "calls")
	engine := filepath.Join(root, "engine")
	for _, name := range []string{"scripts/e2e-lab", "scripts/lib", "bin"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	testkit.WriteFile(t, engine, []byte("fixture engine\n"), 0700)
	for _, name := range []string{
		"scripts/e2e-lab/provision.sh", "scripts/e2e-lab/base.sh", "scripts/01-install-incus.sh",
		"scripts/lib/runtime.sh", "scripts/lib/engine-context.sh", "scripts/lib/ui.sh",
		"scripts/lib/host.sh", "scripts/lib/download.sh", "scripts/lib-power.sh",
	} {
		testkit.WriteFile(t, filepath.Join(root, name), []byte("fixture\n"), 0600)
	}
	testkit.WriteFile(t, filepath.Join(root, "bin/incus"), []byte(`#!/bin/sh
printf '%s\n' "$*" >> "$CALLS"
printf '1:foreign-engine:images:debian/13/cloud\n'
exit "$INCUS_RC"
`), 0700)
	// ProcessRunner resolves executable names through the process PATH.
	t.Setenv("PATH", filepath.Join(root, "bin")+":"+os.Getenv("PATH"))
	t.Setenv("CALLS", calls)
	runtime := Runtime{RepositoryRoot: root,
		Environment: []string{"PATH=" + os.Getenv("PATH"), "SUBYARD_DISPATCHER_PATH=" + engine, "NESTED_E2E_VMS=1", "INCUS_RC=0"},
		Yard: domain.Context{YardName: "test", IncusProject: "subyard-test", YardInstanceName: "yard-test",
			NestedE2EVMs: true, Paths: domain.RuntimePaths{DataHome: filepath.Join(root, "data")}},
	}
	if changed, err := runtime.StageEngineChanged(context.Background(), ports.ReconcileStageID("power")); err != nil || changed {
		t.Fatalf("another stage reported an engine: %v %v", changed, err)
	}
	if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("another stage read the broker: %v", err)
	}
	changed, err := runtime.StageEngineChanged(context.Background(), ports.ReconcileStageTestVMs)
	if err != nil || !changed {
		t.Fatalf("a foreign broker engine was not reported: %v %v", changed, err)
	}
	if got, err := os.ReadFile(calls); err != nil || string(got) != "config get yard-test user.subyard.test_vms_revision --project subyard-test\n" {
		t.Fatalf("engine read: %q %v", got, err)
	}
	runtime.Environment[len(runtime.Environment)-1] = "INCUS_RC=1"
	if _, err := runtime.StageEngineChanged(context.Background(), ports.ReconcileStageTestVMs); err == nil {
		t.Fatal("an unreadable broker engine was treated as observed")
	}
}

// boundPolicyFixture is a network policy that binds the yard, or fails to
// read the saved policy.
type boundPolicyFixture struct {
	*networkPolicyFixture
	bound   bool
	readErr error
}

func (fixture boundPolicyFixture) BindsYard(context.Context, string) (bool, error) {
	return fixture.bound, fixture.readErr
}

// A reset of the host's only yard keeps the shared bridge and pool when the
// saved policy binds the yard, and the teardown verifies that retention; a
// failed policy read refuses before the script runs.
func TestResetOfTheOnlyBoundYardKeepsTheSharedBridge(t *testing.T) {
	network := ports.TeardownResource{Kind: "network", Name: "incusbr0", Binding: "network-original", UsedBy: []string{"/1.0/profiles/default"}}
	pool := ports.TeardownResource{Kind: "pool", Name: "default", Binding: "pool-original"}
	for _, test := range []struct {
		name    string
		bound   bool
		readErr error
		want    string
	}{{name: "bound", bound: true, want: "1"}, {name: "unbound", want: "0"}, {name: "unreadable", readErr: errors.New("policy unreadable")}} {
		t.Run(test.name, func(t *testing.T) {
			root := testkit.TempDir(t)
			marker := filepath.Join(root, "keep-shared")
			if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(root, "scripts", "teardown-physical.sh"),
				[]byte("#!/bin/sh\nprintf %s \"$SUBYARD_TEARDOWN_KEEP_SHARED\" > \"$KEEP_MARKER\"\n"), 0700)
			approved := []ports.TeardownResource{network, pool, {Kind: "project", Name: "subyard", Binding: "project-original"}}
			remaining := []ports.TeardownResource{network, pool}
			incus := &resetSharedInventoryFixture{Incus: &testkit.Incus{}, before: approved, after: remaining}
			policy := boundPolicyFixture{networkPolicyFixture: &networkPolicyFixture{}, bound: test.bound, readErr: test.readErr}
			runtime := Runtime{RepositoryRoot: root, Incus: incus, NetworkPolicy: policy, Environment: []string{"KEEP_MARKER=" + marker},
				TeardownResources: approved, TeardownArtifacts: []ports.TeardownArtifact{},
				Yard: domain.Context{YardName: "default", IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0"}}
			err := runtime.Teardown(context.Background())
			keep, _ := os.ReadFile(marker)
			switch {
			case test.readErr != nil:
				if !errors.Is(err, test.readErr) || len(keep) != 0 {
					t.Fatalf("unreadable policy: err=%v keep=%q", err, keep)
				}
			case string(keep) != test.want || (err == nil) != test.bound:
				t.Fatalf("keep=%q err=%v", keep, err)
			}
		})
	}
}

// The policy refuses to start a bound yard without its project. A repeated
// teardown whose interrupted run deleted the instance still finishes; one with
// the instance, or of an unbound yard, stays guarded.
func TestResetTeardownFinishesAfterItsInstanceIsGone(t *testing.T) {
	pool := ports.TeardownResource{Kind: "pool", Name: "default", Binding: "pool-original"}
	project := ports.TeardownResource{Kind: "project", Name: "subyard", Binding: "project-original"}
	instance := ports.TeardownResource{Kind: "instance", Name: "yard", Binding: "instance-original"}
	refusal := errors.New("yard default is missing its project/profile")
	for _, test := range []struct {
		name   string
		bound  bool
		before []ports.TeardownResource
		want   error
	}{
		{name: "project gone", bound: true, before: []ports.TeardownResource{pool}},
		{name: "instance gone", bound: true, before: []ports.TeardownResource{pool, project}},
		{name: "instance present", bound: true, before: []ports.TeardownResource{pool, project, instance}, want: refusal},
		{name: "unbound", before: []ports.TeardownResource{pool}, want: refusal},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := testkit.TempDir(t)
			marker := filepath.Join(root, "finished")
			if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(root, "scripts", "teardown-physical.sh"), []byte("#!/bin/sh\n: > \"$MARKER\"\n"), 0700)
			runtime := Runtime{
				RepositoryRoot: root, Environment: []string{"MARKER=" + marker},
				NetworkPolicy:     boundPolicyFixture{networkPolicyFixture: &networkPolicyFixture{startErr: refusal}, bound: test.bound},
				Incus:             &resetSharedInventoryFixture{Incus: &testkit.Incus{}, before: test.before, after: []ports.TeardownResource{pool}},
				TeardownResources: []ports.TeardownResource{pool, project, instance}, TeardownArtifacts: []ports.TeardownArtifact{},
				Yard: domain.Context{YardName: "default", IncusProject: "subyard", YardInstanceName: "yard", IncusBridge: "incusbr0"},
			}
			if err := runtime.Teardown(context.Background()); !errors.Is(err, test.want) {
				t.Fatalf("teardown = %v, want %v", err, test.want)
			}
			if _, err := os.Stat(marker); (err == nil) != (test.want == nil) {
				t.Fatalf("teardown script ran = %v, want %v", err == nil, test.want == nil)
			}
		})
	}
}

// The policy saved the preview ingress of a VM yard. Its interrupted teardown deleted the
// instance and with it the live ingress; the repeat finishes and keeps the yard's binding.
func TestResetTeardownFinishesWithASavedIngress(t *testing.T) {
	ctx := context.Background()
	runtime, host := newHostRuntime(false)
	policy := yardnetworktest.Service(yardnetwork.IDKeyedHost{Host: host, IDs: func() (map[string]string, error) { return map[string]string{}, nil }})
	policy.DefaultOn = true
	runtime.NetworkPolicy = &policy
	yard := &host.Snapshot.Yards[0]
	address := "10.80.0.10"
	device := previewroute.Device("192.168.1.20", "32222", address)
	yard.InstanceFound = true
	yard.InstanceInfo = ports.InstanceInfo{Type: domain.YardVM, Status: "Stopped", LocalConfig: map[string]string{previewroute.Key: "v2:192.168.1.20:32222:" + address},
		LocalDevices: map[string]map[string]string{previewroute.DeviceName: device},
		Devices:      map[string]map[string]string{previewroute.DeviceName: device, "eth0": {"type": "nic", "ipv4.address": address}}}
	yard.ProfileDevices["eth0"]["ipv4.address"] = address
	if err := runtime.ApplyStage(ctx, ports.ReconcileStageNetworkPolicy); err != nil {
		t.Fatal(err)
	}
	saved := host.Stored
	if len(saved.Policy.Bindings) != 1 || len(saved.Policy.Bindings[0].ApprovedIngress) != 1 {
		t.Fatalf("saved policy = %+v", saved.Policy)
	}
	yard.InstanceFound, yard.InstanceInfo = false, ports.InstanceInfo{Status: "Stopped"}
	project := ports.TeardownResource{Kind: "project", Name: "subyard-demo", Binding: "project-original"}
	runtime.RepositoryRoot = testkit.TempDir(t)
	if err := os.Mkdir(filepath.Join(runtime.RepositoryRoot, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(runtime.RepositoryRoot, "scripts", "teardown-physical.sh"), []byte("#!/bin/sh\nexit 0\n"), 0700)
	runtime.Incus = &resetSharedInventoryFixture{Incus: &testkit.Incus{}, before: []ports.TeardownResource{project}}
	runtime.TeardownResources, runtime.TeardownArtifacts = []ports.TeardownResource{project}, []ports.TeardownArtifact{}
	if err := runtime.Teardown(ctx); err != nil {
		t.Fatal(err)
	}
	if host.Stored.Content != saved.Content {
		t.Fatal("the teardown changed the saved policy")
	}
}
