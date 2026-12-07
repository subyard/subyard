package releaseruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/blang/semver/v4"
)

func TestDeclaredRollbackBoundaryRefusesBeforePreparation(t *testing.T) {
	for _, test := range []struct {
		name, through, component               string
		target, tamper, unsealed, format, long bool
		refused                                bool
	}{
		{name: "active release declares boundary", through: "0.30.0", refused: true},
		{name: "registry boundary still refuses", through: "0.30.0", component: "registry", refused: true},
		{name: "bounded outcome retains boundary diagnostic", through: "0.30.0", long: true, refused: true},
		{name: "older targets also refused", through: "0.30.1", refused: true},
		{name: "target beyond boundary", through: "0.27.0"},
		{name: "target declaration cannot forbid upgrade", through: "0.30.0", target: true},
		{name: "tampered active declaration", through: "0.30.0", tamper: true, refused: true},
		{name: "unsealed declaration", through: "0.30.0", unsealed: true, refused: true},
		{name: "independent format refusal", through: "0.30.0", format: true, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			options := preparedRollbackOptions{seed: func(active, target string) {
				root := active
				if test.target {
					root = target
				}
				declaration := releasetransition.RollbackDeclaration{SchemaVersion: 1,
					PredecessorRegistryDigest: releasetransition.Fingerprint(strings.Repeat("a", 64)),
					Migrations:                []json.RawMessage{}, ProfileFormats: []json.RawMessage{},
					Boundaries: []releasetransition.RollbackBoundary{{Component: "profile:sample-runtime", ThroughVersion: test.through,
						Reason: "sample state cannot be read by the previous release", Recovery: "keep the current release active and restore a saved sample database before manual downgrade"}}}
				if test.component != "" {
					declaration.Boundaries[0].Component = test.component
				}
				if test.long {
					declaration.Boundaries[0].Reason = strings.Repeat("sample state ", 32) + "is unreadable"
				}
				data, err := json.Marshal(declaration)
				if err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, filepath.Join(root, "config/release-rollback.json"), data, 0o600)
			}}
			if test.format {
				options.active = `,"format":2`
			}
			fixture := newPreparedRollbackFixture(t, options)
			root := filepath.Join(fixture.runtimeRoot, "releases", fixture.activeID)
			if test.tamper {
				testkit.WriteFile(t, filepath.Join(root, "config/release-rollback.json"), []byte("{}"), 0o600)
			}
			if test.unsealed {
				path := filepath.Join(root, "runtime-files.sha256")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var kept []string
				for _, line := range strings.Split(string(data), "\n") {
					if !strings.Contains(line, "./config/release-rollback.json") {
						kept = append(kept, line)
					}
				}
				testkit.WriteFile(t, path, []byte(strings.Join(kept, "\n")), 0o600)
			}
			_, err := fixture.prepare(t)
			if test.tamper || test.unsealed {
				if err == nil {
					t.Fatal("unverified declaration accepted")
				}
			} else if test.refused {
				outcome := outcomeOf(t, err)
				if outcome.Code != releasetransition.CodeRollbackIncompatible ||
					!strings.Contains(err.Error(), "declared rollback boundary") || !strings.Contains(err.Error(), "restore a saved sample database") ||
					!strings.Contains(outcome.Retry, "keep the current release active") {
					t.Fatalf("refusal lost boundary or next step: %#v, %v", outcome, err)
				}
				if test.long && !strings.Contains(outcome.Message, "declared release boundary") {
					t.Fatalf("bounded diagnostic lost boundary: %#v", outcome)
				}
				if test.format && !strings.Contains(err.Error(), "sample-runtime 1 instead of 2") {
					t.Fatalf("independent format finding lost: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			fixture.assertUnchanged(t)
			if len(fixture.applies) != 0 {
				t.Fatal("refusal mutated profile state")
			}
		})
	}
}

// shippedRollbackActive stands for a release that ships config/release-rollback.json.
const shippedRollbackActive = "0.35.0"

// The shipped agent declarations must not obstruct the existing profile
// preparation path to 0.32.0, the oldest release above the registry boundary.
func TestShippedAgentCleanupAllowsRollbackToV032(t *testing.T) {
	data, err := shippedAgentAndRegistryDeclaration()
	if err != nil {
		t.Fatal(err)
	}
	declaration, err := releasetransition.ParseRollbackDeclaration(data)
	if err != nil {
		t.Fatal(err)
	}
	var notices []releasetransition.RollbackBoundary
	for _, entry := range declaration.Boundaries {
		if entry.Component == "agents" {
			if !semver.MustParse("0.32.0").GT(semver.MustParse(entry.ThroughVersion)) {
				notices = append(notices, entry)
			}
		}
	}
	if len(notices) == 0 {
		t.Fatal("shipped agent cleanup declaration is missing")
	}
	for _, preparing := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary rollback", true: "profile preparation then rollback"}[preparing], func(t *testing.T) {
			options := preparedRollbackOptions{activeVersion: shippedRollbackActive, targetVersion: "0.32.0", seed: func(active, target string) {
				testkit.WriteFile(t, filepath.Join(active, "config/release-rollback.json"), data, 0o600)
			}}
			if preparing {
				options.active = preparedSample.active
			}
			fixture := newPreparedRollbackFixture(t, options)
			active, target := fixture.verified(t)
			identity := active.candidate.release
			active.candidate.release = "unversioned-source"
			message, _, cleanup, compareErr := declaredRollbackBoundary(active, target)
			if compareErr != nil || message != "" || len(cleanup) != len(notices) {
				t.Fatalf("agent notice refused an unversioned source: %s, %v", message, compareErr)
			}
			active.candidate.release = identity
			prepared, err := fixture.prepare(t)
			if err != nil {
				t.Fatal(err)
			}
			checkNotices := func(prepared Prepared) {
				t.Helper()
				if len(prepared.AgentCleanup) != len(notices) {
					t.Fatalf("missing cleanup notices: %#v", prepared.AgentCleanup)
				}
				rendered := strings.Join(prepared.Consequences, "\n")
				for _, note := range prepared.AgentCleanupConsequences() {
					if !strings.Contains(rendered, note) {
						t.Fatalf("plan lost cleanup: %s", rendered)
					}
				}
				for i, notice := range notices {
					if prepared.AgentCleanup[i].Recovery != notice.Recovery || !slices.Equal(prepared.AgentCleanup[i].Files, notice.Files) {
						t.Fatalf("cleanup changed: %#v", prepared.AgentCleanup)
					}
				}
			}
			checkNotices(prepared)
			if preparing {
				if prepared.Action != PrepareRollbackAction {
					t.Fatalf("no preparation offered: %s", prepared.Action)
				}
				if err := prepared.Execute(context.Background()); err != nil {
					t.Fatal(err)
				}
				prepared, err = fixture.prepare(t)
				if err != nil {
					t.Fatal(err)
				}
				checkNotices(prepared)
			}
			if prepared.Action != "update.rollback" {
				t.Fatalf("no rollback offered: %s", prepared.Action)
			}
			// This fixture's retained engine deliberately exits at converge. Dispatch,
			// rather than an agent refusal, proves admission reached that engine.
			_ = prepared.Execute(context.Background())
			if !strings.HasSuffix(fixture.engineLog(t), "converge\n") {
				t.Fatalf("rollback not dispatched: %s", fixture.engineLog(t))
			}
		})
	}
}

