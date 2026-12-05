package releaseruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// The shipped table and the engine's own source policy describe one chain.
func TestShippedUpdatePathTableMatchesSourcePolicy(t *testing.T) {
	payload := mustReadFile(t, filepath.Join("..", "..", "..", "config", "release-update-path.json"))
	table, err := releasetransition.ParseUpdatePathTable(payload)
	if err != nil {
		t.Fatal(err)
	}
	var boundaries []updateBoundary
	for _, boundary := range table.Boundaries {
		boundaries = append(boundaries, updateBoundary{boundary.Anchor, boundary.Hop})
	}
	if table.MinimumSourceVersion != MinimumSourceVersion || !slices.Equal(boundaries, updateBoundaries()) {
		t.Fatalf("config/release-update-path.json = %+v; source policy minimum %s, boundaries %+v", table, MinimumSourceVersion, updateBoundaries())
	}
}

const walkTable = `{"schemaVersion":1,"minimumSourceVersion":"0.11.0","boundaries":[{"anchor":"0.28.0","hop":"0.28.1"},{"anchor":"0.40.0","hop":"0.40.1"}]}`

// updatePathFixture stages target 0.45.0, whose table routes the active
// v0.29.0 through hop v0.40.1, as two unpublished verified releases.
func updatePathFixture(t *testing.T, table string, stageHop bool) (*Runtime, releasetransition.ProcessRequest, []string, string) {
	t.Helper()
	runtime, target, request, _, args := retainedFixtureAtVersion(t, "0.45.0")
	if err := os.Remove(filepath.Join(request.RuntimeRoot, "previous")); err != nil {
		t.Fatal(err)
	}
	setActiveVersion(t, request, "0.29.0")
	if table != "" {
		testkit.WriteFile(t, filepath.Join(target.root, "config", "release-update-path.json"), []byte(table), 0o600)
		rewriteReleaseOwnerManifest(t, target)
	}
	root := filepath.Dir(request.RuntimeRoot)
	templates := filepath.Join(root, "templates")
	if err := os.Mkdir(templates, 0o700); err != nil {
		t.Fatal(err)
	}
	targetTemplate := filepath.Join(templates, "target")
	if err := os.Rename(target.root, targetTemplate); err != nil {
		t.Fatal(err)
	}
	cache := runtime.config.Inputs.values["YARD_RELEASE_CACHE"]
	installer := fmt.Sprintf("#!/bin/sh\n# --publish-only\nset -eu\nmkdir -p \"$2/releases\"\ncase \"$5\" in\n*/0.40.1/*) cp -a %q \"$2/releases/$(cat %q)\"; printf 'releases/%%s\\n' \"$(cat %q)\" ;;\n*) cp -a %q \"$2/releases/%s\"; printf '%%s\\n' releases/%s ;;\nesac\n",
		filepath.Join(templates, "hop"), filepath.Join(templates, "hop-id"), filepath.Join(templates, "hop-id"),
		targetTemplate, target.release, target.release)
	testkit.WriteFile(t, runtime.config.Installer, []byte(installer), 0o700)
	if !stageHop {
		return runtime, request, args, cache
	}
	name := fmt.Sprintf("subyard-0.40.1-linux-%s.tar.gz", goruntime.GOARCH)
	if err := os.MkdirAll(filepath.Join(cache, "0.40.1"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", ".sha256", ".manifest.json", ".provenance.json"} {
		testkit.WriteFile(t, filepath.Join(cache, "0.40.1", name+suffix), []byte("hop release fixture"), 0o600)
	}
	identity, _, err := releaseBundleIdentity("0.40.1", filepath.Join(cache, "0.40.1", name))
	if err != nil {
		t.Fatal(err)
	}
	hop := publishedCandidate{release: releasetransition.ReleaseID(filepath.Base(identity)), root: filepath.Join(templates, "hop")}
	if err := os.CopyFS(hop.root, os.DirFS(targetTemplate)); err != nil {
		t.Fatal(err)
	}
	engine := filepath.Join(hop.root, "bin", "yard-engine")
	payload := strings.NewReplacer(string(target.release), string(hop.release), "0.45.0", "0.40.1").Replace(string(mustReadFile(t, engine)))
	testkit.WriteFile(t, engine, []byte(payload), 0o700)
	rewriteReleaseOwnerManifest(t, hop)
	testkit.WriteFile(t, filepath.Join(templates, "hop-id"), []byte(hop.release), 0o600)
	return runtime, request, args, cache
}

func setActiveVersion(t *testing.T, request releasetransition.ProcessRequest, version string) {
	t.Helper()
	active := publishedCandidate{release: "release-a", root: filepath.Join(request.RuntimeRoot, "releases", "release-a")}
	engine := filepath.Join(active.root, "bin", "yard-engine")
	payload := mustReadFile(t, engine)
	start := bytes.Index(payload, []byte("yard-engine "))
	end := start + bytes.IndexAny(payload[start:], "\\\n")
	if start < 0 || end <= start {
		t.Fatalf("active engine has no version line")
	}
	payload = slices.Concat(payload[:start], []byte("yard-engine "+version), payload[end:])
	testkit.WriteFile(t, engine, payload, 0o700)
	rewriteReleaseOwnerManifest(t, active)
}

func TestUpdatePathPreparesTheFirstHopOfTheTargetsTable(t *testing.T) {
	runtime, request, args, _ := updatePathFixture(t, walkTable, true)
	runtime.config.Inputs.values[UpdatePathInput] = "0.20.0,0.29.0,0.45.0"
	prepared, err := runtime.PrepareTransition(context.Background(), args, request.ConfigHome, request.Yard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prepared.Close() })
	want := []string{"0.29.0", "0.40.1", "0.45.0"}
	if prepared.Action != "update.activate" || prepared.TargetVersion != "0.40.1" || !slices.Equal(prepared.UpdatePath, want) {
		t.Fatalf("prepared %s to %s with path %q, want the first hop of %q", prepared.Action, prepared.TargetVersion, prepared.UpdatePath, want)
	}
	notices := []string{
		"update path v0.29.0 -> v0.40.1 -> v0.45.0, 2 steps: this update activates v0.40.1; once it is ready, the yard update of v0.40.1 continues to v0.45.0",
		"rollback to v0.20.0 will no longer be available",
	}
	if !slices.Equal(prepared.UpdatePathNotices, notices) || !slices.Equal(prepared.Consequences[len(prepared.Consequences)-2:], notices) {
		t.Fatalf("notices = %q, consequences = %q", prepared.UpdatePathNotices, prepared.Consequences)
	}
	entries, err := os.ReadDir(filepath.Join(request.RuntimeRoot, "releases"))
	if err != nil || slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return strings.HasPrefix(entry.Name(), "0.") }) {
		t.Fatalf("planning published a release: %v, %v", entries, err)
	}
}

