package profile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestServiceReadinessDiagnosticIsOptInAndClosed(t *testing.T) {
	const valid = "subyard-profile-readiness-v1 boot-dependency-unloaded\n"
	for _, test := range []struct {
		name, stderr, reason string
	}{
		{"valid", valid, "boot-dependency-unloaded"},
		{"missing", "", ""},
		{"arbitrary", "private-canary\n", ""},
		{"unknown", "subyard-profile-readiness-v1 private-canary\n", ""},
		{"duplicate", valid + valid, ""},
		{"extra", valid + "private-canary\n", ""},
		{"unterminated", strings.TrimSuffix(valid, "\n"), ""},
		{"whitespace", "subyard-profile-readiness-v1  boot-dependency-unloaded\n", ""},
		{"oversized", valid + strings.Repeat("x", 4096), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := testkit.TempDir(t)
			fixture(t, root, "sample", fmt.Sprintf("#!/bin/bash\nprintf '%%s' '%s' >&2\nexit 1\n", test.stderr), Definition{})
			for _, optIn := range []string{"", "1"} {
				env := map[string]string{"SUBYARD_ENGINE_CONTEXT": "1", "SUBYARD_ENGINE_CONTEXT_SCHEMA": "1", "SUBYARD_PROFILE_DIAGNOSTICS": optIn}
				var output bytes.Buffer
				err := RunServices(context.Background(), root, []string{"--check"}, env, &output, &output)
				var failure *ServiceCheckError
				want := ""
				if optIn == "1" {
					want = test.reason
				}
				message := "profile service check owner=sample native-exit=1"
				if want != "" {
					message += " reason=" + want
				}
				if !errors.As(err, &failure) || failure.Reason != want || err.Error() != message || ServiceCheckExit(err) != 1 || output.Len() != 0 {
					t.Fatalf("opt-in=%q: err=%v output=%q", optIn, err, output.String())
				}
			}
		})
	}
}

func TestServiceReadinessBufferRetainsBoundAcrossWrites(t *testing.T) {
	var buffer serviceReadinessBuffer
	for range 1000 {
		_, _ = buffer.Write([]byte("subyard-profile-readiness-v1 unit-inactive\n"))
	}
	if len(buffer) > 128 || buffer.reason() != "" {
		t.Fatal("readiness capture exceeded its bound or admitted duplicate output")
	}
}

func TestConvergedServiceAdvisoryIsOptInAndClosed(t *testing.T) {
	const valid = "subyard-profile-advisory-v1 storage-capacity\n"
	for _, test := range []struct{ name, stderr, want string }{
		{"valid", valid, "profile service advisory owner=sample code=storage-capacity\n"},
		{"unknown", "subyard-profile-advisory-v1 private-canary\n", ""},
		{"duplicate", valid + valid, ""},
		{"readiness", "subyard-profile-readiness-v1 unit-inactive\n", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := testkit.TempDir(t)
			fixture(t, root, "sample", fmt.Sprintf("#!/bin/bash\nprintf '%%s' '%s' >&2\n", test.stderr),
				Definition{Advisories: map[string]string{"storage-capacity": "inside the yard run cleanup --older-than 60d"}})
			for _, optIn := range []string{"", "1"} {
				env := map[string]string{"SUBYARD_ENGINE_CONTEXT": "1", "SUBYARD_ENGINE_CONTEXT_SCHEMA": "1", "SUBYARD_PROFILE_DIAGNOSTICS": optIn}
				var stdout, stderr bytes.Buffer
				want := ""
				if optIn == "1" {
					want = test.want
				}
				if err := RunServices(context.Background(), root, []string{"--check"}, env, &stdout, &stderr); err != nil || stdout.Len() != 0 || stderr.String() != want {
					t.Fatalf("opt-in=%q: err=%v stderr=%q", optIn, err, stderr.String())
				}
			}
		})
	}
	if ServiceAdvisory([]byte(valid)) != "storage-capacity" || ServiceAdvisory([]byte(valid+strings.Repeat("x", 200))) != "" {
		t.Fatal("advisory record parsing is not closed and bounded")
	}
}