func TestProtectedRollbackRetainsAgentCleanup(t *testing.T) {
	data, err := shippedAgentAndRegistryDeclaration()
	if err != nil {
		t.Fatal(err)
	}
	for _, direction := range []releasetransition.Direction{releasetransition.DirectionActivatePrevious, releasetransition.DirectionActivateTarget} {
		for _, targetOwner := range []bool{false, true} {
			for _, switched := range []bool{false, true} {
				t.Run(string(direction)+"/target-owner="+fmt.Sprint(targetOwner)+"/"+map[bool]string{false: "before activation", true: "after activation"}[switched], func(t *testing.T) {
					fixture := newPreparedRollbackFixture(t, preparedRollbackOptions{activeVersion: shippedRollbackActive, targetVersion: "0.32.0", seed: func(active, _ string) {
						testkit.WriteFile(t, filepath.Join(active, "config/release-rollback.json"), data, 0o600)
					}})
					prepared, err := fixture.prepare(t)
					if err != nil {
						t.Fatal(err)
					}
					active, target := fixture.verified(t)
					request := prepared.Request
					request.Mode = releasetransition.ProcessInspect
					response, err := fixture.runtime.invokeVerifiedCandidateTransition(context.Background(), active, request, "")
					if err != nil {
						t.Fatal(err)
					}
					request.Direction = direction
					if switched {
						next := filepath.Join(fixture.runtimeRoot, "next-current")
						if err := os.Symlink("releases/"+fixture.targetID, next); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(next, filepath.Join(fixture.runtimeRoot, "current")); err != nil {
							t.Fatal(err)
						}
						response.Inspection.Outcome.Active = releasetransition.ReleaseID(fixture.targetID)
						previous := releasetransition.ReleaseID(fixture.activeID)
						response.Inspection.Outcome.Previous = &previous
					}
					owner := active
					if targetOwner {
						owner = target
					}
					resumed, err := fixture.runtime.prepareProtectedTransition(context.Background(), options{root: fixture.runtimeRoot}, &protectedTransitionInspection{
						journal: releasetransition.JournalRecord{Releases: releasetransition.ReleasePair{From: releasetransition.ReleaseID(fixture.activeID), Target: releasetransition.ReleaseID(fixture.targetID)}},
						owner:   verificationOf(owner), target: verificationOf(target), request: request, inspection: *response.Inspection,
						activationReconciliationOwned: true,
					})
					if err != nil {
						t.Fatal(err)
					}
					if len(resumed.AgentCleanup) == 0 || !slices.Equal(resumed.AgentCleanupConsequences(), prepared.AgentCleanupConsequences()) {
						t.Fatalf("resume lost cleanup: %#v", resumed.AgentCleanup)
					}
					for _, consequence := range prepared.AgentCleanupConsequences() {
						if !slices.Contains(resumed.Consequences, consequence) {
							t.Fatalf("resumed plan lost %s", consequence)
						}
					}
				})
			}
		}
	}
}

