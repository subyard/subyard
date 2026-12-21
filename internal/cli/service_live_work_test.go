package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/audit"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// failingPrompter fails a test that should not ask.
type failingPrompter struct{ t *testing.T }

func (prompter failingPrompter) Confirm(context.Context, domain.ConfirmationRequest) (bool, error) {
	prompter.t.Fatal("idle or consented live work asked a question")
	return false, nil
}

func liveWorkPrompt(answer string, interactive bool) streamPrompt {
	return streamPrompt{input: strings.NewReader(answer), output: &bytes.Buffer{}, interactive: func() bool { return interactive }}
}

func serviceEvents(t *testing.T, program *CLI) []audit.ServiceEvent {
	t.Helper()
	home, _, _, err := program.servicePaths()
	if err != nil {
		t.Fatal(err)
	}
	events, err := (audit.ServiceHistory{Home: home}).Read(audit.ServiceHistoryRetention)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

// A recreation reads its live work immediately before the stop and asks a
// separate question that defaults to no. Idle work needs none and --yes
// answers it; no, EOF and a non-terminal keep the previous runtime for this
// update with its warning and commands. The work started after the plan and
// after the preflight is what is asked about and recorded.
func TestServiceRecreationAsksBeforeInterruptingLiveWork(t *testing.T) {
	lease := audit.ServiceLiveWork{Kind: "lease", ID: "slot-001", State: "held", Yard: "client"}
	for _, scenario := range []string{"idle", "yes-flag", "answer-yes", "answer-no", "enter", "eof", "non-terminal"} {
		t.Run(scenario, func(t *testing.T) {
			program, _, _, stage, calls := serviceRecreationFixture(t)
			var stderr bytes.Buffer
			program.options.Stderr = &stderr
			var live []audit.ServiceLiveWork
			stage.recreation.target, stage.recreation.operation = "next-release", "operation-a"
			stage.recreation.liveWork = func(context.Context, *serviceSelection) []audit.ServiceLiveWork { return live }
			// Neither the plan nor the preflight asks.
			stage.recreation.consent.prompt = failingPrompter{t}
			releases := releasetransition.ReleasePair{From: "previous-release", Target: "next-release"}
			before, err := stage.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.From})
			if err != nil || before.Converged || len(before.Consequences) != 2 ||
				before.Consequences[1] != "if service fixture-service in yard fixture-runtime has live work when it is stopped, a separate question, default no, decides whether to interrupt it" {
				t.Fatalf("plan: %+v %v", before, err)
			}
			if err := stage.PreflightActivation(context.Background()); err != nil {
				t.Fatal(err)
			}
			// Work starts between the preflight and the stage's stop.
			if scenario != "idle" {
				live = []audit.ServiceLiveWork{lease}
			}
			switch scenario {
			case "yes-flag":
				stage.recreation.consent = liveWorkConsent{assumeYes: true, prompt: failingPrompter{t}}
			case "answer-yes":
				stage.recreation.consent.prompt = liveWorkPrompt("y\n", true)
			case "answer-no":
				stage.recreation.consent.prompt = liveWorkPrompt("n\n", true)
			case "enter":
				stage.recreation.consent.prompt = liveWorkPrompt("\n", true)
			case "eof":
				stage.recreation.consent.prompt = liveWorkPrompt("", true)
			case "non-terminal":
				stage.recreation.consent.prompt = liveWorkPrompt("y\n", false)
			}
			if err := stage.Reconcile(context.Background(), releasetransition.ReleaseLinks{Active: releases.Target}); err != nil {
				t.Fatal(err)
			}
			interrupted := scenario == "idle" || scenario == "yes-flag" || scenario == "answer-yes"
			if interrupted != (len(calls.calls) == 3) || !interrupted && len(calls.calls) != 0 {
				t.Fatalf("children: %v", calls.calls)
			}
			events := serviceEvents(t, program)
			if len(events) != 1 || events[0].Service != "fixture-service" || events[0].Yard != "fixture-runtime" || events[0].Reason != "release-update" || events[0].TargetRelease != "next-release" {
				t.Fatalf("service history: %+v", events)
			}
			wantStatus := "success"
			if !interrupted {
				wantStatus = "declined"
			}
			if events[0].Status != wantStatus || len(events[0].LiveWork) != len(live) || len(live) != 0 && events[0].LiveWork[0] != lease || events[0].ErrorCode != "" {
				t.Fatalf("service history: %+v", events[0])
			}
			after, err := stage.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.Target})
			if err != nil || !after.Converged || len(after.Consequences) != 0 {
				t.Fatalf("after: %+v %v", after, err)
			}
			if interrupted {
				return
			}
			kept := "service fixture-service in yard fixture-runtime keeps its previous engine: the operator kept its live work during this update; yard update recreates it once that work has ended; recreate it with yard service remove fixture-service, then yard service install fixture-service --yard fixture-runtime"
			if len(after.Warnings) != 1 || after.Warnings[0] != kept || !strings.Contains(stderr.String(), "the operator kept its live work; recreate it with") {
				t.Fatalf("kept runtime warning: %+v %q", after, stderr.String())
			}
			// The final check runs in another process of the same update.
			fresh := *stage.recreation
			fresh.kept = false
			stage.recreation = &fresh
			if final, err := stage.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.Target}); err != nil || !final.Converged || len(final.Warnings) != 1 {
				t.Fatalf("final check of the same update: %+v %v", final, err)
			}
			// A later update plans the recreation and asks again.
			fresh.operation = "operation-b"
			if later, err := stage.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.Target}); err != nil || later.Converged || len(later.Consequences) != 2 {
				t.Fatalf("later update: %+v %v", later, err)
			}
		})
	}
}

