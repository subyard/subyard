package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/blang/semver/v4"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// api/yard-rpc/revisions/revisions.json pins the tree digest of every Yard RPC v1 contract
// revision, one line each. Released revisions list their releases; released/ holds the latest.
// dev/rpc-contract-revision.py writes both; its verify command binds them to release tags in CI.
type rpcContractRevision struct {
	Releases []string `json:"releases"`
	SHA256   string   `json:"sha256"`
}

type rpcContractManifest struct {
	SchemaVersion int                            `json:"schemaVersion"`
	Revisions     map[string]rpcContractRevision `json:"revisions"`
}

type rpcVocabulary struct {
	Revision   int
	RPCVersion int
	Sections   map[string]map[string]map[string]any
}

type rpcContractSnapshot struct {
	Digest     string
	Vocabulary rpcVocabulary
}

type rpcContractState struct {
	Manifest  rpcContractManifest
	Released  *rpcContractSnapshot
	Current   rpcContractSnapshot
	Published string
}

var rpcVocabularySections = []string{"capabilities", "methods", "errorCodes", "events", "refusalCodes"}

// Contracts before revision 3, which Subyard 0.34.0 ships first, are not supported: revisions
// start at 3, and every published release since 0.34.0 must be frozen.
const (
	rpcFirstRevision = 3
	rpcFirstFrozen   = "0.34.0"
)

const rpcPinCommand = "python3 dev/rpc-contract-revision.py pin"

// rpcRevisionGate reports every independent refusal of the contract revision rules.
func rpcRevisionGate(state rpcContractState) error {
	var refusals []error
	pinned := rpcFirstRevision + len(state.Manifest.Revisions) - 1
	if state.Manifest.SchemaVersion != 1 {
		refusals = append(refusals, fmt.Errorf("revisions.json schemaVersion %d is not 1", state.Manifest.SchemaVersion))
	}
	type release struct {
		version  semver.Version
		revision int
	}
	var releases []release
	for revision := rpcFirstRevision; revision <= pinned; revision++ {
		pin, ok := state.Manifest.Revisions[strconv.Itoa(revision)]
		switch {
		case !ok:
			refusals = append(refusals, fmt.Errorf("revisions.json must pin revisions %d..%d; revision %d is missing", rpcFirstRevision, pinned, revision))
			continue
		case len(pin.Releases) == 0:
			if revision < pinned {
				refusals = append(refusals, fmt.Errorf("revision %d is unreleased but not the latest pinned revision", revision))
			}
			continue
		}
		for _, name := range pin.Releases {
			version, err := semver.Parse(name)
			if err != nil {
				refusals = append(refusals, fmt.Errorf("revision %d lists invalid release %q", revision, name))
				continue
			}
			releases = append(releases, release{version, revision})
		}
	}
	for key := range state.Manifest.Revisions {
		if revision, err := strconv.Atoi(key); err != nil || revision < rpcFirstRevision {
			refusals = append(refusals, fmt.Errorf("revisions.json pins unsupported revision %q; revisions start at %d", key, rpcFirstRevision))
		}
	}
	released := rpcLatestReleased(state.Manifest)
	snapshot := state.Released
	switch {
	case released == 0 && snapshot != nil:
		refusals = append(refusals, errors.New("released snapshot exists before the first release"))
	case released > 0 && snapshot == nil:
		refusals = append(refusals, fmt.Errorf("latest released revision %d has no frozen snapshot in released/", released))
	case released > 0:
		if snapshot.Digest != state.Manifest.Revisions[strconv.Itoa(released)].SHA256 {
			refusals = append(refusals, fmt.Errorf("released revision %d is immutable: released/ differs from its pinned digest", released))
		}
		if snapshot.Vocabulary.Revision != released {
			refusals = append(refusals, fmt.Errorf("released/ declares revision %d; latest released revision is %d", snapshot.Vocabulary.Revision, released))
		}
		refusals = append(refusals, rpcVocabularyGrowth(snapshot.Vocabulary, state.Current.Vocabulary, released)...)
	}
	slices.SortStableFunc(releases, func(left, right release) int { return left.version.Compare(right.version) })
	for index := 1; index < len(releases); index++ {
		previous, next := releases[index-1], releases[index]
		if previous.version.Equals(next.version) {
			refusals = append(refusals, fmt.Errorf("release %s is listed by revisions %d and %d", next.version, previous.revision, next.revision))
		} else if next.revision < previous.revision {
			refusals = append(refusals, fmt.Errorf("release %s maps to revision %d, older than release %s", next.version, next.revision, previous.version))
		}
	}
	if published, err := semver.Parse(state.Published); err != nil {
		refusals = append(refusals, fmt.Errorf("published release %q is not a version", state.Published))
	} else if published.GE(semver.MustParse(rpcFirstFrozen)) && !slices.ContainsFunc(releases, func(item release) bool { return item.version.Equals(published) }) {
		refusals = append(refusals, fmt.Errorf("published release %s has no frozen Yard RPC contract; run python3 dev/rpc-contract-revision.py freeze --version %s", state.Published, state.Published))
	}
	for _, item := range releases {
		if item.version.LT(semver.MustParse(rpcFirstFrozen)) {
			refusals = append(refusals, fmt.Errorf("release %s predates the first supported contract release %s", item.version, rpcFirstFrozen))
		}
	}
	current := state.Current.Vocabulary.Revision
	if pin, ok := state.Manifest.Revisions[strconv.Itoa(current)]; current != pinned || !ok {
		refusals = append(refusals, fmt.Errorf("vocabulary.json revision %d is not the latest pinned revision %d; run %s", current, pinned, rpcPinCommand))
	} else if state.Current.Digest != pin.SHA256 {
		state := "pin"
		if len(pin.Releases) > 0 {
			state = "released contract"
		}
		refusals = append(refusals, fmt.Errorf("api/yard-rpc/v1 differs from the %s of revision %d; run %s", state, current, rpcPinCommand))
	}
	return domain.CollectRefusals(refusals...)
}