func TestUpdatePathCheckReportsTheWholePath(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		runtime, request, args, _ := updatePathFixture(t, walkTable, true)
		args = append(args, "--check")
		if jsonOutput {
			args = append(args, "--json")
		}
		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		runtime.config.Stdout, runtime.config.Stderr = stdout, stderr
		prepared, err := runtime.PrepareTransition(context.Background(), args, request.ConfigHome, request.Yard)
		if err != nil {
			t.Fatal(err)
		}
		if err := prepared.Execute(context.Background()); err != nil {
			t.Fatal(err)
		}
		if prepared.Close != nil {
			_ = prepared.Close()
		}
		line := "Update path: v0.29.0 -> v0.40.1 -> v0.45.0, 2 steps\n"
		if jsonOutput == strings.Contains(stderr.String(), line) {
			t.Fatalf("json=%t stderr:\n%s", jsonOutput, stderr)
		}
		// Standard output is exactly one JSON document in both modes.
		var report struct {
			UpdatePath []string `json:"updatePath"`
		}
		decoder := json.NewDecoder(stdout)
		if err := decoder.Decode(&report); err != nil || decoder.More() ||
			!slices.Equal(report.UpdatePath, []string{"0.29.0", "0.40.1", "0.45.0"}) {
			t.Fatalf("json=%t report path %q, %v:\n%s", jsonOutput, report.UpdatePath, err, stdout)
		}
	}
}