func TestRollbackBoundaryUsesVerifiedCandidateVersions(t *testing.T) {
	fixture := newPreparedRollbackFixture(t, preparedRollbackOptions{targetVersion: "0.30.0", seed: func(active, _ string) {
		declaration := releasetransition.RollbackDeclaration{SchemaVersion: 1, PredecessorRegistryDigest: releasetransition.Fingerprint(strings.Repeat("a", 64)),
			Migrations: []json.RawMessage{}, ProfileFormats: []json.RawMessage{}, Boundaries: []releasetransition.RollbackBoundary{{Component: "registry", ThroughVersion: "0.30.0", Reason: "unreadable state", Recovery: "restore a complete pre-upgrade backup into a clean installation"}}}
		data, err := json.Marshal(declaration)
		if err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(active, "config/release-rollback.json"), data, 0o600)
	}})
	active, target := fixture.verified(t)
	// IDs suggest an upgrade; the verified engine versions establish a downgrade.
	active.candidate.release, target.candidate.release = "0.9.0-owner", "0.10.0-target"
	message, _, _, err := declaredRollbackBoundary(active, target)
	if err == nil || !strings.Contains(message, "declared rollback boundary") {
		t.Fatalf("reported versions ignored: %s, %v", message, err)
	}
	target.version = "0.32.0"
	if message, _, _, err := declaredRollbackBoundary(active, target); err != nil || message != "" {
		t.Fatalf("upgrade refused: %s, %v", message, err)
	}
}

