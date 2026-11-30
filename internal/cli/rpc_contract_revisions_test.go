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
// revision, one line each; released revisions list their releases and are frozen in rN.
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
	Snapshots map[int]rpcContractSnapshot
	Current   rpcContractSnapshot
	Published string
}

var rpcVocabularySections = []string{"capabilities", "methods", "errorCodes", "events"}

// Revisions frozen before this gate existed keep the revision field they shipped with.
var rpcShippedRevisionLabels = map[int]int{2: 1}

const rpcPinCommand = "python3 dev/rpc-contract-revision.py pin"

// rpcRevisionGate reports every independent refusal of the contract revision rules.
func rpcRevisionGate(state rpcContractState) error {
	var refusals []error
	pinned := len(state.Manifest.Revisions)
	if state.Manifest.SchemaVersion != 1 {
		refusals = append(refusals, fmt.Errorf("revisions.json schemaVersion %d is not 1", state.Manifest.SchemaVersion))
	}
	type release struct {
		version  semver.Version
		revision int
	}
	var releases []release
	for revision := 1; revision <= pinned; revision++ {
		pin, ok := state.Manifest.Revisions[strconv.Itoa(revision)]
		snapshot, frozen := state.Snapshots[revision]
		switch {
		case !ok:
			refusals = append(refusals, fmt.Errorf("revisions.json must pin revisions 1..%d; revision %d is missing", pinned, revision))
			continue
		case len(pin.Releases) == 0:
			if revision < pinned {
				refusals = append(refusals, fmt.Errorf("revision %d is unreleased but not the latest pinned revision", revision))
			}
			if frozen {
				refusals = append(refusals, fmt.Errorf("unreleased revision %d has a frozen snapshot r%d", revision, revision))
			}
			continue
		case !frozen:
			refusals = append(refusals, fmt.Errorf("released revision %d has no frozen snapshot r%d", revision, revision))
		case snapshot.Digest != pin.SHA256:
			refusals = append(refusals, fmt.Errorf("released revision %d is immutable: snapshot r%d differs from its pinned digest", revision, revision))
		default:
			if shipped, legacy := rpcShippedRevisionLabels[revision]; snapshot.Vocabulary.Revision != revision && (!legacy || snapshot.Vocabulary.Revision != shipped) {
				refusals = append(refusals, fmt.Errorf("snapshot r%d declares revision %d", revision, snapshot.Vocabulary.Revision))
			}
			refusals = append(refusals, rpcVocabularyGrowth(snapshot.Vocabulary, state.Current.Vocabulary, revision, revision == rpcLatestReleased(state.Manifest))...)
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
	for revision := range state.Snapshots {
		if revision < 1 || revision > pinned {
			refusals = append(refusals, fmt.Errorf("snapshot r%d is not pinned in revisions.json", revision))
		}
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
	if !slices.ContainsFunc(releases, func(item release) bool { return item.version.String() == state.Published }) {
		refusals = append(refusals, fmt.Errorf("published release %s has no frozen Yard RPC contract; run python3 dev/rpc-contract-revision.py freeze", state.Published))
	}
	if len(releases) == 0 {
		refusals = append(refusals, errors.New("revisions.json lists no released revision"))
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

func rpcLatestReleased(manifest rpcContractManifest) int {
	latest := 0
	for key, pin := range manifest.Revisions {
		if revision, err := strconv.Atoi(key); err == nil && len(pin.Releases) > 0 && revision > latest {
			latest = revision
		}
	}
	return latest
}

// rpcVocabularyGrowth allows only additions after a released revision: names stay, entries keep
// their metadata, and a capability's deprecated changes once, from null to a later revision.
// Additions are judged once, against the latest released revision.
func rpcVocabularyGrowth(previous, current rpcVocabulary, revision int, latest bool) []error {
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
			} else if since, ok := now.(float64); latest && was == nil && now != nil && (!ok || since <= float64(revision)) {
				refusals = append(refusals, fmt.Errorf("capabilities %s: deprecated %v must be a revision after released revision %d", name, now, revision))
			}
		}
		for name, entry := range current.Sections[section] {
			if _, existed := previous.Sections[section][name]; existed || !latest {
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
	state.Current = readRPCSnapshot(t, filepath.Join(root, "api/yard-rpc/v1"))
	state.Snapshots = map[int]rpcContractSnapshot{}
	entries, err := os.ReadDir(revisions)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		match := regexp.MustCompile(`^r([1-9][0-9]*)$`).FindStringSubmatch(entry.Name())
		switch {
		case entry.Name() == "revisions.json" && entry.Type().IsRegular():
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
		base := filepath.Base(name)
		if _, err := os.Stat(filepath.Join(current, base)); err != nil {
			refusals = append(refusals, fmt.Errorf("%s of revision %d was removed", base, revision))
			continue
		}
		// Optional members are not in every fixture, so compare declared payload property names
		// too. The vocabulary manifest's own schema is covered by rpcVocabularyGrowth.
		if base == "vocabulary.schema.json" {
			continue
		}
		var before, after any
		readRPCJSON(t, name, &before)
		readRPCJSON(t, filepath.Join(current, base), &after)
		for _, drift := range rpcSchemaDrift(before, after) {
			refusals = append(refusals, fmt.Errorf("%s#%s of revision %d", base, drift, revision))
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

// rpcSchemaDrift compares the payload schema locations a released revision declares: declared
// property names stay, type, const, format and pattern stay equal, and enum and required only grow.
// Optional members are not in every fixture, so fixture validation alone would miss these.
func rpcSchemaDrift(before, after any) []string {
	nodes := func(document any) map[string]map[string]any {
		found := map[string]map[string]any{}
		var walk func(node any, pointer string)
		walk = func(node any, pointer string) {
			switch value := node.(type) {
			case map[string]any:
				found[pointer] = value
				for key, child := range value {
					walk(child, pointer+"/"+key)
				}
			case []any:
				for index, child := range value {
					walk(child, pointer+"/"+strconv.Itoa(index))
				}
			}
		}
		walk(document, "")
		return found
	}
	missing := func(before, after any) []string {
		var names []string
		for _, value := range before.([]any) {
			if list, ok := after.([]any); !ok || !slices.ContainsFunc(list, func(item any) bool { return reflect.DeepEqual(item, value) }) {
				names = append(names, fmt.Sprint(value))
			}
		}
		return names
	}
	var drift []string
	current := nodes(after)
	for pointer, node := range nodes(before) {
		now, ok := current[pointer]
		if !ok {
			continue // A removed location is reported where its property name was declared.
		}
		// Members of these maps are named subschemas, not keywords (a property may be named "type").
		if parent := pointer[strings.LastIndex(pointer, "/")+1:]; parent == "properties" || parent == "$defs" || parent == "patternProperties" {
			continue
		}
		if properties, ok := node["properties"].(map[string]any); ok {
			var names []string
			for name := range properties {
				if next, ok := now["properties"].(map[string]any); !ok || next[name] == nil {
					names = append(names, name)
				}
			}
			if len(names) > 0 {
				slices.Sort(names)
				drift = append(drift, fmt.Sprintf("%s: properties %s were removed or renamed", pointer, strings.Join(names, ", ")))
			}
		}
		for _, keyword := range []string{"type", "const", "format", "pattern"} {
			if value, ok := node[keyword]; ok && !reflect.DeepEqual(value, now[keyword]) {
				drift = append(drift, fmt.Sprintf("%s: %s %v changed to %v", pointer, keyword, value, now[keyword]))
			}
		}
		for _, keyword := range []string{"enum", "required"} {
			if _, ok := node[keyword].([]any); ok {
				if names := missing(node[keyword], now[keyword]); len(names) > 0 {
					drift = append(drift, fmt.Sprintf("%s: %s lost %s", pointer, keyword, strings.Join(names, ", ")))
				}
			}
		}
	}
	return drift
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
	// Revision 1 is released as 1.0.0 and current; revision 2 is pinned but unreleased.
	released := func() rpcContractState {
		return rpcContractState{
			Manifest: rpcContractManifest{SchemaVersion: 1, Revisions: map[string]rpcContractRevision{
				"1": {Releases: []string{"1.0.0"}, SHA256: "one"},
			}},
			Snapshots: map[int]rpcContractSnapshot{1: {Digest: "one", Vocabulary: vocabulary(1, map[string]map[string]any{
				"ping": {"since": float64(1), "sessions": []any{"workspace"}},
			})}},
			Current: rpcContractSnapshot{Digest: "one", Vocabulary: vocabulary(1, map[string]map[string]any{
				"ping": {"since": float64(1), "sessions": []any{"workspace"}, "deprecated": nil},
			})},
			Published: "1.0.0",
		}
	}
	open := func() rpcContractState {
		state := released()
		state.Manifest.Revisions["2"] = rpcContractRevision{SHA256: "two"}
		state.Current.Digest, state.Current.Vocabulary.Revision = "two", 2
		return state
	}
	if err := rpcRevisionGate(released()); err != nil {
		t.Fatalf("unchanged contract refused: %v", err)
	}
	additive := open()
	sections := additive.Current.Vocabulary.Sections
	sections["capabilities"]["ping"]["deprecated"] = float64(2)
	sections["capabilities"]["ping-v2"] = map[string]any{"since": float64(2), "deprecated": nil}
	sections["methods"]["system.describe"] = map[string]any{"capability": "ping-v2"}
	sections["errorCodes"]["busy"] = map[string]any{"since": float64(2)}
	if err := rpcRevisionGate(additive); err != nil {
		t.Fatalf("additive revision refused: %v", err)
	}
	for _, test := range []struct {
		name   string
		state  func() rpcContractState
		mutate func(*rpcContractState)
		want   []string
	}{
		{"released contract changed without a new revision", released, func(state *rpcContractState) { state.Current.Digest = "two" },
			[]string{"api/yard-rpc/v1 differs from the released contract of revision 1; run " + rpcPinCommand}},
		{"open revision not repinned", open, func(state *rpcContractState) { state.Current.Digest = "three" },
			[]string{"api/yard-rpc/v1 differs from the pin of revision 2"}},
		{"revision without a pin", released, func(state *rpcContractState) { state.Current.Vocabulary.Revision = 2 },
			[]string{"vocabulary.json revision 2 is not the latest pinned revision 1"}},
		{"released pin and snapshot rewritten", released, func(state *rpcContractState) {
			state.Snapshots[1] = rpcContractSnapshot{Digest: "edited", Vocabulary: state.Snapshots[1].Vocabulary}
		}, []string{"released revision 1 is immutable: snapshot r1 differs from its pinned digest"}},
		{"unpinned and unreleased snapshots", open, func(state *rpcContractState) {
			state.Snapshots[2], state.Snapshots[3] = state.Snapshots[1], state.Snapshots[1]
		}, []string{"unreleased revision 2 has a frozen snapshot r2", "snapshot r3 is not pinned in revisions.json"}},
		{"release moved to an older revision", open, func(state *rpcContractState) {
			state.Manifest.Revisions["1"] = rpcContractRevision{Releases: []string{"1.0.0", "1.2.0"}, SHA256: "one"}
			state.Manifest.Revisions["2"] = rpcContractRevision{Releases: []string{"1.0.0", "1.1.0"}, SHA256: "two"}
			state.Snapshots[2] = rpcContractSnapshot{Digest: "two", Vocabulary: state.Current.Vocabulary}
		}, []string{"release 1.0.0 is listed by revisions 1 and 2", "release 1.2.0 maps to revision 1, older than release 1.1.0"}},
		{"stale freeze", released, func(state *rpcContractState) { state.Published = "1.1.0" },
			[]string{"published release 1.1.0 has no frozen Yard RPC contract"}},
		// Independent refusals are all reported, not only the first.
		{"removed and rewritten", open, func(state *rpcContractState) {
			sections := state.Current.Vocabulary.Sections
			delete(sections["methods"], "system.ping")
			sections["errorCodes"]["internal"]["since"] = float64(2)
			sections["events"]["snapshot.ready"]["group"] = "other"
			sections["events"]["snapshot.ready"]["deprecated"] = float64(2)
			sections["capabilities"]["ping"]["sessions"] = []any{"owner-services"}
			sections["capabilities"]["ping"]["deprecated"] = float64(1)
			sections["capabilities"]["fresh"] = map[string]any{"since": float64(1)}
			sections["methods"]["system.fresh"] = map[string]any{"capability": "missing"}
		}, []string{
			"methods system.ping of revision 1 was removed or renamed",
			"errorCodes internal: since 1 of revision 1 changed to 2",
			"events snapshot.ready: group <nil> of revision 1 changed to other",
			"events snapshot.ready: deprecated <nil> of revision 1 changed to 2",
			"capabilities ping: sessions [workspace] of revision 1 changed to [owner-services]",
			"capabilities ping: deprecated 1 must be a revision after released revision 1",
			"capabilities fresh is new after revision 1 but declares since 1",
			"methods system.fresh binds undeclared capability missing",
		}},
		{"new method on a released capability", open, func(state *rpcContractState) {
			state.Current.Vocabulary.Sections["methods"]["system.extra"] = map[string]any{"capability": "ping"}
		}, []string{"methods system.extra is new after revision 1 but binds its capability ping; add a new capability"}},
		// A name cannot come back with another meaning: re-adding it rewrites the released entry.
		{"name reused", open, func(state *rpcContractState) {
			sections := state.Current.Vocabulary.Sections
			sections["methods"]["system.ping"] = map[string]any{"capability": "ping-v2"}
			sections["capabilities"]["ping-v2"] = map[string]any{"since": float64(2), "deprecated": nil}
		}, []string{"methods system.ping: capability ping of revision 1 changed to ping-v2"}},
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
	state.Manifest.Revisions["2"] = rpcContractRevision{Releases: []string{"1.1.0"}, SHA256: "two"}
	state.Manifest.Revisions["3"] = rpcContractRevision{SHA256: "three"}
	state.Snapshots[2], state.Published = additive.Current, "1.1.0"
	state.Current = rpcContractSnapshot{Digest: "three", Vocabulary: vocabulary(3, map[string]map[string]any{
		"ping": {"since": float64(1), "sessions": []any{"workspace"}, "deprecated": nil}, "ping-v2": {"since": float64(2), "deprecated": nil},
	})}
	state.Current.Vocabulary.Sections["methods"]["system.describe"] = map[string]any{"capability": "ping-v2"}
	state.Current.Vocabulary.Sections["errorCodes"]["busy"] = map[string]any{"since": float64(2)}
	if err := rpcRevisionGate(state); err == nil || !strings.Contains(err.Error(), "capabilities ping: deprecated 2 of revision 2 changed to <nil>") {
		t.Fatalf("rewritten deprecation: %v", err)
	}
}

func TestYardRPCSchemaDrift(t *testing.T) {
	parse := func(text string) any {
		var value any
		if err := json.Unmarshal([]byte(text), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	released := parse(`{"type": "object", "required": ["kind"], "properties": {
		"type": {"const": "status"}, "kind": {"enum": ["a", "b"]}, "ahead": {"type": "integer"}, "name": {"type": "string", "pattern": "^x"}}}`)
	if drift := rpcSchemaDrift(released, parse(`{"type": "object", "required": ["kind", "extra"], "properties": {
		"type": {"const": "status", "maxLength": 8}, "kind": {"enum": ["a", "b", "c"]}, "ahead": {"type": "integer", "minimum": 0},
		"name": {"type": "string", "pattern": "^x"}, "extra": {"type": "string"}}}`)); len(drift) != 0 {
		t.Fatalf("additive schema refused: %v", drift)
	}
	drift := rpcSchemaDrift(released, parse(`{"type": "object", "properties": {
		"type": {"const": "event"}, "kind": {"enum": ["a"]}, "ahead": {"type": "string"}}}`))
	slices.Sort(drift)
	want := []string{
		": properties name were removed or renamed",
		": required lost kind",
		"/properties/ahead: type integer changed to string",
		"/properties/kind: enum lost b",
		"/properties/type: const status changed to event",
	}
	slices.Sort(want)
	if !slices.Equal(drift, want) {
		t.Fatalf("drift:\n%v\nwant:\n%v", strings.Join(drift, "\n"), strings.Join(want, "\n"))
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