func TestOfflineUpdatePathRefusesEveryMissingHop(t *testing.T) {
	runtime, request, args, cache := updatePathFixture(t, walkTable, false)
	_, err := runtime.PrepareTransition(context.Background(), append(args, "--check"), request.ConfigHome, request.Yard)
	if err == nil || !strings.Contains(err.Error(), "offline update path v0.29.0 -> v0.40.1 -> v0.45.0, 2 steps needs release v0.40.1; missing "+filepath.Join(cache, "0.40.1")) {
		t.Fatalf("missing hop bundle: %v", err)
	}

	path := []string{"0.29.0", "0.40.1", "0.41.0", "0.45.0"}
	name := fmt.Sprintf("subyard-0.41.0-linux-%s.tar.gz", goruntime.GOARCH)
	if err := os.MkdirAll(filepath.Join(cache, "0.41.0"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(cache, "0.41.0", name), []byte("partial"), 0o600)
	// A resumed hop is already published.
	if err := offlineUpdatePathRefusals(cache, path, "0.40.1"); err == nil || strings.Contains(err.Error(), "v0.40.1;") || !strings.Contains(err.Error(), "needs release v0.41.0") {
		t.Fatalf("resumed hop refusals = %v", err)
	}
	err = offlineUpdatePathRefusals(cache, path, "")
	text := fmt.Sprint(err)
	first, second := strings.Index(text, "needs release v0.40.1"), strings.Index(text, "needs release v0.41.0")
	if first < 0 || second < first || strings.Contains(text, filepath.Join(cache, "0.41.0", name)+",") || !strings.Contains(text, name+".sha256") {
		t.Fatalf("refusals = %v", err)
	}
}

func TestUpdatePathIgnoresTargetsWithoutHopsOrTables(t *testing.T) {
	for name, table := range map[string]string{"no table": "", "direct": `{"schemaVersion":1,"minimumSourceVersion":"0.11.0","boundaries":[{"anchor":"0.28.0","hop":"0.28.1"}]}`} {
		t.Run(name, func(t *testing.T) {
			runtime, request, args, _ := updatePathFixture(t, table, false)
			prepared, err := runtime.PrepareTransition(context.Background(), args, request.ConfigHome, request.Yard)
			if err != nil {
				t.Fatal(err)
			}
			_ = prepared.Close()
			if prepared.TargetVersion != "0.45.0" || prepared.UpdatePath != nil || prepared.UpdatePathNotices != nil {
				t.Fatalf("direct update prepared %s with path %q, notices %q", prepared.TargetVersion, prepared.UpdatePath, prepared.UpdatePathNotices)
			}
		})
	}
}

func TestUpdatePathRefusesAnInvalidSealedTable(t *testing.T) {
	runtime, request, args, _ := updatePathFixture(t, `{"schemaVersion":1}`, false)
	_, err := runtime.PrepareTransition(context.Background(), args, request.ConfigHome, request.Yard)
	if err == nil || !strings.Contains(err.Error(), "release v0.45.0 has an invalid update path table") {
		t.Fatalf("invalid table: %v", err)
	}
}

func TestUpdatePathNoticesNeedAMatchingInheritedPath(t *testing.T) {
	for inherited, want := range map[string][]string{
		"":                            nil,
		"0.29.0,0.45.0":               nil,
		"0.20.0,0.29.0,0.50.0":        nil,
		"0.20.0,bad\tvalue,0.45.0":    nil,
		"0.20.0,0.29.0,0.45.0":        {"rollback to v0.20.0 will no longer be available"},
		"0.20.0,0.29.0,0.40.0,0.45.0": {"rollback to v0.20.0 will no longer be available"},
		"0.20.0,0.29.0,0.45.0,0.50.0": nil,
	} {
		if got := updatePathNotices(nil, inherited, "0.45.0"); !slices.Equal(got, want) {
			t.Errorf("inherited %q: notices %q, want %q", inherited, got, want)
		}
	}
	if got := withVersion([]string{"--offline", "--version", "0.45.0", "--yes"}, "0.40.1"); !slices.Equal(got, []string{"--offline", "--yes", "--version", "0.40.1"}) {
		t.Fatalf("hop arguments = %q", got)
	}
}

func TestUpdatePathPinnedTagKeepsTheExactTarget(t *testing.T) {
	runtime, request, args, _ := updatePathFixture(t, walkTable, true)
	runtime.config.Inputs.values["YARD_RELEASE_TAG"] = "v0.45.0"
	prepared, err := runtime.PrepareTransition(context.Background(), args, request.ConfigHome, request.Yard)
	if err != nil {
		t.Fatal(err)
	}
	_ = prepared.Close()
	if prepared.TargetVersion != "0.45.0" || prepared.UpdatePath != nil {
		t.Fatalf("pinned tag prepared %s with path %q", prepared.TargetVersion, prepared.UpdatePath)
	}
}

func TestUpdatePathExclusions(t *testing.T) {
	if !updatePathEligible(false, false, false, false) {
		t.Fatal("an ordinary update cannot walk")
	}
	for name, eligible := range map[string]bool{
		"hop of a walk":                updatePathEligible(true, false, false, false),
		"pinned release tag":           updatePathEligible(false, true, false, false),
		"bootstrap draft":              updatePathEligible(false, false, true, false),
		"completed-metadata admission": updatePathEligible(false, false, false, true),
	} {
		if eligible {
			t.Errorf("%s walks", name)
		}
	}
	path := []string{"0.29.0", "0.40.1", "0.45.0"}
	fromHop := []string{"0.40.1", "0.44.0", "0.45.0"}
	for _, test := range []struct {
		name       string
		path       []string
		replacing  bool
		unfinished unfinishedHop
		want       []string
	}{
		{name: "direct", path: nil},
		{name: "fresh walk", path: path, want: path},
		// The walk resumes the hop its unfinished journal already targets.
		{name: "unfinished first hop", path: path, replacing: true, unfinished: unfinishedHop{"0.29.0", "0.40.1"}, want: path},
		// A reconciling hop is already active: resume it, then walk on.
		{name: "unfinished active hop", path: fromHop, replacing: true, unfinished: unfinishedHop{"0.29.0", "0.40.1"},
			want: []string{"0.29.0", "0.40.1", "0.44.0", "0.45.0"}},
		{name: "unfinished active hop without a source", path: fromHop, replacing: true, unfinished: unfinishedHop{target: "0.40.1"}},
		{name: "replacement of another journal", path: path, replacing: true, unfinished: unfinishedHop{"0.20.0", "0.33.0"}},
		// An interrupted rollback to a release below an anchor is never resumed as a hop.
		{name: "reconciling rollback journal", path: fromHop, replacing: true,
			unfinished: forwardHop(releasetransition.DirectionActivatePrevious, "0.45.0", "0.40.1")},
		{name: "rollback journal targeting the first hop", path: path, replacing: true,
			unfinished: forwardHop(releasetransition.DirectionActivatePrevious, "0.45.0", "0.40.1")},
		{name: "downgrade journal", path: fromHop, replacing: true,
			unfinished: forwardHop(releasetransition.DirectionActivateTarget, "0.45.0", "0.40.1")},
		{name: "forward journal from an unknown source", path: path, replacing: true,
			unfinished: forwardHop(releasetransition.DirectionActivateTarget, "", "0.40.1")},
		{name: "forward hop journal", path: fromHop, replacing: true,
			unfinished: forwardHop(releasetransition.DirectionActivateTarget, "0.29.0", "0.40.1"),
			want:       []string{"0.29.0", "0.40.1", "0.44.0", "0.45.0"}},
		{name: "replacement without a readable owner", path: path, replacing: true},
	} {
		if got := updatePathSelection(test.path, test.replacing, test.unfinished); !slices.Equal(got, test.want) {
			t.Errorf("%s: selected %q, want %q", test.name, got, test.want)
		}
	}
}
