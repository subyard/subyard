package releaseruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

func strictRollbackFixture(t *testing.T, version string) (*Runtime, options, publishedCandidate, releasetransition.ProcessRequest, string) {
	t.Helper()
	runtime, parsed, target, request, called := vmQEMURollbackFixture(t, false)
	t.Cleanup(func() { _ = runtime.Close() })
	engine := filepath.Join(target.root, "bin/yard-engine")
	payload, err := os.ReadFile(engine)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, engine, bytes.ReplaceAll(payload, []byte("yard-engine 1.2.3"), []byte("yard-engine "+version)), 0o700)
	rewriteReleaseOwnerManifest(t, target)
	return runtime, parsed, target, request, called
}

func writeRollbackSetting(t *testing.T, path, value string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, path, []byte(value), mode)
}

func TestStrictRollbackCollectsConfigurationFindings(t *testing.T) {
	runtime, parsed, target, request, called := strictRollbackFixture(t, "0.32.0")
	source := runtime.config.RepositoryRoot
	for name, extra := range map[string]string{"owner": `,"owner_service":"owner.sh"`, "plain": "", "other": ""} {
		path := filepath.Join(source, "config/profiles", name)
		writeRollbackSetting(t, filepath.Join(path, "owner.sh"), "#!/bin/sh\n", 0o700)
		testkit.WriteFile(t, filepath.Join(path, "profile.json"), []byte(`{"schema_version":1`+extra+`}`), 0o600)
	}
	testkit.WriteFile(t, filepath.Join(source, "config/profiles/plain/profile.json"),
		[]byte(`{"schema_version":1,"settings":[{"name":"FUTURE_SETTING","type":"string","scopes":["shared","yard"],"application":"next-command","optional":true}]}`), 0o600)
	writeRollbackSetting(t, filepath.Join(source, "config/agents/compat-agent/integration.json"),
		`{"schema_version":1,"command":"compat-agent"}`, 0o600)
	home := request.ConfigHome
	writeRollbackSetting(t, filepath.Join(home, "overrides/shared/config.env"), "FUTURE_SETTING=\n", 0o600)
	writeRollbackSetting(t, filepath.Join(home, "yards/default/config.env"), "ENVIRONMENT_PROFILES=owner plain other compat-hidden\nFUTURE_SETTING=never-render-this-value\nCODING_TOOL_INTEGRATIONS=compat-agent other-agent\n", 0o600)
	writeRollbackSetting(t, filepath.Join(home, "yards/alpha/config.env"), "FUTURE_ALPHA=\n", 0o600)
	writeRollbackSetting(t, filepath.Join(home, "yards/broken/config.env"), "YARD_KIND=bogus\n", 0o600)

	_, err := prepareCandidateTransitionForTest(runtime, context.Background(), parsed, target, request)
	var refusal publicReleaseInspectionError
	if !errors.As(err, &refusal) {
		t.Fatalf("expected public refusal, got %v", err)
	}
	if err := refusal.outcome.ValidateInspection(releasetransition.Goal{Target: request.Target, Direction: request.Direction}); err != nil {
		t.Fatal(err)
	}
	details := fmt.Sprint(err)
	for _, want := range []string{"yard -Y default profile disable owner", "selects profile plain", "selects profile other",
		"yard -Y default config unset FUTURE_SETTING --scope shared --local",
		"yard -Y default config unset FUTURE_SETTING --scope yard --local", "FUTURE_ALPHA", "incompatible CODING_TOOL_INTEGRATIONS selects integration compat-agent", "yard broken: release release-b cannot read the yard settings"} {
		if !strings.Contains(details, want) {
			t.Errorf("missing %q in %s", want, details)
		}
	}
	if strings.Contains(details, "never-render-this-value") || strings.Contains(details, "compat-hidden") || strings.Contains(details, "other-agent") ||
		strings.Count(details, "incompatible FUTURE_SETTING: yard -Y default config unset FUTURE_SETTING --scope shared") != 1 {
		t.Fatalf("leaked or repeated finding: %s", details)
	}
	if _, err := os.Stat(called); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incompatible target inspected: %v", err)
	}
	prepared, err := runtime.inspectionFailure(options{check: true, json: true}, refusal)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepared.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	stdout, stderr := fmt.Sprint(runtime.config.Stdout), fmt.Sprint(runtime.config.Stderr)
	if !strings.Contains(stdout, "findings omitted") || strings.Contains(stdout, home) ||
		!strings.Contains(stderr, "profile disable owner") || !strings.Contains(stderr, "FUTURE_ALPHA") ||
		!strings.Contains(stderr, "selects integration compat-agent") || strings.Contains(stderr, "other-agent") ||
		!strings.Contains(stderr, "yards/broken/config.env:1") {
		t.Fatalf("check diagnostics stdout=%s stderr=%s", stdout, stderr)
	}
}