var rpcRevisionLine = regexp.MustCompile(`^    "([1-9][0-9]*)": \{[^{}]*\}(,?)$`)

// rpcRevisionLayout requires one line per revision, in order: a contract change and a freeze of
// the same revision then edit the same line, so an in-flight pull request conflicts.
func rpcRevisionLayout(data []byte) error {
	lines := strings.Split(string(data), "\n")
	layout := errors.New("revisions.json must keep one line per revision; run " + rpcPinCommand)
	if len(lines) < 6 || lines[0] != "{" || lines[2] != `  "revisions": {` || strings.Join(lines[len(lines)-3:], "\n") != "  }\n}\n" {
		return layout
	}
	body := lines[3 : len(lines)-3]
	for index, line := range body {
		match := rpcRevisionLine.FindStringSubmatch(line)
		if match == nil || match[1] != strconv.Itoa(rpcFirstRevision+index) || (match[2] == ",") != (index < len(body)-1) {
			return layout
		}
	}
	return nil
}

func rpcLatestReleased(manifest rpcContractManifest) int {
	latest := 0
	for key, pin := range manifest.Revisions {
		if revision, err := strconv.Atoi(key); err == nil && revision >= rpcFirstRevision && len(pin.Releases) > 0 && revision > latest {
			latest = revision
		}
	}
	return latest
}

