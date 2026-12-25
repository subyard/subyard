package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

type setAsideClock struct{ wallClock }

func (setAsideClock) Now() time.Time { return time.Date(2026, 12, 24, 23, 59, 0, 0, time.Local) }

// divergedSource has one local commit, one modified and one untracked file, and a newer upstream.
func divergedSource(t *testing.T) (fixture *cliFixture, handler *rpcHandler, checkout, publisher string) {
	fixture, handler, checkout, publisher = receiveSource(t)
	handler.cli.options.Clock = setAsideClock{}
	setAsideDiverge(t, checkout, publisher, "2400")
	return fixture, handler, checkout, publisher
}

func setAsideDiverge(t *testing.T, checkout, publisher, uid string) {
	t.Helper()
	receivePublish(t, publisher, "other change", map[string]string{"hosts/owner-a/config.env": "DEV_UID=" + uid + "\n", "notes/shared": uid})
	writeConfigCommandFile(t, filepath.Join(checkout, "shared/config.env"), "GIT_USER_NAME=Local"+uid+"\n")
	commitConfigSource(t, checkout, "local change")
	writeConfigCommandFile(t, filepath.Join(checkout, "hosts/owner-a/config.env"), "DEV_UID=9"+uid+"\n")
	writeConfigCommandFile(t, filepath.Join(checkout, "draft.txt"), "draft "+uid+"\n")
}

func setAsideRefs(t *testing.T, checkout string) string {
	t.Helper()
	return strings.TrimSpace(configSourceGitOutput(t, checkout, "for-each-ref", "--format=%(refname)", "refs/set-aside"))
}

func TestConfigPullSetAside(t *testing.T) {
	fixture, handler, checkout, publisher := divergedSource(t)
	remote := strings.TrimSpace(configSourceGitOutput(t, checkout, "remote", "get-url", "origin"))
	local, shared := receiveHead(t, checkout), receiveHead(t, publisher)
	remoteRefs := configSourceGitOutput(t, remote, "for-each-ref")
	plan, err := receivePlan(t, handler, "aside", "sync", "pull", "--set-aside")
	if err != nil {
		t.Fatal(err)
	}
	if setAsideRefs(t, checkout) != "" || receiveHead(t, checkout) != local {
		t.Fatal("planning changed the checkout")
	}
	const text = "set aside 1 local commit and 2 uncommitted files as set-aside/2026-12-24"
	steps := receiveSteps(plan, "config.sync.")
	if steps[0].ID != "config.sync.set-aside" || steps[0].Consequence != text+"; nothing is deleted or sent" ||
		steps[1].ID != "config.sync.checkout" || steps[1].Observed != local || steps[1].Desired != shared {
		t.Errorf("steps: %+v", steps)
	}
	if err := receiveExecute(handler, "aside", plan); err != nil {
		t.Fatal(err)
	}
	if head := receiveHead(t, checkout); head != shared || configSourceGitOutput(t, checkout, "status", "--porcelain") != "" ||
		strings.TrimSpace(configSourceGitOutput(t, checkout, "rev-parse", "--abbrev-ref", "main@{upstream}")) != "origin/main" {
		t.Errorf("checkout at %s", head)
	}
	const name = "refs/set-aside/2026-12-24"
	if setAsideRefs(t, checkout) != name || strings.TrimSpace(configSourceGitOutput(t, checkout, "rev-parse", name+"^")) != local ||
		configSourceGitOutput(t, checkout, "show", name+":draft.txt") != "draft 2400\n" ||
		configSourceGitOutput(t, checkout, "show", name+":hosts/owner-a/config.env") != "DEV_UID=92400\n" {
		t.Error("the name does not hold the local state")
	}
	if configSourceGitOutput(t, remote, "for-each-ref") != remoteRefs {
		t.Error("the remote changed")
	}
	if got := receiveSetting(t, fixture, "DEV_UID"); got != "2400" {
		t.Errorf("DEV_UID = %q", got)
	}

	// Nothing is left to set aside: a repetition is an ordinary, converged pull.
	plan, err = receivePlan(t, handler, "again", "sync", "pull", "--set-aside")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range receiveSteps(plan, "config.sync.") {
		if step.Decision != domain.StepSkip {
			t.Errorf("repetition: %+v", step)
		}
	}
	if err := receiveExecute(handler, "again", plan); err != nil || setAsideRefs(t, checkout) != name {
		t.Errorf("repetition: %v", err)
	}

	// The second one of a day is numbered; the CLI names both.
	setAsideDiverge(t, checkout, publisher, "2500")
	run := func(want int, arguments ...string) string {
		t.Helper()
		var output strings.Builder
		program := fixture.New(Options{Arguments: arguments, Clock: setAsideClock{}, Stdout: &output, Stderr: &output})
		if code := program.Run(context.Background()); code != want {
			t.Fatalf("%v: code=%d output=%s", arguments, code, &output)
		}
		return output.String()
	}
	if output := run(0, "config", "sync", "pull", "--set-aside", "--yes"); !strings.Contains(output, "config sync pull: "+text+"-2\n") {
		t.Errorf("output: %s", output)
	}
	if status := run(0, "config", "sync", "status"); !strings.Contains(status, "  set-aside: 2026-12-24, 2026-12-24-2\n") {
		t.Errorf("status: %s", status)
	}
}