func TestStrictRollbackConfigurationRecheckedBeforeExecution(t *testing.T) {
	runtime, parsed, target, request, called := strictRollbackFixture(t, "0.32.0")
	prepared, err := prepareCandidateTransitionForTest(runtime, context.Background(), parsed, target, request)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(called)
	if err != nil {
		t.Fatal(err)
	}
	writeRollbackSetting(t, filepath.Join(request.ConfigHome, "config.env"), "FUTURE_SETTING=\n", 0o600)
	if err := prepared.Execute(context.Background()); err == nil || !strings.Contains(err.Error(), "FUTURE_SETTING") {
		t.Fatalf("execution refusal = %v", err)
	}
	after, err := os.ReadFile(called)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("incompatible target executed: %v", err)
	}
}

func TestStrictRollbackCutoffAndIndependentChecks(t *testing.T) {
	for _, version := range []string{"0.32.0", "0.33.0", "1.2.3"} {
		t.Run(version, func(t *testing.T) {
			runtime, parsed, target, request, _ := strictRollbackFixture(t, version)
			writeConfigLayoutManifest(t, request.ConfigHome, 2, true)
			writeVMRollbackSettings(t, request.ConfigHome, "default", "1")
			writeRollbackSetting(t, filepath.Join(request.ConfigHome, "config.env"), "FUTURE_SETTING=\n", 0o600)
			runtime.config.YardInstance = func(context.Context, config.Loaded) (ports.InstanceInfo, error) {
				return ports.InstanceInfo{Type: domain.YardVM, LocalConfig: map[string]string{"raw.qemu.conf": domain.VMRawQEMUConfig(true)}}, nil
			}
			_, err := prepareCandidateTransitionForTest(runtime, context.Background(), parsed, target, request)
			outcome := outcomeOf(t, err)
			for _, want := range []string{"headless VM", "local-first Git configuration cache"} {
				if !strings.Contains(outcome.Message, want) {
					t.Errorf("missing %q in %v", want, err)
				}
			}
			if strings.Contains(outcome.Message, "FUTURE_SETTING") != (version == "0.32.0") {
				t.Fatalf("configuration cutoff %s: %v", version, err)
			}
		})
	}
}

func TestStrictRollbackDoesNotOfferPreparationWithConfigFindings(t *testing.T) {
	fixture := newPreparedRollbackFixture(t, preparedSample)
	writeRollbackSetting(t, filepath.Join(fixture.home, "config.env"), "FUTURE_SETTING=\n", 0o600)
	prepared, err := fixture.prepare(t)
	if outcome := outcomeOf(t, err); outcome.Code != releasetransition.CodeRollbackIncompatible ||
		!strings.Contains(outcome.Message, "FUTURE_SETTING") || prepared.Action != "" {
		t.Fatalf("configuration refusal offered preparation: %v, %v", prepared.Action, err)
	}
	if len(fixture.applies) != 0 {
		t.Fatalf("configured refusal applied %v", fixture.applies)
	}
	fixture.assertUnchanged(t)
	fixture.formats["named"] = 0
	_, err = fixture.prepare(t)
	if outcome := outcomeOf(t, err); !strings.Contains(outcome.Message, "FUTURE_SETTING") ||
		!strings.Contains(outcome.Message, "yard named is stopped") || outcome.Retry != "run yard -Y named start" {
		t.Fatalf("configuration and format refusals did not coexist: %v", err)
	}
}

func TestStrictRollbackPendingJournalUsesFileRemedies(t *testing.T) {
	fixture := newProtectedRuntimeTransitionFixture(t, releasetransition.JournalAuthorized, "0.32.0")
	payload, err := os.ReadFile(fixture.journalPath)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := releasetransition.ParseJournal(payload)
	if err != nil {
		t.Fatal(err)
	}
	journal.Goal.Direction = releasetransition.DirectionActivatePrevious
	payload, err = releasetransition.MarshalJournal(journal)
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, fixture.journalPath, payload, 0o600)
	if err := os.Symlink("releases/"+fixture.target, filepath.Join(fixture.runtimeRoot, "previous")); err != nil {
		t.Fatal(err)
	}

	runtime, source, _, _, _ := retainedRuntimeFixture(t)
	runtime.config.RepositoryRoot, runtime.config.Inputs = source, fixtureCommandInputs(fixture.environment())
	writeRollbackSetting(t, filepath.Join(source, "config/profiles/plain/profile.json"),
		`{"schema_version":1,"settings":[{"name":"FUTURE_SETTING","type":"string","scopes":["host"],"application":"next-command","optional":true}]}`, 0o600)
	path := filepath.Join(fixture.configHome, "config.env")
	writeRollbackSetting(t, path, "FUTURE_SETTING=\n", 0o600)
	inspection, err := runtime.InspectMutationGateInspection(context.Background(), fixture.runtimeRoot, fixture.configHome, "default")
	if err != nil || inspection == nil || inspection.Outcome.Code != releasetransition.CodeRollbackIncompatible ||
		strings.Contains(inspection.Outcome.Message, "config unset") || !strings.Contains(inspection.Outcome.Message, "edit the host settings at line 1 (see stderr of yard update --check)") {
		t.Fatalf("pending rollback gate = %+v, %v", inspection, err)
	}
	if err := inspection.Outcome.ValidateInspection(journal.Goal); err != nil {
		t.Fatal(err)
	}
	_, err = runtime.inspectProtectedTransition(context.Background(), fixture.runtimeRoot, fixture.configHome, "default", nil)
	if err == nil || !strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "config unset") {
		t.Fatalf("pending rollback detail = %v", err)
	}
	if after, err := os.ReadFile(fixture.journalPath); err != nil || !bytes.Equal(after, payload) {
		t.Fatalf("rollback refusal changed journal: %v", err)
	}
}

