package releasetransition

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
	"golang.org/x/sys/unix"
)

const (
	retentionOld     = "0.1.0-111111111111"
	retentionSource  = "0.2.0-222222222222"
	retentionTarget  = "0.3.0-333333333333"
	retentionStale   = "0.0.9-999999999999"
	retentionStaleB  = "0.0.8-888888888888"
	retentionNamedBy = "0.1.5-151515151515"
)

func publishReleaseFixtures(t *testing.T, root string, releases ...string) {
	t.Helper()
	for _, release := range releases {
		directory := filepath.Join(root, "releases", release)
		if err := os.MkdirAll(filepath.Join(directory, "bin"), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, filepath.Join(directory, "bin", "yard-engine"), []byte("engine"), 0o755)
		testkit.WriteFile(t, filepath.Join(directory, publishedReleaseManifestName), []byte("manifest\n"), 0o600)
	}
}

func releaseEntries(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "releases"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	return names
}

func sortedReleaseNames(values ...string) []string {
	values = slices.Clone(values)
	slices.Sort(values)
	return values
}

func TestRuntimeReleaseRetentionRetiresOnlyUnreferencedPublications(t *testing.T) {
	root := runtimeLinkFixture(t, retentionTarget, retentionSource)
	publishReleaseFixtures(t, root, retentionTarget, retentionSource, retentionOld, retentionStale, retentionNamedBy)
	// Entries without a clear installer publication stay untouched.
	publishReleaseFixtures(t, root, ".candidate.Ab12Cd", "release-a")
	releases := filepath.Join(root, "releases")
	if err := os.Mkdir(filepath.Join(releases, retentionStaleB), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(releases, "0.0.7-777777777777"), []byte("file"), 0o600)
	if err := os.Symlink(retentionStale, filepath.Join(releases, "0.0.6-666666666666")); err != nil {
		t.Fatal(err)
	}
	// A newer unlinked publication may be staged for a later update.
	publishReleaseFixtures(t, root, "0.4.0-444444444444")
	publishReleaseFixtures(t, root, "0.0.5-555555555555")
	if err := os.Chmod(filepath.Join(releases, "0.0.5-555555555555"), 0o770); err != nil {
		t.Fatal(err)
	}
	store, err := NewRuntimeLinkStore(root)
	if err != nil {
		t.Fatal(err)
	}
	var offered []string
	err = store.RetireReleases(
		ReleaseLinks{Active: retentionTarget, Previous: releaseIDPointer(retentionSource)},
		func(candidates []ReleaseID) (map[ReleaseID]bool, error) {
			for _, candidate := range candidates {
				offered = append(offered, string(candidate))
			}
			return map[ReleaseID]bool{retentionNamedBy: true}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(offered)
	if want := sortedReleaseNames(retentionOld, retentionStale, retentionNamedBy); !slices.Equal(offered, want) {
		t.Fatalf("offered candidates = %v, want %v", offered, want)
	}
	want := sortedReleaseNames(".candidate.Ab12Cd", "0.0.5-555555555555", "0.0.6-666666666666", "0.0.7-777777777777",
		retentionStaleB, retentionNamedBy, retentionSource, retentionTarget, "0.4.0-444444444444", "release-a")
	if got := releaseEntries(t, root); !slices.Equal(got, want) {
		t.Fatalf("releases after retention = %v, want %v", got, want)
	}
	links, err := store.Observe()
	if err != nil || links.Active != retentionTarget || links.Previous == nil || *links.Previous != retentionSource {
		t.Fatalf("links after retention = %#v, err=%v", links, err)
	}
}

func TestRuntimeReleaseRetentionResumesInterruptedRemoval(t *testing.T) {
	root := runtimeLinkFixture(t, retentionTarget, retentionSource)
	publishReleaseFixtures(t, root, retentionTarget, retentionSource, retentionStale)
	store, err := NewRuntimeLinkStore(root)
	if err != nil {
		t.Fatal(err)
	}
	links := ReleaseLinks{Active: retentionTarget, Previous: releaseIDPointer(retentionSource)}
	unreferenced := func([]ReleaseID) (map[ReleaseID]bool, error) { return nil, nil }
	interrupted := errors.New("interrupted after retirement rename")
	store.fault = func(point string) error {
		if point == "after-release-retirement-rename" {
			return interrupted
		}
		return nil
	}
	if err := store.RetireReleases(links, unreferenced); !errors.Is(err, interrupted) {
		t.Fatalf("interrupted retention error = %v", err)
	}
	retired := retiredReleasePrefix + retentionStale
	if got, want := releaseEntries(t, root), sortedReleaseNames(retired, retentionSource, retentionTarget); !slices.Equal(got, want) {
		t.Fatalf("releases after interruption = %v, want %v", got, want)
	}
	// A partially removed tree and a failing reference check still finish
	// the retirement; the newly published release stays without proof.
	if err := os.Remove(filepath.Join(root, "releases", retired, publishedReleaseManifestName)); err != nil {
		t.Fatal(err)
	}
	publishReleaseFixtures(t, root, retentionStaleB)
	store.fault = nil
	unavailable := errors.New("references unavailable")
	if err := store.RetireReleases(links, func([]ReleaseID) (map[ReleaseID]bool, error) { return nil, unavailable }); !errors.Is(err, unavailable) {
		t.Fatalf("retry with unavailable references error = %v", err)
	}
	if got, want := releaseEntries(t, root), sortedReleaseNames(retentionStaleB, retentionSource, retentionTarget); !slices.Equal(got, want) {
		t.Fatalf("releases after resumed removal = %v, want %v", got, want)
	}
	if err := store.RetireReleases(links, unreferenced); err != nil {
		t.Fatal(err)
	}
	if got, want := releaseEntries(t, root), sortedReleaseNames(retentionSource, retentionTarget); !slices.Equal(got, want) {
		t.Fatalf("releases after retry = %v, want %v", got, want)
	}
}

func TestRuntimeReleaseRetentionRefusesChangedLinks(t *testing.T) {
	root := runtimeLinkFixture(t, retentionTarget, retentionSource)
	publishReleaseFixtures(t, root, retentionTarget, retentionSource, retentionStale)
	store, err := NewRuntimeLinkStore(root)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	err = store.RetireReleases(ReleaseLinks{Active: retentionSource, Previous: releaseIDPointer(retentionTarget)},
		func([]ReleaseID) (map[ReleaseID]bool, error) {
			called = true
			return nil, nil
		})
	if !errors.Is(err, ErrProtectedStoreStale) || called {
		t.Fatalf("changed links error = %v, reference check called = %v", err, called)
	}
	if got, want := releaseEntries(t, root), sortedReleaseNames(retentionStale, retentionSource, retentionTarget); !slices.Equal(got, want) {
		t.Fatalf("releases after refusal = %v, want %v", got, want)
	}
}

func TestReleaseReferencesReadEveryProtectedRecord(t *testing.T) {
	configHome := testkit.TempDir(t)
	write := func(relative, body string) {
		t.Helper()
		path := filepath.Join(configHome, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte(body), 0o600)
	}
	write("release-transition/v2/journal.json", `{"releases":{"from":"`+retentionSource+`"}}`)
	write("release-transition/v2/transactions/tx-1/evidence/step.json", `{"previous":"`+retentionOld+`"}`)
	write("release-transition/recovery/v2/archive/tx-2.json", "")
	write("release-transition-replaced-journals/v1/tx-3.json", `{"target":"`+retentionNamedBy+`"}`)
	write("migrations/state.json", retentionStale)
	store, err := NewPOSIXV2Store(configHome)
	if err != nil {
		t.Fatal(err)
	}
	candidates := []ReleaseID{retentionSource, retentionOld, retentionNamedBy, retentionStale}
	referenced, err := store.ReleaseReferences(candidates)
	if err != nil {
		t.Fatal(err)
	}
	if len(referenced) != 3 || !referenced[retentionSource] || !referenced[retentionOld] || !referenced[retentionNamedBy] {
		t.Fatalf("referenced releases = %v", referenced)
	}

	for name, setup := range map[string]func(t *testing.T, directory string){
		"symlink": func(t *testing.T, directory string) {
			if err := os.Symlink("journal.json", filepath.Join(directory, "alias.json")); err != nil {
				t.Fatal(err)
			}
		},
		"oversized record": func(t *testing.T, directory string) {
			testkit.WriteFile(t, filepath.Join(directory, "large.json"), []byte(strings.Repeat("x", MaxProtectedRecordBytes+1)), 0o600)
		},
		"fifo": func(t *testing.T, directory string) {
			if err := unix.Mkfifo(filepath.Join(directory, "pipe"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			directory := filepath.Join(configHome, "release-transition", "v2", "unexpected")
			if err := os.Mkdir(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(directory) })
			setup(t, directory)
			if referenced, err := store.ReleaseReferences(candidates); err == nil {
				t.Fatalf("unexpected protected entry returned references %v", referenced)
			}
		})
	}
}

type probeReleaseRetention struct {
	store      *RuntimeLinkStore
	configHome string
	err        error
	calls      int
	lockHeld   bool
}

func (probe *probeReleaseRetention) RetireReleases(
	links ReleaseLinks,
	referenced func([]ReleaseID) (map[ReleaseID]bool, error),
) error {
	probe.calls++
	fd, err := unix.Open(filepath.Join(probe.configHome, "migrations", "update.lock"), unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err == nil {
		probe.lockHeld = errors.Is(unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB), unix.EWOULDBLOCK)
		_ = unix.Close(fd)
	}
	if probe.err != nil {
		return probe.err
	}
	return probe.store.RetireReleases(links, referenced)
}

func releaseRetentionTransitionFixture(t *testing.T, fault func(string) error) (*V2Transition, *probeReleaseRetention, string) {
	t.Helper()
	root := runtimeLinkFixture(t, retentionSource, retentionOld)
	publishReleaseFixtures(t, root, retentionSource, retentionOld, retentionTarget, retentionStale)
	links, err := NewRuntimeLinkStore(root)
	if err != nil {
		t.Fatal(err)
	}
	transition, configHome, _ := v2TransitionFixtureWithReleases(t, fault,
		ReleasePair{From: retentionSource, Previous: releaseIDPointer(retentionOld), Target: retentionTarget},
		ReleaseLinks{Active: retentionSource, Previous: releaseIDPointer(retentionOld)})
	transition.options.ObserveLinks = func(context.Context) (ReleaseLinks, error) { return links.Observe() }
	transition.options.ActivateLinks = func(_ context.Context, pair ReleasePair) (ReleaseLinks, error) {
		return links.Activate(pair)
	}
	probe := &probeReleaseRetention{store: links, configHome: configHome}
	transition.options.ReleaseRetention = probe
	return transition, probe, root
}

func convergeReleaseRetentionTarget(t *testing.T, transition *V2Transition) Outcome {
	t.Helper()
	inspection, err := transition.Inspect(context.Background(), Goal{Target: retentionTarget, Direction: DirectionActivateTarget})
	if err != nil {
		t.Fatal(err)
	}
	execution := Execution{Plan: inspection.Plan}
	if inspection.Resume == nil {
		execution.Authorization = v2TestAuthorization(inspection.Plan)
	}
	outcome, err := transition.Converge(context.Background(), execution)
	if err != nil {
		t.Fatal(err)
	}
	return outcome
}

func TestV2TransitionRetiresUnreferencedReleasesAfterReadiness(t *testing.T) {
	transition, probe, root := releaseRetentionTransitionFixture(t, nil)
	outcome := convergeReleaseRetentionTarget(t, transition)
	if outcome.Status != StatusReady || len(outcome.Warnings) != 0 || probe.calls != 1 || !probe.lockHeld {
		t.Fatalf("outcome = %#v, retention calls = %d, update lock held = %v", outcome, probe.calls, probe.lockHeld)
	}
	// The completed journal still names the former previous release.
	if got, want := releaseEntries(t, root), sortedReleaseNames(retentionOld, retentionSource, retentionTarget); !slices.Equal(got, want) {
		t.Fatalf("releases after update = %v, want %v", got, want)
	}
}

func TestV2TransitionKeepsReleasesUntilFailedUpdateIsReady(t *testing.T) {
	failing := true
	transition, probe, root := releaseRetentionTransitionFixture(t, func(point string) error {
		if failing && point == "after-settings-cas" {
			return errors.New("interrupted after settings mutation")
		}
		return nil
	})
	interrupted := convergeReleaseRetentionTarget(t, transition)
	all := sortedReleaseNames(retentionOld, retentionSource, retentionStale, retentionTarget)
	if interrupted.Status == StatusReady || probe.calls != 0 {
		t.Fatalf("interrupted outcome = %#v, retention calls = %d", interrupted, probe.calls)
	}
	if got := releaseEntries(t, root); !slices.Equal(got, all) {
		t.Fatalf("releases after failed update = %v, want %v", got, all)
	}
	failing = false
	resumed := convergeReleaseRetentionTarget(t, transition)
	if resumed.Status != StatusReady || len(resumed.Warnings) != 0 || probe.calls != 1 {
		t.Fatalf("resumed outcome = %#v, retention calls = %d", resumed, probe.calls)
	}
	if got, want := releaseEntries(t, root), sortedReleaseNames(retentionOld, retentionSource, retentionTarget); !slices.Equal(got, want) {
		t.Fatalf("releases after resumed update = %v, want %v", got, want)
	}
}

func TestV2TransitionReportsReleaseRetentionFailureAsReadyWarning(t *testing.T) {
	transition, probe, root := releaseRetentionTransitionFixture(t, nil)
	probe.err = errors.New("retention\nunavailable")
	outcome := convergeReleaseRetentionTarget(t, transition)
	if outcome.Status != StatusReady || !outcome.ReachedGoal ||
		!slices.Equal(outcome.Warnings, []string{"release retention is pending: retention unavailable; run yard update to retry"}) {
		t.Fatalf("outcome = %#v", outcome)
	}
	if got := releaseEntries(t, root); !slices.Contains(got, retentionStale) {
		t.Fatalf("releases after failed retention = %v", got)
	}
	// A repeated converged update retries retention.
	probe.err = nil
	repeated := convergeReleaseRetentionTarget(t, transition)
	if repeated.Status != StatusReady || len(repeated.Warnings) != 0 || probe.calls != 2 {
		t.Fatalf("repeated outcome = %#v, retention calls = %d", repeated, probe.calls)
	}
	if got := releaseEntries(t, root); slices.Contains(got, retentionStale) {
		t.Fatalf("releases after repeated update = %v", got)
	}
}