func TestConfigCheckoutRefusalsOfferSetAside(t *testing.T) {
	for _, state := range []string{"dirty", "diverged"} {
		t.Run(state, func(t *testing.T) {
			_, handler, checkout, _ := divergedSource(t)
			if state == "diverged" {
				runConfigSyncGit(t, checkout, "stash", "-q", "--include-untracked")
			}
			for index, arguments := range [][]string{
				{"sync", "pull"}, {"sync", "push"},
				{"set", "GIT_USER_NAME", "Jane", "--scope", "shared", "--git", "--pull"},
			} {
				_, err := receivePlan(t, handler, fmt.Sprintf("refused-%d", index), arguments...)
				var fault *rpc.Error
				if !errors.As(err, &fault) {
					t.Fatalf("%v: %v", arguments, err)
				}
				data, _ := rpc.DecodeErrorData(fault)
				if len(data.Refusals) != 1 || data.Refusals[0].Source != rpc.RefusalSourceHost || data.Refusals[0].Code != "config-checkout-"+state {
					t.Fatalf("%v: %+v", arguments, data)
				}
				repair := data.Refusals[0].Repair
				if repair == nil || repair.Yard != "default" {
					t.Fatalf("%v: repair %+v", arguments, repair)
				}
				if _, fault := planRepair(handler, fmt.Sprintf("repair-%d", index), repair); fault != nil {
					t.Errorf("%v: repair: %v", arguments, fault)
				}
			}
		})
	}
}

func TestConfigPullSetAsideIsStale(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, checkout, publisher string){
		"moved upstream": func(t *testing.T, _, publisher string) {
			receivePublish(t, publisher, "newer", map[string]string{"hosts/owner-a/config.env": "DEV_UID=2500\n"})
		},
		"new file": func(t *testing.T, checkout, _ string) {
			writeConfigCommandFile(t, filepath.Join(checkout, "late.txt"), "late\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, handler, checkout, publisher := divergedSource(t)
			plan, err := receivePlan(t, handler, "aside", "sync", "pull", "--set-aside")
			if err != nil {
				t.Fatal(err)
			}
			change(t, checkout, publisher)
			local, status := receiveHead(t, checkout), configSourceGitOutput(t, checkout, "status", "--porcelain")
			var fault *rpc.Error
			if err := receiveExecute(handler, "aside", plan); !errors.As(err, &fault) || fault.Code != rpc.CodePlanStale {
				t.Fatalf("fault: %v", err)
			}
			if setAsideRefs(t, checkout) != "" || receiveHead(t, checkout) != local || configSourceGitOutput(t, checkout, "status", "--porcelain") != status {
				t.Error("a stale plan changed the checkout")
			}
		})
	}
}

func TestConfigPullSetAsideRefusals(t *testing.T) {
	git := func(arguments ...string) func(*testing.T, string, string) {
		return func(t *testing.T, checkout, _ string) { runConfigSyncGit(t, checkout, arguments...) }
	}
	merge := func(t *testing.T, checkout, _ string) {
		head := strings.TrimSpace(configSourceGitOutput(t, checkout, "rev-parse", "HEAD"))
		testkit.WriteFile(t, filepath.Join(checkout, ".git/MERGE_HEAD"), []byte(head+"\n"), 0o600)
	}
	embedded := func(t *testing.T, checkout, _ string) { runConfigSyncGit(t, checkout, "init", "-q", "tool") }
	ignored := func(path string) func(*testing.T, string, string) {
		return func(t *testing.T, checkout, _ string) {
			testkit.WriteFile(t, filepath.Join(checkout, ".git/info/exclude"), []byte("/notes\n*.local\n"), 0o600)
			writeConfigCommandFile(t, filepath.Join(checkout, path), "mine\n")
		}
	}
	type change = func(t *testing.T, checkout, publisher string)
	for _, test := range []struct {
		name    string
		changes []change
		want    []string
	}{
		{"detached and merge", []change{git("checkout", "-q", "--detach"), merge}, []string{"a Git merge is in progress", "detached HEAD"}},
		{"no upstream", []change{git("branch", "--unset-upstream")}, []string{"no upstream"}},
		{"embedded repository and ignored file", []change{embedded, ignored("notes/shared")}, []string{`"tool/" is a Git repository`, `ignored file "notes/shared"`}},
		{"ignored file where the shared version has a directory", []change{ignored("notes")}, []string{`ignored file "notes"`}},
		{"ignored file among the settings", []change{ignored("shared/x.local")}, []string{`ignored file "shared/x.local"`}},
		{"invalid shared version", []change{func(t *testing.T, _, publisher string) {
			receivePublish(t, publisher, "broken", map[string]string{"hosts/owner-a/config.env": "not an assignment\n"})
		}}, []string{"validate upstream candidate"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, handler, checkout, publisher := divergedSource(t)
			for _, change := range test.changes {
				change(t, checkout, publisher)
			}
			before := snapshotConfigCheckoutRaw(t, checkout)
			_, err := receivePlan(t, handler, "aside", "sync", "pull", "--set-aside")
			if err == nil || slices.ContainsFunc(test.want, func(want string) bool { return !strings.Contains(err.Error(), want) }) {
				t.Errorf("refusal: %v", err)
			}
			if !reflect.DeepEqual(before, snapshotConfigCheckoutRaw(t, checkout)) || setAsideRefs(t, checkout) != "" {
				t.Error("a refused set-aside changed the checkout")
			}
		})
	}
}