func TestStrictRollbackLegacyDevSudo(t *testing.T) {
	runtime, parsed, target, request, called := strictRollbackFixture(t, "0.30.0")
	path := filepath.Join(request.ConfigHome, "yards/default/config.env")
	writeRollbackSetting(t, path, "DEV_SUDO=yes\n", 0o600)
	_, err := prepareCandidateTransitionForTest(runtime, context.Background(), parsed, target, request)
	outcome := outcomeOf(t, err)
	if outcome.Code != releasetransition.CodeRollbackIncompatible ||
		!strings.Contains(outcome.Message, "yard -Y default config unset DEV_SUDO --scope yard --local") || strings.Contains(err.Error(), "DEV_SUDO=yes") {
		t.Fatalf("legacy DEV_SUDO refusal = %v", err)
	}
	if _, err := os.Stat(called); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incompatible target inspected: %v", err)
	}
	testkit.WriteFile(t, path, []byte("DEV_SUDO=1\n"), 0o600)
	if _, err := prepareCandidateTransitionForTest(runtime, context.Background(), parsed, target, request); err != nil {
		t.Fatalf("legacy DEV_SUDO accepted spelling refused: %v", err)
	}
}

func TestStrictRollbackRemedyNamesInspectionCommand(t *testing.T) {
	for _, test := range []struct {
		direction releasetransition.Direction
		command   string
	}{
		{releasetransition.DirectionActivatePrevious, "yard update --rollback"},
		{releasetransition.DirectionActivateTarget, "yard update --version 0.32.0"},
	} {
		t.Run(string(test.direction), func(t *testing.T) {
			runtime, parsed, target, request, _ := strictRollbackFixture(t, "0.32.0")
			request.Direction = test.direction
			writeRollbackSetting(t, filepath.Join(request.ConfigHome, "config.env"), "FUTURE_SETTING=\n", 0o600)
			_, err := prepareCandidateTransitionForTest(runtime, context.Background(), parsed, target, request)
			if outcome := outcomeOf(t, err); !strings.Contains(outcome.Message, "see stderr of "+test.command+")") {
				t.Fatalf("direction remedy = %v", err)
			}
		})
	}
}

func TestStrictRollbackRefusesUnknownTargetVersion(t *testing.T) {
	runtime, _, target, request, _ := strictRollbackFixture(t, "0.32.0")
	verified, err := runtime.verifyPublishedCandidate(context.Background(), target, request.RuntimeRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer verified.Close()
	verified.version = "invalid"
	_, err = runtime.rollbackCompatibility(context.Background(), verified, request, nil, false)
	if outcome := outcomeOf(t, err); outcome.Retry != "retain a release with a valid version" ||
		!strings.Contains(outcome.Message, "cannot determine the target version") {
		t.Fatalf("unknown target version = %v", err)
	}

	runtime.config.YardInstance = func(context.Context, config.Loaded) (ports.InstanceInfo, error) {
		return ports.InstanceInfo{Type: domain.YardVM, LocalConfig: map[string]string{"raw.qemu.conf": domain.VMRawQEMUConfig(true)}}, nil
	}
	for i := range 12 {
		writeVMRollbackSettings(t, request.ConfigHome, fmt.Sprintf("yard-%02d", i), "1")
	}
	_, err = runtime.rollbackCompatibility(context.Background(), verified, request, nil, false)
	if outcome := outcomeOf(t, err); outcome.Retry != "retain a release with a valid version" ||
		!strings.Contains(outcome.Message, "rollback requires a retained release with a valid version") ||
		!strings.Contains(err.Error(), "cannot determine the target version") {
		t.Fatalf("bounded unknown target version = %v", err)
	}
}