func TestBlockingBoundaryCannotBeBypassedByOlderVersionOrBootstrap(t *testing.T) {
	for _, bootstrap := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit version", true: "bootstrap"}[bootstrap], func(t *testing.T) {
			fixture := retainedVersionFixture
			if bootstrap {
				fixture = bootstrapDraftFixture
			}
			runtime, candidate, request, called, args := fixture(t)
			active := publishedCandidate{release: "release-a", root: filepath.Join(request.RuntimeRoot, "releases/release-a")}
			writeMigrationRollbackSource(t, candidate, request, []byte(sourceAdmissionRegistry))
			rewriteReleaseOwnerManifest(t, candidate)
			declaration := releasetransition.RollbackDeclaration{SchemaVersion: 1, PredecessorRegistryDigest: releasetransition.Fingerprint(strings.Repeat("a", 64)), Migrations: []json.RawMessage{}, ProfileFormats: []json.RawMessage{}, Boundaries: []releasetransition.RollbackBoundary{{Component: "registry", ThroughVersion: "0.30.0", Reason: "unreadable state", Recovery: "restore a complete pre-upgrade backup into a clean older installation"}}}
			data, err := json.Marshal(declaration)
			if err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(active.root, "config/release-rollback.json"), data, 0o600)
			if err := os.MkdirAll(filepath.Join(active.root, "bin"), 0o700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(active.root, "bin/yard-engine"), []byte("#!/bin/sh\n[ \"$1\" = --version ] || exit 64\nprintf 'yard-engine 0.31.0\\n'\n"), 0o700)
			rewriteReleaseOwnerManifest(t, active)
			newerRoot := filepath.Join(request.RuntimeRoot, "releases/0.31.0-active")
			if err := os.Rename(active.root, newerRoot); err != nil {
				t.Fatal(err)
			}
			next := filepath.Join(request.RuntimeRoot, "new-current")
			if err := os.Symlink("releases/0.31.0-active", next); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(next, filepath.Join(request.RuntimeRoot, "current")); err != nil {
				t.Fatal(err)
			}
			_, err = runtime.PrepareTransition(context.Background(), args, request.ConfigHome, request.Yard)
			if err == nil || !strings.Contains(err.Error(), "declared rollback boundary") || !strings.Contains(err.Error(), "complete pre-upgrade backup") {
				t.Fatalf("boundary bypassed: %v", err)
			}
			for _, path := range []string{called, filepath.Join(request.ConfigHome, "release-transition/v2/journal.json")} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("refusal changed %s: %v", path, err)
				}
			}
			if current, err := os.Readlink(filepath.Join(request.RuntimeRoot, "current")); err != nil || current != "releases/0.31.0-active" {
				t.Fatalf("current changed: %s %v", current, err)
			}
			previous, err := os.Readlink(filepath.Join(request.RuntimeRoot, "previous"))
			if bootstrap {
				if !os.IsNotExist(err) {
					t.Fatalf("previous created: %s %v", previous, err)
				}
			} else if err != nil || previous != "releases/"+string(request.Target) {
				t.Fatalf("previous changed: %s %v", previous, err)
			}
		})
	}
}

func agentCleanupFixture(t *testing.T) *preparedRollbackFixture {
	t.Helper()
	data, err := shippedAgentAndRegistryDeclaration()
	if err != nil {
		t.Fatal(err)
	}
	return newPreparedRollbackFixture(t, preparedRollbackOptions{activeVersion: shippedRollbackActive, targetVersion: "0.32.0", seed: func(active, _ string) {
		testkit.WriteFile(t, filepath.Join(active, "config/release-rollback.json"), data, 0o600)
	}})
}

