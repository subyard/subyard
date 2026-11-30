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

// Released Yard RPC v1 contract revisions are frozen in api/yard-rpc/revisions/rN and pinned
// by tree digest in released.json; dev/freeze-rpc-contract.py writes both from a release tag.
type rpcContractManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	Releases      map[string]int    `json:"releases"`
	Revisions     map[string]string `json:"revisions"`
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
	Snapshots map[int]rpcContractSnapshot
	Current   rpcContractSnapshot
	Published string
}

var rpcVocabularySections = []string{"capabilities", "methods", "errorCodes", "events"}

// Revisions frozen before this gate existed keep the revision field they shipped with.
var rpcShippedRevisionLabels = map[int]int{2: 1}

// rpcRevisionGate reports every independent refusal of the contract revision rules.
func rpcRevisionGate(state rpcContractState) error {
	var refusals []error
	latest := len(state.Manifest.Revisions)
	if state.Manifest.SchemaVersion != 1 {
		refusals = append(refusals, fmt.Errorf("released.json schemaVersion %d is not 1", state.Manifest.SchemaVersion))
	}
	for revision := 1; revision <= latest; revision++ {
		pin, pinned := state.Manifest.Revisions[strconv.Itoa(revision)]
		snapshot, frozen := state.Snapshots[revision]
		switch {
		case !pinned:
			refusals = append(refusals, fmt.Errorf("released revisions must be numbered 1..%d; revision %d is missing", latest, revision))
		case !frozen:
			refusals = append(refusals, fmt.Errorf("released revision %d has no frozen snapshot r%d", revision, revision))
		case snapshot.Digest != pin:
			refusals = append(refusals, fmt.Errorf("released revision %d is immutable: snapshot r%d digest %s differs from pinned %s", revision, revision, snapshot.Digest, pin))
		default:
			if shipped, legacy := rpcShippedRevisionLabels[revision]; snapshot.Vocabulary.Revision != revision && (!legacy || snapshot.Vocabulary.Revision != shipped) {
				refusals = append(refusals, fmt.Errorf("snapshot r%d declares revision %d", revision, snapshot.Vocabulary.Revision))
			}
			refusals = append(refusals, rpcVocabularyGrowth(snapshot.Vocabulary, state.Current.Vocabulary, revision)...)
		}
	}
	for revision := range state.Snapshots {
		if revision < 1 || revision > latest {
			refusals = append(refusals, fmt.Errorf("snapshot r%d is not pinned in released.json", revision))
		}
	}
	type release struct {
		version  semver.Version
		revision int
	}
	var releases []release
	for name, revision := range state.Manifest.Releases {
		version, err := semver.Parse(name)
		if err != nil || revision < 1 || revision > latest {
			refusals = append(refusals, fmt.Errorf("release %s maps to unknown revision %d", name, revision))
			continue
		}
		releases = append(releases, release{version, revision})
	}
	slices.SortFunc(releases, func(left, right release) int { return left.version.Compare(right.version) })
	for index := 1; index < len(releases); index++ {
		if releases[index].revision < releases[index-1].revision {
			refusals = append(refusals, fmt.Errorf("release %s maps to revision %d, older than release %s", releases[index].version, releases[index].revision, releases[index-1].version))
		}
	}
	if _, frozen := state.Manifest.Releases[state.Published]; !frozen {
		refusals = append(refusals, fmt.Errorf("published release %s has no frozen Yard RPC contract; run python3 dev/freeze-rpc-contract.py from the repository root", state.Published))
	}
	if latest > 0 {
		want, change := latest, "equals"
		if state.Current.Digest != state.Manifest.Revisions[strconv.Itoa(latest)] {
			want, change = latest+1, "differs from"
		}
		if state.Current.Vocabulary.Revision != want {
			refusals = append(refusals, fmt.Errorf("api/yard-rpc/v1 %s released revision %d; vocabulary.json revision must be %d, not %d", change, latest, want, state.Current.Vocabulary.Revision))
		}
	} else {
		refusals = append(refusals, errors.New("released.json pins no revision"))
	}
	return domain.CollectRefusals(refusals...)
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
				if key != "deprecated" && !reflect.DeepEqual(before[key], after[key]) {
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
			if since, ok := entry["since"].(float64); !ok || since <= float64(revision) {
				refusals = append(refusals, fmt.Errorf("%s %s is new after revision %d but declares since %v", section, name, revision, entry["since"]))
			}
		}
	}
	return refusals
}