func TestAdvisoryDeclarationsAreClosed(t *testing.T) {
	for _, declaration := range []string{
		`{"schema_version":1,"owner_service":"owner.sh","advisories":{"private-canary":"run cleanup"}}`,
		`{"schema_version":1,"owner_service":"owner.sh","advisories":{"storage-capacity":"run $(cleanup)"}}`,
		`{"schema_version":1,"advisories":{"storage-capacity":"run cleanup"}}`,
	} {
		if _, err := Decode("sample", []byte(declaration)); err == nil {
			t.Fatalf("accepted %s", declaration)
		}
	}
	// Every independent advisory refusal is reported, in stable order.
	_, err := Decode("sample", []byte(`{"schema_version":1,"advisories":{"private-canary":"run $(cleanup)"}}`))
	if err == nil || err.Error() != "profile advisories require an owner service; unknown profile advisory code; unsafe profile advisory remediation" {
		t.Fatalf("collected advisory refusals: %v", err)
	}
	metadata, err := Decode("sample", []byte(`{"schema_version":1,"owner_service":"owner.sh","advisories":{"storage-capacity":"run cleanup"}}`))
	if err != nil || metadata.definition().Advisories["storage-capacity"] != "run cleanup" {
		t.Fatalf("valid advisory declaration: %v", err)
	}
}