func TestProtectedAgentCleanupUsesTheVerifiedSourceVersion(t *testing.T) {
	for _, sourceID := range []string{"legacy-source", "0.29.0-source"} {
		t.Run(sourceID, func(t *testing.T) {
			fixture := agentCleanupFixture(t)
			_, target := fixture.verified(t)
			source := publishedCandidate{release: releasetransition.ReleaseID(sourceID), root: filepath.Join(fixture.runtimeRoot, "releases", sourceID)}
			if err := os.Rename(filepath.Join(fixture.runtimeRoot, "releases", fixture.activeID), source.root); err != nil {
				t.Fatal(err)
			}
			active, err := fixture.runtime.verifyPublishedCandidate(context.Background(), source, fixture.runtimeRoot, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer active.Close()
			fresh, err := declaredRollbackChanges(active, target)
			if err != nil {
				t.Fatal(err)
			}
			cleanup, err := fixture.runtime.protectedAgentCleanup(context.Background(), fixture.runtimeRoot, source.release, verificationOf(target))
			if err != nil || len(cleanup) == 0 || !reflect.DeepEqual(cleanup, fresh) {
				t.Fatalf("resume differs from verified fresh source: fresh=%#v cleanup=%#v err=%v", fresh, cleanup, err)
			}
		})
	}
}

func TestProtectedRollbackContinuesWhenCleanupCannotBeRead(t *testing.T) {
	for _, failure := range []string{"missing source", "corrupt declaration", "broken engine"} {
		for _, switched := range []bool{false, true} {
			t.Run(fmt.Sprint(failure, "/activated=", switched), func(t *testing.T) {
				fixture := agentCleanupFixture(t)
				prepared, err := fixture.prepare(t)
				if err != nil {
					t.Fatal(err)
				}
				active, target := fixture.verified(t)
				request := prepared.Request
				request.Mode = releasetransition.ProcessInspect
				response, err := fixture.runtime.invokeVerifiedCandidateTransition(context.Background(), active, request, "")
				if err != nil {
					t.Fatal(err)
				}
				transaction := releasetransition.TransactionID("tx-0123456789abcdef")
				inspection := *response.Inspection
				inspection.Resume, inspection.Outcome.Transaction = &transaction, &transaction
				inspection.Plan = releasetransition.PlanToken("resume-v1-" + strings.Repeat("a", 64))
				inspection.Outcome.Status, inspection.Outcome.Code = releasetransition.StatusRecovering, releasetransition.CodeRecoveryPending
				if switched {
					next := filepath.Join(fixture.runtimeRoot, "next-current")
					if err := os.Symlink("releases/"+fixture.targetID, next); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(next, filepath.Join(fixture.runtimeRoot, "current")); err != nil {
						t.Fatal(err)
					}
					inspection.Outcome.Active = releasetransition.ReleaseID(fixture.targetID)
					previous := releasetransition.ReleaseID(fixture.activeID)
					inspection.Outcome.Previous = &previous
				}
				source := filepath.Join(fixture.runtimeRoot, "releases", fixture.activeID)
				switch failure {
				case "missing source":
					if err := os.Rename(source, filepath.Join(filepath.Dir(fixture.runtimeRoot), "unavailable-source")); err != nil {
						t.Fatal(err)
					}
				case "corrupt declaration":
					testkit.WriteFile(t, filepath.Join(source, "config/release-rollback.json"), []byte("{}"), 0o600)
				case "broken engine":
					testkit.WriteFile(t, filepath.Join(source, "bin/yard-engine"), []byte("#!/bin/sh\nexit 64\n"), 0o700)
					sealPrepRelease(t, source)
				}
				resumed, err := fixture.runtime.prepareProtectedTransition(context.Background(), options{root: fixture.runtimeRoot}, &protectedTransitionInspection{
					journal: releasetransition.JournalRecord{Releases: releasetransition.ReleasePair{From: releasetransition.ReleaseID(fixture.activeID), Target: releasetransition.ReleaseID(fixture.targetID)}},
					owner:   verificationOf(target), target: verificationOf(target), request: request, inspection: inspection, activationReconciliationOwned: true,
				})
				if err != nil {
					t.Fatalf("optional notices prevented recovery: %v", err)
				}
				warning := resumed.AgentCleanupWarning
				if resumed.Changed || len(resumed.AgentCleanup) != 0 || !strings.Contains(warning, "cleanup notices could not be read") || !strings.Contains(warning, fixture.activeID) || strings.ContainsAny(warning, "\r\n") || !slices.Contains(resumed.Consequences, warning) {
					t.Fatalf("resume lost warning or demanded fresh authorization: %#v", resumed)
				}
			})
		}
	}
}

// After a rollback from a newer release, that release is the retained
// previous one and the state it wrote stays. Its blocking boundaries, also of
// components this release does not know, refuse the older targets it names;
// its agent notices do not.
func TestRetainedNewerReleaseBoundariesRefuseOlderTargets(t *testing.T) {
	for _, test := range []struct {
		name, through string
		linked        bool
		tamper        bool
		newerTarget   bool
		want, retry   string
	}{
		{name: "older target refused", through: "0.31.0", linked: true, want: "core:yard-stores through 0.31.0 of retained release 0.32.0-newer", retry: "yard update --rollback"},
		{name: "target beyond the boundaries", through: "0.27.0", linked: true},
		{name: "older retained previous release", through: "0.31.0"},
		{name: "target is the retained release", through: "0.31.0", linked: true, newerTarget: true},
		{name: "unverified declaration", through: "0.31.0", linked: true, tamper: true, want: "cannot be verified", retry: "yard update --version 0.32.0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPreparedRollbackFixture(t, preparedRollbackOptions{})
			retainNewerRelease(t, fixture, test.through, test.linked, test.tamper)
			links, err := fixture.runtime.inspectRuntimeLinks(fixture.runtimeRoot)
			if err != nil {
				t.Fatal(err)
			}
			active, target := fixture.verified(t)
			if test.newerTarget {
				if target, err = fixture.runtime.verifyPublishedCandidateFiles(publishedCandidate{release: "0.32.0-newer", root: filepath.Join(fixture.runtimeRoot, "releases", "0.32.0-newer")}, fixture.runtimeRoot, nil, false); err != nil {
					t.Fatal(err)
				}
				defer target.Close()
			}
			message, retry, err := fixture.runtime.retainedRollbackBoundary(fixture.runtimeRoot, links, active, target)
			if test.want == "" {
				if message != "" || err != nil {
					t.Fatalf("refused: %s, %v", message, err)
				}
				return
			}
			if !strings.Contains(message, test.want) || err == nil || !strings.Contains(retry, test.retry) {
				t.Fatalf("message=%q retry=%q err=%v", message, retry, err)
			}
			if !test.tamper && (!strings.Contains(message, "future-store") || strings.Contains(message, "surviving files")) {
				t.Fatalf("message = %q", message)
			}
		})
	}
}

