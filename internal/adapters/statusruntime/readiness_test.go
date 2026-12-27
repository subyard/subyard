package statusruntime

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardstate"
)

// readinessResources loads synthetic demo resources; each maps its name to
// the handler body and whether it declares readiness. Every handler call
// appends "<name> <verb>" to $CALLS.
func readinessResources(t *testing.T, root string, handlers map[string]string, declared ...string) []resource.Definition {
	t.Helper()
	resources := filepath.Join(root, "config", "profiles", "demo", "resources")
	for name, body := range handlers {
		if err := os.MkdirAll(filepath.Join(resources, name), 0o700); err != nil {
			t.Fatal(err)
		}
		descriptor := "COMMAND=" + name + "\nHANDLER=resources/" + name + "/handler.sh\nTITLE=Service\n" +
			"ACTION=\"up up yard-change reversible\"\nACTION=\"sync sync bounded-write not-needed\"\nACTION=\"down down yard-change reversible\"\n"
		for _, readiness := range declared {
			if readiness == name {
				descriptor += "READINESS=v1\n"
			}
		}
		testkit.WriteFile(t, filepath.Join(resources, name+".res"), []byte(descriptor), 0o600)
		testkit.WriteFile(t, filepath.Join(resources, name, "handler.sh"), []byte(
			"#!/bin/sh\nprintf '%s %s\\n' "+name+" \"$*\" >> \"$CALLS\"\n"+body), 0o700)
	}
	registry, err := resource.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	return registry.Definitions()
}

func readCalls(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(strings.ReplaceAll(string(data), " ", "_"))
}

func TestResourceReadinessAddsDriftRowsWithRepair(t *testing.T) {
	root := testkit.TempDir(t)
	calls := filepath.Join(root, "calls")
	drift := `{"state":"drift","findings":[` +
		`{"id":"timer","reason":"Discovery timer is inactive","repair":"alpha up"},` +
		`{"id":"core","reason":"Core is stopped after an identity change","repair":"init"},` +
		`{"id":"registration","reason":"Registration is incomplete","repair":"alpha sync"}]}`
	definitions := readinessResources(t, root, map[string]string{
		"alpha": "case \"$1\" in is-up) exit 0 ;; readiness) printf '%s\\n' '" + drift + "' ;; esac\n",
		"beta":  "case \"$1\" in is-up) exit 1 ;; readiness) printf '%s\\n' '{\"state\":\"drift\",\"findings\":[{\"id\":\"route\",\"reason\":\"Route is unpublished\",\"repair\":\"beta up\"}]}' ;; esac\n",
		"gamma": "case \"$1\" in is-up) exit 0 ;; readiness) printf '%s\\n' '{\"state\":\"ready\"}' ;; esac\n",
		"delta": "[ \"$1\" = is-up ]\n",
	}, "alpha", "beta", "gamma")
	var records []yardstate.Record
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"PATH": "/usr/bin:/bin", "CALLS": calls}, Resources: definitions, Program: "yard -Y demo"}, Observe: func(record yardstate.Record) { records = append(records, record) }}
	got := runtime.resourceStatus(context.Background(), true)
	want := []domain.SharedResourceStatus{
		{Profile: "demo", Name: "alpha", State: "up", Hint: "yard -Y demo alpha down"},
		{Profile: "demo", Name: "core", State: "drift", Hint: "Core is stopped after an identity change; run: yard -Y demo init"},
		{Profile: "demo", Name: "registration", State: "drift", Hint: "Registration is incomplete; run: yard -Y demo alpha sync"},
		{Profile: "demo", Name: "timer", State: "drift", Hint: "Discovery timer is inactive; run: yard -Y demo alpha up"},
		{Profile: "demo", Name: "beta", State: "down", Hint: "yard -Y demo beta up"},
		{Profile: "demo", Name: "route", State: "drift", Hint: "Route is unpublished; run: yard -Y demo beta up"},
		{Profile: "demo", Name: "delta", State: "up", Hint: "yard -Y demo delta down"},
		{Profile: "demo", Name: "gamma", State: "up", Hint: "yard -Y demo gamma down"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readiness rows:\n got %+v\nwant %+v", got, want)
	}
	// The rows render the records one probe observed, with bare repairs.
	if want := []yardstate.Record{
		{Source: "resource/demo.alpha", State: "drift", Findings: []yardstate.Finding{
			{ID: "core", Reason: "Core is stopped after an identity change", Repair: "init"},
			{ID: "registration", Reason: "Registration is incomplete", Repair: "alpha sync"},
			{ID: "timer", Reason: "Discovery timer is inactive", Repair: "alpha up"}}},
		{Source: "resource/demo.beta", State: "drift", Findings: []yardstate.Finding{{ID: "route", Reason: "Route is unpublished", Repair: "beta up"}}},
		{Source: "resource/demo.gamma", State: "ready"},
	}; !reflect.DeepEqual(records, want) {
		t.Fatalf("records:\n got %+v\nwant %+v", records, want)
	}
	// An undeclared resource is never asked; no probe gets operator mode.
	if calls := readCalls(t, calls); !reflect.DeepEqual(calls, []string{
		"alpha_is-up", "alpha_readiness", "beta_is-up", "beta_readiness", "delta_is-up", "gamma_is-up", "gamma_readiness",
	}) {
		t.Fatalf("probe calls: %v", calls)
	}
	// Current records render the same rows without a readiness probe.
	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	runtime.Recorded = func(source string) (yardstate.Record, bool) {
		index := slices.IndexFunc(records, func(record yardstate.Record) bool { return record.Source == source })
		return records[max(index, 0)], index >= 0
	}
	if again := runtime.resourceStatus(context.Background(), true); !reflect.DeepEqual(again, want) ||
		!reflect.DeepEqual(readCalls(t, calls), []string{"alpha_is-up", "beta_is-up", "delta_is-up", "gamma_is-up"}) {
		t.Fatalf("recorded rows %+v after calls %v", again, readCalls(t, calls))
	}
}