func TestYardRPCContractRevisions(t *testing.T) {
	root := repositoryRoot(t)
	revisions := filepath.Join(root, "api/yard-rpc/revisions")
	var state rpcContractState
	readRPCJSON(t, filepath.Join(revisions, "released.json"), &state.Manifest)
	state.Current = readRPCSnapshot(t, filepath.Join(root, "api/yard-rpc/v1"))
	state.Snapshots = map[int]rpcContractSnapshot{}
	entries, err := os.ReadDir(revisions)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		match := regexp.MustCompile(`^r([1-9][0-9]*)$`).FindStringSubmatch(entry.Name())
		switch {
		case entry.Name() == "released.json" && entry.Type().IsRegular():
		case match != nil && entry.IsDir():
			revision, _ := strconv.Atoi(match[1])
			state.Snapshots[revision] = readRPCSnapshot(t, filepath.Join(revisions, entry.Name()))
		default:
			t.Errorf("unexpected revisions entry: %s", entry.Name())
		}
	}
	// The published-upgrade list, like the rollback gate's, names the latest published release.
	data, err := os.ReadFile(filepath.Join(root, "dev/e2e/published-upgrade-baselines.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	latest := semver.Version{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if version, err := semver.Parse(strings.Fields(line)[0]); err != nil {
			t.Fatal(err)
		} else if version.GT(latest) {
			latest = version
		}
	}
	state.Published = latest.String()
	refusals := []error{rpcRevisionGate(state)}
	for revision := range state.Snapshots {
		refusals = append(refusals, rpcSchemaCompatibility(t, filepath.Join(revisions, "r"+strconv.Itoa(revision)), filepath.Join(root, "api/yard-rpc/v1"), revision)...)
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
		if _, err := os.Stat(filepath.Join(current, filepath.Base(name))); err != nil {
			refusals = append(refusals, fmt.Errorf("%s of revision %d was removed", filepath.Base(name), revision))
		}
	}
	check := func(direction string, fixtures, schemas string, compiler *jsonschema.Compiler, strip bool) {
		paths, err := filepath.Glob(filepath.Join(fixtures, "fixtures", "*.json"))
		if err != nil || len(paths) == 0 {
			t.Fatalf("fixtures=%v err=%v", paths, err)
		}
		for _, path := range paths {
			fixture := strings.TrimSuffix(filepath.Base(path), ".json")
			frame := readRPCSchemaValue(t, path)
			targets := [][2]any{{"frame.schema.json", frame}}
			if result, ok := rpcFixtureResultSchemas[fixture]; ok {
				if _, err := os.Stat(filepath.Join(schemas, strings.SplitN(result, "#", 2)[0])); err == nil {
					targets = append(targets, [2]any{result, frame.(map[string]any)["result"]})
				}
			}
			for _, target := range targets {
				schema, err := compiler.Compile(filepath.Join(schemas, target[0].(string)))
				if err != nil {
					t.Fatal(err)
				}
				value := target[1]
				if strip {
					value = withoutUnknownRPCFields(schema, value)
				}
				if err := schema.Validate(value); err != nil {
					refusals = append(refusals, fmt.Errorf("%s fixture %s does not validate against %s of revision %d: %v", direction, fixture, target[0], revision, err))
				}
			}
		}
	}
	check("released", released, current, currentSchemas, false)
	check("current", current, released, oldSchemas, true)
	return refusals
}