func TestConfigPullSetAsideKeepsStagedVersions(t *testing.T) {
	_, handler, checkout, publisher := divergedSource(t)
	const modified, removed, name = "hosts/owner-a/config.env", "added.txt", "refs/set-aside/2026-12-24"
	writeConfigCommandFile(t, filepath.Join(checkout, removed), "staged only\n")
	runConfigSyncGit(t, checkout, "add", modified, removed)
	writeConfigCommandFile(t, filepath.Join(checkout, modified), "DEV_UID=2998\n")
	if err := os.Remove(filepath.Join(checkout, removed)); err != nil {
		t.Fatal(err)
	}
	if status := configSourceGitOutput(t, checkout, "status", "--porcelain"); !strings.Contains(status, "AD "+removed) || !strings.Contains(status, "MM "+modified) {
		t.Fatalf("status: %s", status)
	}
	plan, err := receivePlan(t, handler, "aside", "sync", "pull", "--set-aside")
	if err != nil {
		t.Fatal(err)
	}
	if err := receiveExecute(handler, "aside", plan); err != nil {
		t.Fatal(err)
	}
	for object, want := range map[string]string{name + "^:" + modified: "DEV_UID=92400\n", name + "^:" + removed: "staged only\n",
		name + ":" + modified: "DEV_UID=2998\n", name + ":draft.txt": "draft 2400\n"} {
		if got := configSourceGitOutput(t, checkout, "show", object); got != want {
			t.Errorf("%s = %q, want %q", object, got, want)
		}
	}
	if receiveHead(t, checkout) != receiveHead(t, publisher) {
		t.Error("the checkout did not move")
	}
}

// Git calls the hook when the files are collected; an edit after that must stop the move.
func TestConfigPullSetAsideKeepsALateEdit(t *testing.T) {
	_, handler, checkout, publisher := divergedSource(t)
	plan, err := receivePlan(t, handler, "aside", "sync", "pull", "--set-aside")
	if err != nil {
		t.Fatal(err)
	}
	edited := filepath.Join(checkout, "hosts/owner-a/config.env")
	hook := filepath.Join(checkout, ".git/hooks/post-index-change")
	testkit.WriteFile(t, hook, []byte("#!/bin/sh\nprintf 'DEV_UID=2999\\n' >'"+edited+"'\n"), 0o700)
	local := receiveHead(t, checkout)
	if err := receiveExecute(handler, "aside", plan); err == nil || !strings.Contains(err.Error(), "also kept as set-aside/2026-12-24") {
		t.Fatalf("late edit: %v", err)
	}
	if content, _ := os.ReadFile(edited); string(content) != "DEV_UID=2999\n" || receiveHead(t, checkout) != local {
		t.Errorf("the checkout moved over a late edit: %q", content)
	}
	if got := configSourceGitOutput(t, checkout, "show", "refs/set-aside/2026-12-24:hosts/owner-a/config.env"); got != "DEV_UID=92400\n" {
		t.Errorf("stored content: %q", got)
	}
	// A repetition stores the newer edit too and finishes.
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if plan, err = receivePlan(t, handler, "again", "sync", "pull", "--set-aside"); err != nil {
		t.Fatal(err)
	}
	if err := receiveExecute(handler, "again", plan); err != nil {
		t.Fatal(err)
	}
	if receiveHead(t, checkout) != receiveHead(t, publisher) ||
		configSourceGitOutput(t, checkout, "show", "refs/set-aside/2026-12-24-2:hosts/owner-a/config.env") != "DEV_UID=2999\n" {
		t.Error("the repetition did not keep the late edit and move the checkout")
	}
}