// retainNewerRelease installs a sealed newer release 0.32.0-newer whose
// declaration blocks targets through the given version, and makes it the
// previous release when linked.
func retainNewerRelease(t *testing.T, fixture *preparedRollbackFixture, through string, linked, tamper bool) {
	t.Helper()
	newer := filepath.Join(fixture.runtimeRoot, "releases", "0.32.0-newer")
	if err := os.CopyFS(newer, os.DirFS(filepath.Join(fixture.runtimeRoot, "releases", fixture.activeID))); err != nil {
		t.Fatal(err)
	}
	declaration := fmt.Sprintf(`{"schemaVersion":1,"predecessorRegistryDigest":%q,"migrations":[],"profileFormats":[],"futureField":true,"boundaries":[`+
		`{"component":"agents","throughVersion":"0.31.0","reason":"surviving files","recovery":"remove them","sourceDigest":%q,"files":["/etc/sample"]},`+
		`{"component":"core:yard-stores","throughVersion":%q,"reason":"stores are keyed by stable yard ID","recovery":"restore a complete backup"},`+
		`{"component":"future-store","throughVersion":%q,"reason":"a future store","recovery":"restore a complete backup"}]}`,
		strings.Repeat("a", 64), strings.Repeat("b", 64), through, through)
	testkit.WriteFile(t, filepath.Join(newer, "config/release-rollback.json"), []byte(declaration), 0o600)
	sealPrepRelease(t, newer)
	if tamper {
		testkit.WriteFile(t, filepath.Join(newer, "config/release-rollback.json"), []byte(`{"schemaVersion":1}`), 0o600)
	}
	if linked {
		previous := filepath.Join(fixture.runtimeRoot, "previous")
		if err := os.Remove(previous); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("releases/0.32.0-newer", previous); err != nil {
			t.Fatal(err)
		}
	}
}

// The retained release's boundaries reach the selection as a rollback
// boundary refusal, collected with the active release's own boundary, whose
// next step wins.
func TestRetainedBoundaryJoinsTheSelectionRefusals(t *testing.T) {
	for _, activeBoundary := range []bool{false, true} {
		t.Run(fmt.Sprintf("active boundary %t", activeBoundary), func(t *testing.T) {
			options := preparedRollbackOptions{}
			if activeBoundary {
				options.seed = func(active, _ string) {
					testkit.WriteFile(t, filepath.Join(active, "config/release-rollback.json"), []byte(fmt.Sprintf(`{"schemaVersion":1,"predecessorRegistryDigest":%q,"migrations":[],"profileFormats":[],`+
						`"boundaries":[{"component":"profile:sample-runtime","throughVersion":"0.30.0","reason":"sample state is unreadable","recovery":"restore a saved sample database"}]}`, strings.Repeat("a", 64))), 0o600)
				}
			}
			fixture := newPreparedRollbackFixture(t, options)
			retainNewerRelease(t, fixture, "0.30.0", true, false)
			links, err := fixture.runtime.inspectRuntimeLinks(fixture.runtimeRoot)
			if err != nil {
				t.Fatal(err)
			}
			_, target := fixture.verified(t)
			request := releasetransition.ProcessRequest{RuntimeRoot: fixture.runtimeRoot, ConfigHome: fixture.home, Yard: "default",
				Target: releasetransition.ReleaseID(fixture.targetID), Direction: releasetransition.DirectionActivatePrevious}
			selection, err := fixture.runtime.captureTransitionSelection(context.Background(), target, request, links, false)
			if err != nil {
				t.Fatal(err)
			}
			if !selection.rollbackBoundary || !strings.Contains(selection.refusal, "core:yard-stores through 0.30.0 of retained release 0.32.0-newer") ||
				activeBoundary != strings.Contains(selection.refusal, "restore a saved sample database") ||
				activeBoundary == strings.Contains(selection.retry, "yard update --rollback") {
				t.Fatalf("selection = refusal %q retry %q boundary %t", selection.refusal, selection.retry, selection.rollbackBoundary)
			}
		})
	}
}