// withoutUnknownRPCFields drops the members a closed schema reports as additional, so a
// response passes an older schema exactly when older clients can ignore its new fields.
func withoutUnknownRPCFields(schema *jsonschema.Schema, value any) any {
	for range 8 {
		var failure *jsonschema.ValidationError
		if err := schema.Validate(value); !errors.As(err, &failure) {
			return value
		}
		removals, ok := unknownRPCFields(failure)
		if !ok {
			return value
		}
		for _, removal := range removals {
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
	return value
}

type rpcUnknownFields struct {
	location, names []string
}

// unknownRPCFields succeeds only when additional properties are the sole failures; for oneOf
// and anyOf, one branch must fail only that way.
func unknownRPCFields(failure *jsonschema.ValidationError) ([]rpcUnknownFields, bool) {
	switch failed := failure.ErrorKind.(type) {
	case *kind.AdditionalProperties:
		return []rpcUnknownFields{{failure.InstanceLocation, failed.Properties}}, true
	case *kind.OneOf, *kind.AnyOf:
		for _, branch := range failure.Causes {
			if removals, ok := unknownRPCFields(branch); ok {
				return removals, true
			}
		}
		return nil, false
	}
	if len(failure.Causes) == 0 {
		return nil, false
	}
	var removals []rpcUnknownFields
	for _, cause := range failure.Causes {
		found, ok := unknownRPCFields(cause)
		if !ok {
			return nil, false
		}
		removals = append(removals, found...)
	}
	return removals, true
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
	// Byte order, like LC_ALL=C sort of a sha256sum listing in dev/freeze-rpc-contract.py.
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
			"errorCodes":   {"internal": {"since": float64(1)}},
			"events":       {"snapshot.ready": {"since": float64(1)}},
		}}
	}
	released := func() rpcContractState {
		return rpcContractState{
			Manifest: rpcContractManifest{SchemaVersion: 1, Releases: map[string]int{"1.0.0": 1}, Revisions: map[string]string{"1": "one"}},
			Snapshots: map[int]rpcContractSnapshot{1: {Digest: "one", Vocabulary: vocabulary(1, map[string]map[string]any{
				"ping": {"since": float64(1), "sessions": []any{"workspace"}},
			})}},
			Current: rpcContractSnapshot{Digest: "one", Vocabulary: vocabulary(1, map[string]map[string]any{
				"ping": {"since": float64(1), "sessions": []any{"workspace"}, "deprecated": nil},
			})},
			Published: "1.0.0",
		}
	}
	if err := rpcRevisionGate(released()); err != nil {
		t.Fatalf("unchanged contract refused: %v", err)
	}
	changed := released()
	changed.Current.Digest = "two"
	changed.Current.Vocabulary.Revision = 2
	changed.Current.Vocabulary.Sections["capabilities"]["ping"]["deprecated"] = float64(2)
	changed.Current.Vocabulary.Sections["capabilities"]["ping-v2"] = map[string]any{"since": float64(2), "deprecated": nil}
	if err := rpcRevisionGate(changed); err != nil {
		t.Fatalf("additive revision refused: %v", err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*rpcContractState)
		want   []string
	}{
		{"unbumped change", func(state *rpcContractState) { state.Current.Digest = "two" },
			[]string{"differs from released revision 1; vocabulary.json revision must be 2, not 1"}},
		{"bump without change", func(state *rpcContractState) { state.Current.Vocabulary.Revision = 2 },
			[]string{"equals released revision 1; vocabulary.json revision must be 1, not 2"}},
		{"mutated snapshot", func(state *rpcContractState) {
			state.Snapshots[1] = rpcContractSnapshot{Digest: "edited", Vocabulary: state.Snapshots[1].Vocabulary}
		},
			[]string{"released revision 1 is immutable"}},
		{"unpinned snapshot", func(state *rpcContractState) { state.Snapshots[2] = state.Snapshots[1] },
			[]string{"snapshot r2 is not pinned"}},
		{"stale freeze", func(state *rpcContractState) { state.Published = "1.1.0" },
			[]string{"published release 1.1.0 has no frozen Yard RPC contract"}},
		// Independent refusals are all reported, not only the first.
		{"removed, rewritten and reused", func(state *rpcContractState) {
			state.Current.Digest = "two"
			sections := state.Current.Vocabulary.Sections
			delete(sections["methods"], "system.ping")
			sections["errorCodes"]["internal"]["since"] = float64(2)
			sections["events"]["snapshot.ready"]["group"] = "other"
			sections["capabilities"]["ping"]["sessions"] = []any{"owner-services"}
			sections["capabilities"]["ping"]["deprecated"] = float64(1)
			sections["capabilities"]["fresh"] = map[string]any{"since": float64(1)}
		}, []string{
			"methods system.ping of revision 1 was removed or renamed",
			"errorCodes internal: since 1 of revision 1 changed to 2",
			"events snapshot.ready: group <nil> of revision 1 changed to other",
			"capabilities ping: sessions [workspace] of revision 1 changed to [owner-services]",
			"capabilities ping: deprecated 1 must be a revision after released revision 1",
			"capabilities fresh is new after revision 1 but declares since 1",
			"vocabulary.json revision must be 2, not 1",
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := released()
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
		})
	}
	// A deprecation, once released, is never rewritten.
	state := changed
	state.Manifest.Revisions["2"], state.Manifest.Releases["1.1.0"], state.Published = "two", 2, "1.1.0"
	state.Snapshots[2] = state.Current
	state.Current = rpcContractSnapshot{Digest: "three", Vocabulary: vocabulary(3, map[string]map[string]any{
		"ping": {"since": float64(1), "sessions": []any{"workspace"}, "deprecated": nil}, "ping-v2": {"since": float64(2), "deprecated": nil},
	})}
	if err := rpcRevisionGate(state); err == nil || !strings.Contains(err.Error(), "capabilities ping: deprecated 2 of revision 2 changed to <nil>") {
		t.Fatalf("rewritten deprecation: %v", err)
	}
}

func TestYardRPCUnknownFieldsAreOnlyDroppedWhereSchemasAreClosed(t *testing.T) {
	compiler := jsonschema.NewCompiler()
	document, err := jsonschema.UnmarshalJSON(strings.NewReader(`{"oneOf": [
		{"type": "object", "properties": {"kind": {"const": "a"}, "inner": {"type": "object", "properties": {"x": {}}, "additionalProperties": false}}, "required": ["kind"], "additionalProperties": false},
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
		`{"kind":"a","added":1,"inner":{"x":1,"added":2}}`: `{"inner":{"x":1},"kind":"a"}`,
		`{"kind":"b","y":1,"added":1}`:                     `{"added":1,"kind":"b","y":1}`, // a real type change stays invalid
	} {
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(withoutUnknownRPCFields(schema, value))
		if string(got) != want {
			t.Errorf("%s: got %s want %s", input, got, want)
		}
	}
}