// rpcVocabularyGrowth allows only additions after a released revision: names stay, entries keep
// their metadata, and a capability's deprecated changes once, from null to a later revision.
func rpcVocabularyGrowth(previous, current rpcVocabulary, revision int) []error {
	var refusals []error
	if previous.RPCVersion != current.RPCVersion {
		refusals = append(refusals, fmt.Errorf("rpcVersion changed from %d in revision %d; a new protocol needs its own contract directory", previous.RPCVersion, revision))
	}
	for _, section := range rpcVocabularySections {
		for name, before := range previous.Sections[section] {
			after, kept := current.Sections[section][name]
			if !kept {
				refusals = append(refusals, fmt.Errorf("%s %s of revision %d was removed or renamed; names are never removed or reused, add a -v2 name instead", section, name, revision))
				continue
			}
			keys := slices.Collect(maps.Keys(before))
			for key := range after {
				if _, ok := before[key]; !ok {
					keys = append(keys, key)
				}
			}
			for _, key := range keys {
				if (key != "deprecated" || section != "capabilities") && !reflect.DeepEqual(before[key], after[key]) {
					refusals = append(refusals, fmt.Errorf("%s %s: %s %v of revision %d changed to %v", section, name, key, before[key], revision, after[key]))
				}
			}
			if section != "capabilities" {
				continue
			}
			if was, now := before["deprecated"], after["deprecated"]; was != nil && !reflect.DeepEqual(was, now) {
				refusals = append(refusals, fmt.Errorf("capabilities %s: deprecated %v of revision %d changed to %v", name, was, revision, now))
			} else if since, ok := now.(float64); was == nil && now != nil && (!ok || since <= float64(revision)) {
				refusals = append(refusals, fmt.Errorf("capabilities %s: deprecated %v must be a revision after released revision %d", name, now, revision))
			}
		}
		for name, entry := range current.Sections[section] {
			if _, existed := previous.Sections[section][name]; existed {
				continue
			}
			// Methods carry no since; a new method needs a new capability, or clients would call
			// it on a released engine that advertises the old capability without the method.
			if section == "methods" {
				capability, _ := entry["capability"].(string)
				if current.Sections["capabilities"][capability] == nil {
					refusals = append(refusals, fmt.Errorf("methods %s binds undeclared capability %v", name, entry["capability"]))
				} else if previous.Sections["capabilities"][capability] != nil {
					refusals = append(refusals, fmt.Errorf("methods %s is new after revision %d but binds its capability %s; add a new capability", name, revision, capability))
				}
			} else if since, ok := entry["since"].(float64); !ok || since <= float64(revision) {
				refusals = append(refusals, fmt.Errorf("%s %s is new after revision %d but declares since %v; run %s", section, name, revision, entry["since"], rpcPinCommand))
			}
		}
	}
	return refusals
}

func TestYardRPCContractRevisions(t *testing.T) {
	root := repositoryRoot(t)
	revisions := filepath.Join(root, "api/yard-rpc/revisions")
	var state rpcContractState
	readRPCJSON(t, filepath.Join(revisions, "revisions.json"), &state.Manifest)
	manifest, err := os.ReadFile(filepath.Join(revisions, "revisions.json"))
	if err != nil {
		t.Fatal(err)
	}
	state.Current = readRPCSnapshot(t, filepath.Join(root, "api/yard-rpc/v1"))
	snapshotDir := filepath.Join(revisions, "released")
	entries, err := os.ReadDir(revisions)
	if err != nil {
		t.Fatal(err)
	}
	var refusals []error
	for _, entry := range entries {
		switch {
		case entry.Name() == "revisions.json" && entry.Type().IsRegular():
		case entry.Name() == "released" && entry.IsDir():
			snapshot := readRPCSnapshot(t, snapshotDir)
			state.Released = &snapshot
		default:
			refusals = append(refusals, fmt.Errorf("unexpected revisions entry: %s", entry.Name()))
		}
	}
	// The published-upgrade list, like the rollback gate's, names the latest published release.
	data, err := os.ReadFile(filepath.Join(root, "dev/e2e/published-upgrade-baselines.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	latest := semver.Version{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if version, err := semver.Parse(fields[0]); err != nil {
			t.Fatal(err)
		} else if version.GT(latest) {
			latest = version
		}
	}
	state.Published = latest.String()
	refusals = append(refusals, rpcRevisionLayout(manifest), rpcRevisionGate(state))
	if revision := rpcLatestReleased(state.Manifest); revision > 0 && state.Released != nil {
		refusals = append(refusals, rpcSchemaCompatibility(t, snapshotDir, filepath.Join(root, "api/yard-rpc/v1"), revision)...)
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		t.Fatal(err)
	}
}