// A resource that is not installed adds no row, and its record says so.
func TestAbsentResourceHasNoReadinessRow(t *testing.T) {
	root := testkit.TempDir(t)
	definitions := readinessResources(t, root, map[string]string{
		"alpha": "[ \"$1\" = is-up ] && exit 1\nprintf '{\"state\":\"absent\"}\\n'\n",
	}, "alpha")
	var records []yardstate.Record
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"PATH": "/usr/bin:/bin", "CALLS": filepath.Join(root, "calls")}, Resources: definitions}, Observe: func(record yardstate.Record) { records = append(records, record) }}
	if got := runtime.resourceStatus(context.Background(), true); len(got) != 1 || got[0].State != "down" ||
		!reflect.DeepEqual(records, []yardstate.Record{{Source: "resource/demo.alpha", State: yardstate.StateAbsent}}) {
		t.Fatalf("rows %+v, records %+v", got, records)
	}
}

func TestResourceReadinessFailureIsUnknown(t *testing.T) {
	for name, test := range map[string]struct{ body, reason, native string }{
		"missing verb": {"[ \"$1\" = is-up ] || exit 2\n", "native-failure", "2"},
		"failure":      {"[ \"$1\" = is-up ] || { printf '{\"state\":\"ready\"}\\n'; exit 1; }\n", "native-failure", "1"},
		"oversized":    {"[ \"$1\" = is-up ] || head -c 5000 /dev/zero | tr '\\0' ' '\n", "unavailable", "none"},
	} {
		t.Run(name, func(t *testing.T) {
			root := testkit.TempDir(t)
			definitions := readinessResources(t, root, map[string]string{"alpha": test.body}, "alpha")
			got := (Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"PATH": "/usr/bin:/bin", "CALLS": filepath.Join(root, "calls")}, Resources: definitions}}).resourceStatus(context.Background(), true)
			if len(got) != 2 || got[0].State != "up" || got[1].Profile != "demo" || got[1].Name != "alpha-readiness" || got[1].State != "?" ||
				!strings.HasPrefix(got[1].Hint, "profile check reason="+test.reason+" native_exit="+test.native+" ") || strings.HasSuffix(got[1].Hint, ")") {
				t.Fatalf("failed readiness was not unknown: %+v", got)
			}
		})
	}
}

func TestResourceReadinessSkipsStoppedYardAndUnansweredIsUp(t *testing.T) {
	root := testkit.TempDir(t)
	calls := filepath.Join(root, "calls")
	definitions := readinessResources(t, root, map[string]string{
		"alpha": "[ \"$1\" = is-up ] && exec sleep 30\nprintf '{\"state\":\"ready\"}\\n'\n",
	}, "alpha")
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"PATH": "/usr/bin:/bin", "CALLS": calls}, Resources: definitions}, ProbeTimeout: time.Minute}
	if got := runtime.resourceStatus(context.Background(), false); len(got) != 1 || got[0].State != "?" {
		t.Fatalf("stopped yard: %+v", got)
	}
	if got := readCalls(t, calls); got != nil {
		t.Fatalf("stopped yard was probed: %v", got)
	}
	// The probe runs out of time only after it recorded its call.
	ctx := testkit.ContextExpiringWhen(t, func() bool { return len(readCalls(t, calls)) > 0 })
	if got := runtime.resourceStatus(ctx, true); len(got) != 1 || got[0].State != "?" || got[0].Hint != "" {
		t.Fatalf("unanswered is-up: %+v", got)
	}
	if got := readCalls(t, calls); !reflect.DeepEqual(got, []string{"alpha_is-up"}) {
		t.Fatalf("readiness ran after an unanswered is-up: %v", got)
	}
}