// shippedAgentAndRegistryDeclaration is the shipped declaration without its
// core store boundaries, for the agent and registry rules older targets
// exercise; TestShippedYardStoresBoundaryRefusesTargetsThrough0350 covers them.
func shippedAgentAndRegistryDeclaration() ([]byte, error) {
	data, err := os.ReadFile("../../../config/release-rollback.json")
	if err != nil {
		return nil, err
	}
	var declaration map[string]any
	if err := json.Unmarshal(data, &declaration); err != nil {
		return nil, err
	}
	boundaries, _ := declaration["boundaries"].([]any)
	kept := []any{}
	for _, boundary := range boundaries {
		if component, _ := boundary.(map[string]any)["component"].(string); !strings.HasPrefix(component, "core:") {
			kept = append(kept, boundary)
		}
	}
	declaration["boundaries"] = kept
	return json.Marshal(declaration)
}

// The shipped store boundary refuses every target through 0.35.0, whose
// readers name yards only by name, and lets a later target through.
func TestShippedYardStoresBoundaryRefusesTargetsThrough0350(t *testing.T) {
	data, err := os.ReadFile("../../../config/release-rollback.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		target  string
		refused bool
	}{{target: "0.32.0", refused: true}, {target: "0.35.0", refused: true}, {target: "0.35.1"}} {
		t.Run(test.target, func(t *testing.T) {
			fixture := newPreparedRollbackFixture(t, preparedRollbackOptions{activeVersion: "0.36.1", targetVersion: test.target, seed: func(active, _ string) {
				testkit.WriteFile(t, filepath.Join(active, "config/release-rollback.json"), data, 0o600)
			}})
			active, target := fixture.verified(t)
			message, _, _, err := declaredRollbackBoundary(active, target)
			if refused := strings.Contains(message, "declared rollback boundary for core:yard-stores through 0.35.0"); refused != test.refused || test.refused != (err != nil) {
				t.Fatalf("rollback to %s: %s, %v", test.target, message, err)
			}
		})
	}
}

// The shipped registry boundary refuses every target through 0.31.0 by the
// target's verified version, even from an unversioned development build.
func TestShippedRegistryBoundaryRefusesTargetsThroughV031(t *testing.T) {
	data, err := shippedAgentAndRegistryDeclaration()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		target      string
		unversioned bool
		refused     bool
	}{
		{target: "0.30.0", refused: true},
		{target: "0.31.0", refused: true},
		{target: "0.31.0", unversioned: true, refused: true},
		{target: "0.32.0"},
		{target: "0.32.0", unversioned: true},
	} {
		t.Run(fmt.Sprintf("%s/unversioned=%t", test.target, test.unversioned), func(t *testing.T) {
			fixture := newPreparedRollbackFixture(t, preparedRollbackOptions{activeVersion: shippedRollbackActive, targetVersion: test.target, seed: func(active, _ string) {
				testkit.WriteFile(t, filepath.Join(active, "config/release-rollback.json"), data, 0o600)
			}})
			active, target := fixture.verified(t)
			if test.unversioned {
				active.version, active.candidate.release = "", "unversioned-source"
			}
			message, _, cleanup, err := declaredRollbackBoundary(active, target)
			if test.refused {
				if err == nil || !strings.Contains(message, "declared rollback boundary for registry through 0.31.0") {
					t.Fatalf("registry boundary did not refuse %s: %s, %v", test.target, message, err)
				}
				return
			}
			if err != nil || message != "" || len(cleanup) == 0 {
				t.Fatalf("rollback to %s refused or lost agent notices: %s, %v, %#v", test.target, message, err, cleanup)
			}
		})
	}
}