// rpcSchemaCompatibility checks that released fixtures still validate and that current
// fixtures, without the fields a released schema does not know, validate against it.
func rpcSchemaCompatibility(t *testing.T, released, current string, revision int) []error {
	t.Helper()
	var refusals []error
	oldSchemas, currentSchemas := rpcSchemaCompilerFor(t, released), rpcSchemaCompilerFor(t, current)
	names, err := filepath.Glob(filepath.Join(released, "*.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		base := filepath.Base(name)
		if _, err := os.Stat(filepath.Join(current, base)); err != nil {
			refusals = append(refusals, fmt.Errorf("%s of revision %d was removed", base, revision))
		}
	}
	// Released fixtures must validate against the current schemas; current fixtures, without the
	// members a released closed schema does not know, against that revision's schemas.
	check := func(released bool, fixtures, schemas string, compiler *jsonschema.Compiler) {
		paths, err := filepath.Glob(filepath.Join(fixtures, "fixtures", "*.json"))
		if err != nil || len(paths) == 0 {
			t.Fatalf("fixtures=%v err=%v", paths, err)
		}
		for _, path := range paths {
			fixture := strings.TrimSuffix(filepath.Base(path), ".json")
			targets, err := rpcFixtureTargets(fixture, readRPCSchemaValue(t, path).(map[string]any))
			if err != nil && released {
				refusals = append(refusals, fmt.Errorf("released fixture %s of revision %d: %v", fixture, revision, err))
			}
			for _, target := range targets {
				if target.releasedOnly && !released {
					continue
				}
				schema, err := compiler.Compile(filepath.Join(schemas, target.location))
				switch {
				case err != nil && released:
					refusals = append(refusals, fmt.Errorf("released fixture %s of revision %d: %s was removed: %v", fixture, revision, target.location, err))
					continue
				case err != nil:
					continue // The released revision predates this schema location.
				}
				if released {
					if err := schema.Validate(target.value); err != nil {
						refusals = append(refusals, fmt.Errorf("released fixture %s of revision %d does not validate against the current %s: %v", fixture, revision, target.location, err))
					}
				} else if failures := rpcOlderClientErrors(schema, target.value); len(failures) > 0 {
					refusals = append(refusals, fmt.Errorf("current fixture %s does not validate against %s of revision %d: %s", fixture, target.location, revision, strings.Join(failures, "; ")))
				}
			}
		}
	}
	check(true, released, current, currentSchemas)
	check(false, current, released, oldSchemas)
	return refusals
}

type rpcSchemaTarget struct {
	location string
	value    any
	// A request a released client sent must stay valid; a newer client's request is not
	// required to be accepted by an older engine.
	releasedOnly bool
}

// rpcFixtureTargets returns the schemas a golden fixture validates against: the frame, plus
// the method params of a request, the result of a response or the data of an event.
func rpcFixtureTargets(fixture string, frame map[string]any) ([]rpcSchemaTarget, error) {
	targets := []rpcSchemaTarget{{location: "frame.schema.json", value: frame}}
	location, mapped := rpcFixturePayloadSchemas[fixture]
	switch {
	case frame["type"] == "request":
		request := map[string]any{"method": frame["method"], "params": frame["params"]}
		return append(targets, rpcSchemaTarget{location: "methods.schema.json", value: request, releasedOnly: true}), nil
	case mapped && frame["type"] == "event":
		return append(targets, rpcSchemaTarget{location: location, value: frame["data"]}), nil
	case mapped:
		return append(targets, rpcSchemaTarget{location: location, value: frame["result"]}), nil
	case frame["type"] == "response" && frame["error"] == nil:
		return targets, errors.New("response fixture has no result schema in rpcFixturePayloadSchemas")
	}
	return targets, nil
}

// rpcOlderClientErrors validates a value as an older client reads it: members a closed object
// does not know are dropped, also beside other failures, and only real errors are returned.
func rpcOlderClientErrors(schema *jsonschema.Schema, value any) []string {
	for range 8 {
		var failure *jsonschema.ValidationError
		if err := schema.Validate(value); err == nil {
			return nil
		} else if !errors.As(err, &failure) {
			return []string{err.Error()}
		}
		found := rpcClassifyFailure(failure)
		if len(found.unknown) == 0 {
			return found.errors
		}
		for _, removal := range found.unknown {
			object := value
			for _, token := range removal.location {
				switch node := object.(type) {
				case map[string]any:
					object = node[token]
				case []any:
					index, _ := strconv.Atoi(token)
					object = node[index]
				}
			}
			for _, name := range removal.names {
				delete(object.(map[string]any), name)
			}
		}
	}
	return []string{"unknown members did not converge"}
}

type rpcUnknownFields struct {
	location, names []string
}

type rpcFailureClasses struct {
	unknown []rpcUnknownFields
	errors  []string
}

// rpcClassifyFailure splits a validation failure into unknown members and real errors. For
// oneOf and anyOf it follows the branch with the fewest real errors, then fewest unknown members.
func rpcClassifyFailure(failure *jsonschema.ValidationError) rpcFailureClasses {
	switch failed := failure.ErrorKind.(type) {
	case *kind.AdditionalProperties:
		return rpcFailureClasses{unknown: []rpcUnknownFields{{failure.InstanceLocation, failed.Properties}}}
	case *kind.OneOf, *kind.AnyOf:
		if len(failure.Causes) > 0 {
			var best *rpcFailureClasses
			for _, branch := range failure.Causes {
				found := rpcClassifyFailure(branch)
				if best == nil || len(found.errors) < len(best.errors) ||
					len(found.errors) == len(best.errors) && len(found.unknown) < len(best.unknown) {
					best = &found
				}
			}
			return *best
		}
	}
	if len(failure.Causes) == 0 {
		lines := strings.Split(strings.TrimSpace(failure.Error()), "\n")
		return rpcFailureClasses{errors: []string{strings.TrimSpace(strings.TrimPrefix(lines[len(lines)-1], "- "))}}
	}
	var found rpcFailureClasses
	for _, cause := range failure.Causes {
		next := rpcClassifyFailure(cause)
		found.unknown = append(found.unknown, next.unknown...)
		found.errors = append(found.errors, next.errors...)
	}
	return found
}

func readRPCSnapshot(t *testing.T, directory string) rpcContractSnapshot {
	t.Helper()
	var listing strings.Builder
	var paths []string
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			paths = append(paths, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	relative := func(path string) string {
		name, err := filepath.Rel(directory, path)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(name)
	}
	// Byte order, like LC_ALL=C sort of a sha256sum listing in dev/rpc-contract-revision.py.
	slices.SortFunc(paths, func(left, right string) int { return strings.Compare(relative(left), relative(right)) })
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(content)
		fmt.Fprintf(&listing, "%x  %s\n", sum, relative(path))
	}
	digest := sha256.Sum256([]byte(listing.String()))
	snapshot := rpcContractSnapshot{Digest: hex.EncodeToString(digest[:])}
	var document map[string]json.RawMessage
	readRPCJSON(t, filepath.Join(directory, "vocabulary.json"), &document)
	snapshot.Vocabulary.Sections = map[string]map[string]map[string]any{}
	for key, target := range map[string]any{"revision": &snapshot.Vocabulary.Revision, "rpcVersion": &snapshot.Vocabulary.RPCVersion} {
		if err := json.Unmarshal(document[key], target); err != nil {
			t.Fatalf("%s: %s: %v", directory, key, err)
		}
	}
	for _, section := range rpcVocabularySections {
		if section == "refusalCodes" && document[section] == nil {
			continue // Revision 7 adds the section.
		}
		var entries map[string]map[string]any
		if err := json.Unmarshal(document[section], &entries); err != nil {
			t.Fatalf("%s: %s: %v", directory, section, err)
		}
		snapshot.Vocabulary.Sections[section] = entries
	}
	return snapshot
}

func readRPCJSON(t *testing.T, path string, target any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func readRPCSchemaValue(t *testing.T, path string) any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return value
}

func TestYardRPCRevisionGateRefusals(t *testing.T) {
	vocabulary := func(revision int, capabilities map[string]map[string]any) rpcVocabulary {
		return rpcVocabulary{Revision: revision, RPCVersion: 1, Sections: map[string]map[string]map[string]any{
			"capabilities": capabilities,
			"methods":      {"system.ping": {"capability": "ping"}},
			"errorCodes":   {"internal": {"since": float64(3)}},
			"events":       {"snapshot.ready": {"since": float64(3)}},
		}}
	}
	// Before 0.34.0 is published, revision 3 is pinned, unreleased and has nothing to compare with.
	first := func() rpcContractState {
		return rpcContractState{
			Manifest: rpcContractManifest{SchemaVersion: 1, Revisions: map[string]rpcContractRevision{"3": {SHA256: "three"}}},
			Current: rpcContractSnapshot{Digest: "three", Vocabulary: vocabulary(3, map[string]map[string]any{
				"ping": {"since": float64(3), "sessions": []any{"workspace"}, "deprecated": nil},
			})},
			Published: "0.33.0",
		}
	}
	// Revision 3 is released as 0.34.0.
	released := func() rpcContractState {
		state := first()
		state.Manifest.Revisions["3"] = rpcContractRevision{Releases: []string{"0.34.0"}, SHA256: "three"}
		state.Released = &rpcContractSnapshot{Digest: "three", Vocabulary: vocabulary(3, map[string]map[string]any{
			"ping": {"since": float64(3), "sessions": []any{"workspace"}, "deprecated": nil},
		})}
		state.Published = "0.34.0"
		return state
	}
	open := func() rpcContractState {
		state := released()
		state.Manifest.Revisions["4"] = rpcContractRevision{SHA256: "four"}
		state.Current.Digest, state.Current.Vocabulary.Revision = "four", 4
		return state
	}
	laterRelease := func() rpcContractState {
		state := open()
		state.Manifest.Revisions["4"] = rpcContractRevision{Releases: []string{"0.35.0"}, SHA256: "four"}
		state.Released, state.Published = &state.Current, "0.35.0"
		return state
	}
	for name, state := range map[string]rpcContractState{
		"before the first release": first(), "unchanged": released(), "only the latest snapshot": laterRelease(),
	} {
		if err := rpcRevisionGate(state); err != nil {
			t.Fatalf("%s contract refused: %v", name, err)
		}
	}
	additive := open()
	sections := additive.Current.Vocabulary.Sections
	sections["capabilities"]["ping"]["deprecated"] = float64(4)
	sections["capabilities"]["ping-v2"] = map[string]any{"since": float64(4), "deprecated": nil}
	sections["methods"]["system.describe"] = map[string]any{"capability": "ping-v2"}
	sections["errorCodes"]["busy"] = map[string]any{"since": float64(4)}
	if err := rpcRevisionGate(additive); err != nil {
		t.Fatalf("additive revision refused: %v", err)
	}
	for _, test := range []struct {
		name   string
		state  func() rpcContractState
		mutate func(*rpcContractState)
		want   []string
	}{
		{"first release published without a freeze", first, func(state *rpcContractState) { state.Published = "0.34.0" },
			[]string{"published release 0.34.0 has no frozen Yard RPC contract"}},
		{"unsupported older revision", first, func(state *rpcContractState) {
			state.Manifest.Revisions["2"] = rpcContractRevision{Releases: []string{"0.33.0"}, SHA256: "two"}
			state.Manifest.Revisions["3"] = rpcContractRevision{Releases: []string{"0.33.1"}, SHA256: "three"}
			state.Released = &state.Current
		}, []string{`revisions.json pins unsupported revision "2"; revisions start at 3`,
			"release 0.33.1 predates the first supported contract release 0.34.0"}},
		{"released contract changed without a new revision", released, func(state *rpcContractState) { state.Current.Digest = "four" },
			[]string{"api/yard-rpc/v1 differs from the released contract of revision 3; run " + rpcPinCommand}},
		{"open revision not repinned", open, func(state *rpcContractState) { state.Current.Digest = "five" },
			[]string{"api/yard-rpc/v1 differs from the pin of revision 4"}},
		{"revision without a pin", released, func(state *rpcContractState) { state.Current.Vocabulary.Revision = 4 },
			[]string{"vocabulary.json revision 4 is not the latest pinned revision 3"}},
		{"released snapshot rewritten", released, func(state *rpcContractState) {
			state.Released.Digest = "edited"
		}, []string{"released revision 3 is immutable: released/ differs from its pinned digest"}},
		{"latest snapshot missing", laterRelease, func(state *rpcContractState) { state.Released = nil },
			[]string{"latest released revision 4 has no frozen snapshot in released/"}},
		{"stale snapshot", laterRelease, func(state *rpcContractState) { state.Released = released().Released },
			[]string{"released revision 4 is immutable", "released/ declares revision 3; latest released revision is 4"}},
		{"snapshot before the first release", first, func(state *rpcContractState) { state.Released = &state.Current },
			[]string{"released snapshot exists before the first release"}},
		{"release moved to an older revision", laterRelease, func(state *rpcContractState) {
			state.Manifest.Revisions["3"] = rpcContractRevision{Releases: []string{"0.34.0", "0.36.0"}, SHA256: "three"}
			state.Manifest.Revisions["4"] = rpcContractRevision{Releases: []string{"0.34.0", "0.35.0"}, SHA256: "four"}
		}, []string{"release 0.34.0 is listed by revisions 3 and 4", "release 0.36.0 maps to revision 3, older than release 0.35.0"}},
		{"stale freeze", released, func(state *rpcContractState) { state.Published = "0.35.0" },
			[]string{"published release 0.35.0 has no frozen Yard RPC contract; run python3 dev/rpc-contract-revision.py freeze --version 0.35.0"}},
		// Independent refusals are all reported, not only the first.
		{"removed and rewritten", open, func(state *rpcContractState) {
			sections := state.Current.Vocabulary.Sections
			delete(sections["methods"], "system.ping")
			sections["errorCodes"]["internal"]["since"] = float64(4)
			sections["events"]["snapshot.ready"]["group"] = "other"
			sections["events"]["snapshot.ready"]["deprecated"] = float64(4)
			sections["capabilities"]["ping"]["sessions"] = []any{"owner-services"}
			sections["capabilities"]["ping"]["deprecated"] = float64(3)
			sections["capabilities"]["fresh"] = map[string]any{"since": float64(3)}
			sections["methods"]["system.fresh"] = map[string]any{"capability": "missing"}
		}, []string{
			"methods system.ping of revision 3 was removed or renamed",
			"errorCodes internal: since 3 of revision 3 changed to 4",
			"events snapshot.ready: group <nil> of revision 3 changed to other",
			"events snapshot.ready: deprecated <nil> of revision 3 changed to 4",
			"capabilities ping: sessions [workspace] of revision 3 changed to [owner-services]",
			"capabilities ping: deprecated 3 must be a revision after released revision 3",
			"capabilities fresh is new after revision 3 but declares since 3",
			"methods system.fresh binds undeclared capability missing",
		}},
		{"new method on a released capability", open, func(state *rpcContractState) {
			state.Current.Vocabulary.Sections["methods"]["system.extra"] = map[string]any{"capability": "ping"}
		}, []string{"methods system.extra is new after revision 3 but binds its capability ping; add a new capability"}},
		// A name cannot come back with another meaning: re-adding it rewrites the released entry.
		{"name reused", open, func(state *rpcContractState) {
			sections := state.Current.Vocabulary.Sections
			sections["methods"]["system.ping"] = map[string]any{"capability": "ping-v2"}
			sections["capabilities"]["ping-v2"] = map[string]any{"since": float64(4), "deprecated": nil}
		}, []string{"methods system.ping: capability ping of revision 3 changed to ping-v2"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := test.state()
			test.mutate(&state)
			err := rpcRevisionGate(state)
			if err == nil {
				t.Fatal("gate accepted the change")
			}
			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing refusal %q in:\n%v", want, err)
				}
			}
			if strings.Contains(err.Error(), "edited") {
				t.Error("refusal printed a computed digest")
			}
		})
	}
	// A deprecation, once released, is never rewritten.
	state := additive
	state.Manifest.Revisions["4"] = rpcContractRevision{Releases: []string{"0.35.0"}, SHA256: "four"}
	state.Manifest.Revisions["5"] = rpcContractRevision{SHA256: "five"}
	state.Released, state.Published = &additive.Current, "0.35.0"
	state.Current = rpcContractSnapshot{Digest: "five", Vocabulary: vocabulary(5, map[string]map[string]any{
		"ping": {"since": float64(3), "sessions": []any{"workspace"}, "deprecated": nil}, "ping-v2": {"since": float64(4), "deprecated": nil},
	})}
	state.Current.Vocabulary.Sections["methods"]["system.describe"] = map[string]any{"capability": "ping-v2"}
	state.Current.Vocabulary.Sections["errorCodes"]["busy"] = map[string]any{"since": float64(4)}
	if err := rpcRevisionGate(state); err == nil || !strings.Contains(err.Error(), "capabilities ping: deprecated 4 of revision 4 changed to <nil>") {
		t.Fatalf("rewritten deprecation: %v", err)
	}
}