// Init refresh runs, in order, only selected owner services that declare it,
// each under its own bound. A failed or hanging owner is reported and never
// stops the next one.
func TestInitRefreshRunsDeclaredSelectedOwnersBestEffort(t *testing.T) {
	if _, err := Decode("sample", []byte(`{"schema_version":1,"init_refresh":true}`)); err == nil {
		t.Fatal("accepted init refresh without an owner service")
	}
	root := testkit.TempDir(t)
	log := filepath.Join(root, "refresh.log")
	owner := func(name, body string) string {
		return fmt.Sprintf("#!/bin/bash\nprintf '%%s %%s %%s\\n' %s \"$*\" \"$SUBYARD_PROFILE_SELECTED\" >>%q\n%s\n", name, log, body)
	}
	selected := []string{"default"}
	fixture(t, root, "a-hanging", owner("a-hanging", `[ -z "$HANG" ] || { sleep 600 & wait; }`), Definition{InitRefresh: true, DefaultYards: selected})
	fixture(t, root, "b-failing", owner("b-failing", "printf 'b-failing: warning: kept the clone\\n' >&2\nexit 3"), Definition{InitRefresh: true, DefaultYards: selected})
	fixture(t, root, "c-refreshing", owner("c-refreshing", ""), Definition{InitRefresh: true, DefaultYards: selected})
	fixture(t, root, "d-plain", owner("d-plain", ""), Definition{DefaultYards: selected})
	fixture(t, root, "e-unselected", owner("e-unselected", ""), Definition{InitRefresh: true})
	env := map[string]string{"SUBYARD_ENGINE_CONTEXT": "1", "SUBYARD_ENGINE_CONTEXT_SCHEMA": "1"}
	if err := RunServices(context.Background(), root, []string{"--init-refresh", "c-refreshing"}, env, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted a scoped init refresh")
	}
	readLog := func() string {
		t.Helper()
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(log); err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	want := "a-hanging --init-refresh 1\nb-failing --init-refresh 1\nc-refreshing --init-refresh 1\n"
	var stderr bytes.Buffer
	err := RunServices(context.Background(), root, []string{"--init-refresh"}, env, io.Discard, &stderr)
	if err == nil || err.Error() != "profile b-failing refresh: exit status 3" || stderr.String() != "b-failing: warning: kept the clone\n" || readLog() != want {
		t.Fatalf("init refresh: err=%v stderr=%q", err, stderr.String())
	}
	env["HANG"] = "1"
	started := time.Now()
	err = runInitRefresh(context.Background(), root, mustLoad(t, root), env, 3*time.Second, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "profile a-hanging refresh: stopped after 3s") || !strings.Contains(err.Error(), "profile b-failing refresh") || readLog() != want || time.Since(started) > time.Minute {
		t.Fatalf("hanging init refresh: err=%v elapsed=%s", err, time.Since(started))
	}
}

// Only a declaring owner is asked whether its apply needs root, and any answer
// but success stays an error that names the owner.
func TestCheckRootAsksOnlyDeclaringOwners(t *testing.T) {
	if _, err := Decode("sample", []byte(`{"schema_version":1,"owner_service_root":true}`)); err == nil {
		t.Fatal("accepted owner service root without an owner service")
	}
	root := testkit.TempDir(t)
	fixture(t, root, "a-plain", "#!/bin/bash\nexit 3\n", Definition{})
	hook := "#!/bin/bash\necho noise >&2\n[ \"$1\" = --check-root ] || exit 4\nexit %d\n"
	fixture(t, root, "b-root", fmt.Sprintf(hook, 0), Definition{OwnerServiceRoot: true})
	env := map[string]string{"SUBYARD_ENGINE_CONTEXT": "1", "SUBYARD_ENGINE_CONTEXT_SCHEMA": "1"}
	var output bytes.Buffer
	if err := RunServices(context.Background(), root, []string{"--check-root"}, env, &output, &output); err != nil || output.Len() != 0 {
		t.Fatalf("owners without root work: %v %q", err, output.String())
	}
	for _, code := range []int{1, 7} {
		fixture(t, root, "b-root", fmt.Sprintf(hook, code), Definition{OwnerServiceRoot: true})
		err := RunServices(context.Background(), root, []string{"--check-root"}, env, &output, &output)
		if err == nil || ServiceCheckExit(err) != code || !strings.Contains(err.Error(), "b-root") {
			t.Fatalf("exit %d: %v", code, err)
		}
	}
	// One owner is asked alone.
	fixture(t, root, "c-root", fmt.Sprintf(hook, 0), Definition{OwnerServiceRoot: true})
	if err := RunServices(context.Background(), root, []string{"--check-root", "c-root"}, env, &output, &output); err != nil {
		t.Fatal(err)
	}
}

func mustLoad(t *testing.T, root string) []Definition {
	t.Helper()
	definitions, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	return definitions
}

func TestResumeTriesEveryOwnerAndRemovalNamesRemovedOwners(t *testing.T) {
	root := testkit.TempDir(t)
	log := filepath.Join(root, "calls.log")
	owner := func(name, fail string) string {
		return fmt.Sprintf("#!/bin/bash\nprintf '%%s %%s\\n' %s \"$1\" >>%q\nprintf '%s output\\n'\n[ \"$1\" != %s ] || { printf '%s: refused\\n' >&2; exit 2; }\n", name, log, name, fail, name)
	}
	selected := []string{"default"}
	fixture(t, root, "a-first", owner("a-first", "--resume"), Definition{DefaultYards: selected})
	fixture(t, root, "b-second", owner("b-second", "--remove"), Definition{DefaultYards: selected})
	fixture(t, root, "c-third", owner("c-third", "--resume"), Definition{DefaultYards: selected})
	env := map[string]string{"SUBYARD_ENGINE_CONTEXT": "1", "SUBYARD_ENGINE_CONTEXT_SCHEMA": "1"}
	readLog := func() string {
		t.Helper()
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(log); err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	var stdout, stderr bytes.Buffer
	err := RunServices(context.Background(), root, []string{"--resume", "a-first b-second c-third"}, env, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "profile a-first owner service --resume failed") || !strings.Contains(err.Error(), "profile c-third owner service --resume failed") {
		t.Fatalf("resume refusals: %v", err)
	}
	if calls := readLog(); calls != "a-first --resume\nb-second --resume\nc-third --resume\n" {
		t.Fatalf("a refused resume stopped later owners: %q", calls)
	}

	stdout.Reset()
	stderr.Reset()
	err = RunServices(context.Background(), root, []string{"--remove"}, env, &stdout, &stderr)
	if err == nil || stdout.String() != "a-first\n" || !strings.Contains(stderr.String(), "a-first output\n") || readLog() != "a-first --remove\nb-second --remove\n" {
		t.Fatalf("removal report: err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	stdout.Reset()
	if err := RunServices(context.Background(), root, []string{"--remove", "a-first"}, env, &stdout, io.Discard); err != nil || stdout.String() != "a-first output\n" {
		t.Fatalf("scoped removal changed its output: err=%v stdout=%q", err, stdout.String())
	}
}

func TestRemovalTellsOwnersWhetherTheYardStays(t *testing.T) {
	root := testkit.TempDir(t)
	log := filepath.Join(root, "calls.log")
	owner := fmt.Sprintf("#!/bin/bash\nprintf '%%s %%s\\n' \"$1\" \"${%s-unset}\" >>%q\n", RemoveScopeEnvironment, log)
	fixture(t, root, "a-owner", owner, Definition{DefaultYards: []string{"default"}})
	// An inherited value never reaches an owner hook.
	env := map[string]string{"SUBYARD_ENGINE_CONTEXT": "1", "SUBYARD_ENGINE_CONTEXT_SCHEMA": "1", RemoveScopeEnvironment: "inherited"}
	for _, arguments := range [][]string{{"--check"}, {"--yes"}, {"--pause"}, {"--resume"}, {"--remove"}, {"--remove", "a-owner"}, {"--yes", "a-owner"}} {
		if err := RunServices(context.Background(), root, arguments, env, io.Discard, io.Discard); err != nil {
			t.Fatalf("%v: %v", arguments, err)
		}
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := "--check unset\n--yes unset\n--pause unset\n--resume unset\n--remove yard\n--remove profile\n--yes unset\n"
	if string(data) != want {
		t.Fatalf("owner hooks saw removal scopes %q, want %q", data, want)
	}
}