// Live work is read only at the stop, so it never makes a plan stale.
func TestServiceRecreationPlanDoesNotBindLiveWork(t *testing.T) {
	_, _, _, stage, _ := serviceRecreationFixture(t)
	live := []audit.ServiceLiveWork{{Kind: "lease", ID: "slot-001", State: "held"}}
	reads := 0
	stage.recreation.liveWork = func(context.Context, *serviceSelection) []audit.ServiceLiveWork { reads++; return live }
	releases := releasetransition.ReleasePair{From: "previous-release", Target: "next-release"}
	observe := func() releasetransition.V2ActivationObservation {
		observed, err := stage.Observe(context.Background(), releases, releasetransition.ReleaseLinks{Active: releases.From})
		if err != nil {
			t.Fatal(err)
		}
		return observed
	}
	first := observe()
	live = []audit.ServiceLiveWork{{Kind: "ssh-connections", ID: "3", State: "established"}}
	if changed := observe(); changed.Actual != first.Actual || !slices.Equal(changed.Consequences, first.Consequences) {
		t.Fatalf("changed live work changed the plan: %+v", changed)
	}
	if reads != 0 {
		t.Fatal("the plan read live work", reads)
	}
}

// A failed question keeps the runtime, records nothing and fails the stage
// for a retry.
func TestServiceRecreationLiveWorkQuestionFailure(t *testing.T) {
	program, _, _, stage, calls := serviceRecreationFixture(t)
	stage.recreation.liveWork = func(context.Context, *serviceSelection) []audit.ServiceLiveWork {
		return []audit.ServiceLiveWork{serviceLiveWorkUnreadable}
	}
	stage.recreation.consent.prompt = errorPrompter{errors.New("injected terminal failure")}
	if err := stage.PreflightActivation(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := stage.Reconcile(context.Background(), releasetransition.ReleaseLinks{Active: "next-release"})
	if err == nil || !strings.Contains(err.Error(), "injected terminal failure") || slices.ContainsFunc(calls.calls, func(call []string) bool { return call[0] == "stop" || len(call) > 2 }) {
		t.Fatalf("question failure: %v %v", err, calls.calls)
	}
	if events := serviceEvents(t, program); len(events) != 0 || stage.recreation.kept {
		t.Fatalf("failed question recorded: %+v", events)
	}
}

type errorPrompter struct{ err error }

func (prompter errorPrompter) Confirm(context.Context, domain.ConfirmationRequest) (bool, error) {
	return false, prompter.err
}

// The handler's output is bounded and validated; anything else is unreadable
// live work, never idle.
func TestServiceLiveWorkHandlerOutput(t *testing.T) {
	valid := `{"schema_version":1,"items":[{"kind":"lease","id":"slot-002","state":"provisioning","yard":"client"},{"kind":"ssh-connections","id":"2","state":"established"}]}`
	items, err := parseServiceLiveWork([]byte(valid))
	if err != nil || len(items) != 2 || items[0].Yard != "client" || items[1].Yard != "" {
		t.Fatalf("valid live work: %+v %v", items, err)
	}
	if items, err := parseServiceLiveWork([]byte(`{"schema_version":1,"items":[]}`)); err != nil || len(items) != 0 {
		t.Fatalf("idle live work: %+v %v", items, err)
	}
	for _, invalid := range []string{
		``,
		`{"schema_version":2,"items":[]}`,
		`{"schema_version":1}`,
		`{"schema_version":1,"items":[],"extra":1}`,
		`{"schema_version":1,"items":[{"kind":"lease","id":"slot 1","state":"held"}]}`,
		`{"schema_version":1,"items":[{"kind":"Lease","id":"slot-1","state":"held"}]}`,
		`{"schema_version":1,"items":[{"kind":"lease","id":"slot-1","state":"held","yard":"../x"}]}`,
		`{"schema_version":1,"items":[{"kind":"lease","id":"slot-1","state":""}]}`,
		`{"schema_version":1,"items":[]} {}`,
		`{"schema_version":1,"items":[` + strings.Repeat(`{"kind":"lease","id":"slot-1","state":"held"},`, 64) + `{"kind":"lease","id":"slot-1","state":"held"}]}`,
	} {
		if _, err := parseServiceLiveWork([]byte(invalid)); err == nil {
			t.Fatalf("invalid live work accepted: %s", invalid)
		}
	}
	program, incus, selection, _, _ := serviceRecreationFixture(t)
	handler := filepath.Join(selection.definition.Root, "live-work.sh")
	selection.definition.InfrastructureService.LiveWorkHandler = "live-work.sh"
	for _, test := range []struct {
		script string
		want   []audit.ServiceLiveWork
	}{
		{"#!/bin/sh\n[ \"$1 $2 $3 $4\" = '--project " + selection.record.Project + " --instance " + selection.record.Instance + "' ] || exit 3\nprintf '%s' '" + valid + "'\n", items},
		{"#!/bin/sh\nexit 1\n", []audit.ServiceLiveWork{serviceLiveWorkUnreadable}},
		{"#!/bin/sh\nprintf 'not json'\n", []audit.ServiceLiveWork{serviceLiveWorkUnreadable}},
		{"#!/bin/sh\nhead -c 20000 /dev/zero\n", []audit.ServiceLiveWork{serviceLiveWorkUnreadable}},
	} {
		testkit.WriteFile(t, handler, []byte(test.script), 0o755)
		got := program.observeServiceLiveWork(context.Background(), selection)
		if len(got) != len(test.want) || len(got) > 0 && got[0] != test.want[0] {
			t.Fatalf("handler %q: %+v", test.script, got)
		}
	}
	// A stopped runtime has no live work to read.
	key := selection.record.Project + "/" + selection.record.Instance
	instance := incus.Instances[key]
	instance.Status = "Stopped"
	incus.Instances[key] = instance
	if got := program.observeServiceLiveWork(context.Background(), selection); len(got) != 0 {
		t.Fatalf("stopped runtime live work: %+v", got)
	}
	if err := os.Remove(handler); err != nil {
		t.Fatal(err)
	}
}

func TestDescribeLiveWorkBoundsItsList(t *testing.T) {
	items := make([]audit.ServiceLiveWork, 10)
	for index := range items {
		items[index] = audit.ServiceLiveWork{Kind: "lease", ID: "slot-00" + string(rune('0'+index)), State: "held"}
	}
	text := describeLiveWork("svc", "yard", items)
	if !strings.HasPrefix(text, "service svc in yard yard has 10 live items: lease slot-000 held; ") || !strings.HasSuffix(text, "lease slot-007 held; and 2 more") {
		t.Fatalf("bounded description: %q", text)
	}
}

// The engine reads the operator descriptor it was handed without owning it.
func TestMigrationLiveWorkConsentReadsTheOperatorDescriptor(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := writer.WriteString("y\n"); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	var stderr bytes.Buffer
	program := &CLI{env: map[string]string{}, options: Options{Stderr: &stderr}, callState: callState{migrationOperatorInput: int(reader.Fd())}}
	// A released controller reaches a non-interactive engine only with --yes.
	if interrupt, err := program.migrationLiveWorkConsent().interrupt(context.Background(), "live"); err != nil || !interrupt {
		t.Fatal("released non-interactive controller consent was not kept", interrupt, err)
	}
	program.env[serviceLiveWorkAssumeYes] = "0"
	// A pipe is not a terminal: the default no applies without reading.
	if interrupt, err := program.migrationLiveWorkConsent().interrupt(context.Background(), "live"); err != nil || interrupt {
		t.Fatal("non-terminal operator input interrupted live work", interrupt, err)
	}
	var buffer [8]byte
	if count, err := descriptorReader(int(reader.Fd())).Read(buffer[:]); err != nil || string(buffer[:count]) != "y\n" {
		t.Fatal("operator descriptor read", count, err)
	}
	if _, err := descriptorReader(int(reader.Fd())).Read(buffer[:]); !errors.Is(err, io.EOF) {
		t.Fatal("operator descriptor end", err)
	}
	program.env[serviceLiveWorkAssumeYes] = "1"
	if interrupt, err := program.migrationLiveWorkConsent().interrupt(context.Background(), "live"); err != nil || !interrupt {
		t.Fatal("--yes did not answer the live work question", interrupt, err)
	}
}

func TestDescribeLiveWorkFitsOnePlanFact(t *testing.T) {
	long := strings.Repeat("x", 64)
	items := make([]audit.ServiceLiveWork, 64)
	for index := range items {
		items[index] = audit.ServiceLiveWork{Kind: long, ID: long, State: long, Yard: "y" + strings.Repeat("z", 61)}
	}
	text := describeLiveWork(strings.Repeat("s", 63), strings.Repeat("y", 63), items)
	if len(text)+len("; a separate question, default no, decides whether to interrupt it") > 512 || !strings.Contains(text, "more") {
		t.Fatalf("unbounded description (%d): %q", len(text), text)
	}
}