func TestYardRPCRevisionLayout(t *testing.T) {
	head, tail := "{\n  \"schemaVersion\": 1,\n  \"revisions\": {\n", "  }\n}\n"
	three := `    "3": {"releases": ["0.34.0"], "sha256": "a"}`
	four := `    "4": {"sha256": "b"}`
	for layout, want := range map[string]bool{
		head + three + ",\n" + four + "\n" + tail:                               true,
		head + four + "\n" + tail:                                               false, // revisions start at 3
		head + four + ",\n" + three + "\n" + tail:                               false,
		head + three + "\n" + tail + "\n":                                       false,
		head + `    "3": {` + "\n" + `      "sha256": "a"` + "\n    }\n" + tail: false,
	} {
		if got := rpcRevisionLayout([]byte(layout)) == nil; got != want {
			t.Errorf("layout accepted=%v, want %v:\n%s", got, want, layout)
		}
	}
}

func TestYardRPCOlderClientErrors(t *testing.T) {
	compiler := jsonschema.NewCompiler()
	document, err := jsonschema.UnmarshalJSON(strings.NewReader(`{"oneOf": [
		{"type": "object", "properties": {"kind": {"const": "a"}, "state": {"enum": ["on", "off"]}, "count": {"type": "integer"},
			"inner": {"type": "object", "properties": {"x": {}}, "additionalProperties": false}}, "required": ["kind"], "additionalProperties": false},
		{"type": "object", "properties": {"kind": {"const": "b"}, "y": {"type": "string"}}, "required": ["kind", "y"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := compiler.AddResource("closed.json", document); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("closed.json")
	if err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]string{
		`{"kind":"a","added":1,"inner":{"x":1,"added":2}}`: ``,
		`{"kind":"a","state":"paused"}`:                    `at '/state': value must be one of 'on', 'off'`,
		`{"kind":"b","y":1,"added":1}`:                     `at '/y': got number, want string`,
		// Unknown members are dropped even beside a real error, which alone is reported.
		`{"kind":"a","added":1,"count":"x"}`: `at '/count': got string, want integer`,
	} {
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(rpcOlderClientErrors(schema, value), "; "); got != want {
			t.Errorf("%s: got %q want %q", input, got, want)
		}
	}
}