func TestResourceReadinessSharesBudgetAndKillsDescendants(t *testing.T) {
	root := testkit.TempDir(t)
	calls, pidFile := filepath.Join(root, "calls"), filepath.Join(root, "child")
	definitions := readinessResources(t, root, map[string]string{
		"alpha": "sleep 30 &\nprintf '%s\\n' \"$!\" > \"$CHILD_PID\"\nwait\n",
		"beta":  "printf '{\"state\":\"ready\"}\\n'\n",
	}, "alpha", "beta")
	runtime := Runtime{StatusContract: resource.StatusContract{Environment: map[string]string{"PATH": "/usr/bin:/bin", "CALLS": calls, "CHILD_PID": pidFile}}}
	// One phase context serves every resource: a hung probe spends the
	// budget and the next resource is not run.
	phase := testkit.ContextExpiringWhen(t, func() bool {
		data, _ := os.ReadFile(pidFile)
		return strings.HasSuffix(string(data), "\n")
	})
	started := time.Now()
	first := runtime.resourceReadiness(phase, definitions[0])
	second := runtime.resourceReadiness(phase, definitions[1])
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("readiness outlived its budget: %s", elapsed)
	}
	for name, rows := range map[string][]domain.SharedResourceStatus{"alpha-readiness": first, "beta-readiness": second} {
		if len(rows) != 1 || rows[0].Name != name || rows[0].State != "?" || !strings.HasPrefix(rows[0].Hint, "profile check reason=deadline ") {
			t.Fatalf("budget expiry: %+v", rows)
		}
	}
	if got := readCalls(t, calls); !reflect.DeepEqual(got, []string{"alpha_readiness"}) {
		t.Fatalf("expired budget still ran a probe: %v", got)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("child pid: %q", data)
	}
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		if err != nil {
			return
		}
		if last := strings.LastIndexByte(string(stat), ')'); last >= 0 && strings.HasPrefix(string(stat)[last+1:], " Z") {
			return
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatal("readiness descendant survived its budget")
}

type failingSecurity []string

func (failures failingSecurity) CheckSecurity(context.Context, bool, bool) (string, error) {
	return "FAIL", nil
}

func (failures failingSecurity) CheckSecurityFailures(context.Context, bool, bool) (string, []string, error) {
	return "FAIL", failures, nil
}

// Each security failure is a finding, within the record's limit.
func TestSecurityRecordListsEachFailure(t *testing.T) {
	failures := []string{"HOST_MOUNTS /etc is writable", "control\x01character"}
	for len(failures) < 20 {
		failures = append(failures, "failure "+strconv.Itoa(len(failures)))
	}
	var records []yardstate.Record
	runtime := Runtime{StatusContract: resource.StatusContract{Security: failingSecurity(failures)}, Observe: func(record yardstate.Record) { records = append(records, record) }}
	if runtime.security(context.Background()) != "FAIL" || len(records) != 1 {
		t.Fatalf("records %+v", records)
	}
	findings := records[0].Findings
	if len(findings) != yardstate.FindingLimit || findings[0] != (yardstate.Finding{ID: securityFindingID(failures[0]), Reason: failures[0], Repair: "security"}) ||
		findings[1].Reason != "A security check fails" || findings[15] != (yardstate.Finding{ID: "failure-more", Reason: "5 more security failures", Repair: "security"}) ||
		(yardstate.Snapshot{Schema: yardstate.Schema, ObservedAt: time.Now(), Records: records}).Validate() != nil {
		t.Fatalf("findings %+v", findings)
	}
	// Figures do not change an ID; another failure does.
	if securityFindingID("2 rules drift") != securityFindingID("3 rules drift") || securityFindingID("a") == securityFindingID("b") ||
		findings[2].ID == findings[3].ID {
		t.Fatal("security finding IDs are not stable per failure")
	}
}

// A cause too long beside its next step is recorded without the next step.
func TestSecurityReasonKeepsALongCause(t *testing.T) {
	cause := "network policy: yard gamma could not be checked: " + strings.Repeat("c", 180)
	for message, want := range map[string]string{
		cause + " (next: correct the named source)": cause,
		"short cause (next: repair it)":             "short cause (next: repair it)",
	} {
		if findings := securityFindings([]string{message}); findings[0].Reason != want || findings[0].ID != securityFindingID(message) {
			t.Errorf("finding = %+v, want %q", findings[0], want)
		}
	}
}
