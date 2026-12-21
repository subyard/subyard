package cli

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/releasegate"

	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

// The verdict table is the gate's contract. Columns are the selected yard's
// state, then another yard's: o open, p pending findings only, r limited to
// repair. Cells: ok, refuse, repair (admitted as the selected yard's repair),
// skip (an optional action left out), repair+skip.
func TestVerdictTable(t *testing.T) {
	other := "other"
	subjects := []struct {
		name    string
		subject releasegate.Subject
	}{
		{"undeclared", releasegate.Subject{}},
		{"selected writer", releasegate.Subject{Declared: true}},
		{"selected writer kept by pending", releasegate.Subject{Declared: true, Pending: true}},
		{"plain init", initSubject(initArguments{mode: initReconcile})},
		{"init --configs", initSubject(initArguments{mode: initConfigs})},
		{"local yard setting", configAuthoringSubject("selected", []configAuthoringRequest{{scope: "yard"}})},
		{"local host setting", configAuthoringSubject("selected", []configAuthoringRequest{{scope: "host"}})},
		{"Git setting", configAuthoringSubject("selected", []configAuthoringRequest{{scope: "yard", git: true}})},
		{"link to another yard", releasegate.Subject{Declared: true, Host: true, Pending: true, Acts: []releasegate.YardAction{{Yard: other}}}},
		{"link from the selected yard", releasegate.Subject{Declared: true, Host: true, Pending: true, Acts: []releasegate.YardAction{{Yard: "selected"}, {Yard: other}}}},
		{"policy change of another yard", releasegate.Subject{Declared: true, Host: true, Pending: true, Acts: []releasegate.YardAction{{Yard: other, RefusePending: true}}}},
		{"apply --all-local", releasegate.Subject{Declared: true, Member: releasegate.MemberConfig, Acts: []releasegate.YardAction{{Yard: other, Optional: true}}}},
		{"sync writing another yard", configSyncSubject([]string{"yards/other/config.env"}, nil)},
		{"sync refreshing another yard", configSyncSubject([]string{"yards/selected/config.env"}, []string{"other"})},
	}
	columns := []string{"oo", "op", "or", "po", "pp", "pr", "ro", "rp", "rr"}
	want := map[string][]string{
		"undeclared":                      {"ok", "refuse", "refuse", "refuse", "refuse", "refuse", "refuse", "refuse", "refuse"},
		"selected writer":                 {"ok", "ok", "ok", "refuse", "refuse", "refuse", "refuse", "refuse", "refuse"},
		"selected writer kept by pending": {"ok", "ok", "ok", "ok", "ok", "ok", "refuse", "refuse", "refuse"},
		"plain init":                      {"ok", "ok", "ok", "ok", "ok", "ok", "repair", "repair", "repair"},
		"init --configs":                  {"ok", "ok", "ok", "refuse", "refuse", "refuse", "refuse", "refuse", "refuse"},
		"local yard setting":              {"ok", "ok", "ok", "refuse", "refuse", "refuse", "repair", "repair", "repair"},
		"local host setting":              {"ok", "refuse", "ok", "refuse", "refuse", "refuse", "repair", "refuse", "repair"},
		"Git setting":                     {"ok", "refuse", "refuse", "refuse", "refuse", "refuse", "refuse", "refuse", "refuse"},
		"link to another yard":            {"ok", "ok", "refuse", "ok", "ok", "refuse", "ok", "ok", "refuse"},
		"link from the selected yard":     {"ok", "ok", "refuse", "ok", "ok", "refuse", "refuse", "refuse", "refuse"},
		"policy change of another yard":   {"ok", "refuse", "refuse", "ok", "refuse", "refuse", "ok", "refuse", "refuse"},
		"apply --all-local":               {"ok", "skip", "skip", "refuse", "refuse", "refuse", "repair", "repair+skip", "repair+skip"},
		"sync writing another yard":       {"ok", "refuse", "ok", "refuse", "refuse", "refuse", "repair", "refuse", "repair"},
		"sync refreshing another yard":    {"ok", "refuse", "refuse", "refuse", "refuse", "refuse", "repair", "refuse", "refuse"},
	}
	state := func(code byte) *releasegate.YardState {
		switch code {
		case 'p':
			return &releasegate.YardState{Pending: true}
		case 'r':
			return &releasegate.YardState{Failed: true}
		}
		return nil
	}
	for _, row := range subjects {
		expected, ok := want[row.name]
		if !ok || len(expected) != len(columns) {
			t.Fatalf("row %q has no complete expectation", row.name)
		}
		for index, column := range columns {
			gate := releasegate.Gate{Yards: map[string]*releasegate.YardState{}}
			for _, yard := range []struct {
				name string
				code byte
			}{{"selected", column[0]}, {other, column[1]}} {
				if found := state(yard.code); found != nil {
					gate.Yards[yard.name] = found
					gate.Order = append(gate.Order, yard.name)
				}
			}
			sort.Strings(gate.Order)
			verdict := gate.Verdict("selected", row.subject)
			got := "ok"
			switch {
			case len(verdict.Refusals) != 0:
				got = "refuse"
			case verdict.Repair && len(verdict.Skip) != 0:
				got = "repair+skip"
			case verdict.Repair:
				got = "repair"
			case len(verdict.Skip) != 0:
				got = "skip"
			}
			if got != expected[index] {
				t.Errorf("%s with %s: %s, want %s (%v)", row.name, column, got, expected[index], verdict.Err())
			}
		}
	}
	// Every kind of repair finding gates alike.
	for _, finding := range []releasegate.YardState{{Drift: true}, {Failed: true}, {Config: true}, {Unreachable: true}} {
		gate := releasegate.Gate{Yards: map[string]*releasegate.YardState{"selected": &finding}, Order: []string{"selected"}}
		if verdict := gate.Verdict("selected", initSubject(initArguments{mode: initReconcile})); !verdict.Repair || verdict.Err() != nil {
			t.Errorf("finding %+v is not repaired by init: %v", finding, verdict.Err())
		}
		if verdict := gate.Verdict("selected", releasegate.Subject{Declared: true}); verdict.Err() == nil {
			t.Errorf("finding %+v admits a non-repair", finding)
		}
	}
	// Refusals come in a stable order: selected, written yards, then acted-on yards.
	gate := releasegate.Gate{Yards: map[string]*releasegate.YardState{"selected": {Failed: true}, "a": {Pending: true}, "b": {Failed: true}}, Order: []string{"a", "b", "selected"}}
	verdict := gate.Verdict("selected", releasegate.Subject{Declared: true, Scope: releasegate.ScopeNamed, Named: []string{"a"}, Acts: []releasegate.YardAction{{Yard: "b"}}})
	if len(verdict.Refusals) != 3 || !strings.Contains(verdict.Refusals[0].Error(), "yard selected") ||
		!strings.Contains(verdict.Refusals[1].Error(), "yard a") || !strings.Contains(verdict.Refusals[2].Error(), "yard b") {
		t.Fatalf("refusal order: %v", verdict.Err())
	}
}

// goldenPrepared fixes, per mutating command, whether it runs as a prepared command.
var goldenPrepared = map[string]bool{
	"network": true, "init": true, "start": true, "stop": true, "cleanup": true, "keys": true, "rename": false,
	"ssh-agent": false, "shell": false, "provision": true, "service": true, "test-vms": true, "teardown": true,
	"sync": true, "bind": true, "clone": true, "code": true, "codex": true, "export": true, "remove": true,
	"up": true, "down": true, "host": true, "remote": true, "update": true, "migrate": true, "integration": true,
	"profile": true, "config": true, "rpc": false, "svc": false, "_authorize": false, "_state": false,
	"_project-state": false, "_migrate": false, "_release-transition": false, "_vm-start-policy": false,
	"_keys-exchange": true, "_keys-auto-sync": true, "_keys-init": true,
}

// Every mutating registry command, verb and option has a Spec. The test fixes
// whether the command is prepared, and checks that admission classifies each
// verb and option shape, and the repair member its handler's own parser
// declares, as the Spec does.
func TestGoldenCommandTable(t *testing.T) {
	manifest := shippedManifest(t)
	if err := manifest.Specs(true); err != nil {
		t.Fatal(err)
	}
	program := &CLI{}
	for _, definition := range manifest.Commands() {
		if definition.Effect != command.EffectMutate {
			continue
		}
		golden, ok := command.SpecOf(definition.Name)
		if !ok {
			t.Errorf("mutating command %q has no spec", definition.Name)
			continue
		}
		prepared := coreBehavior(definition.Family).prepare != nil
		if want, known := goldenPrepared[definition.Name]; !known || prepared != want {
			t.Errorf("%s prepared=%t, golden %t", definition.Name, prepared, want)
		}
		for verb, class := range golden.Verbs {
			base := []string{}
			if verb != "" {
				base = append(base, verb)
			}
			base = append(base, completeArguments(definition.Name, verb)...)
			admission := program.admitArguments(definition, true, resource.Definition{}, false, base, false)
			if class == command.VerbEarly {
				if admission.early == grammar.EarlyNone {
					t.Errorf("%s %s is not dispatched before the gate", definition.Name, verb)
				}
				continue
			}
			if admission.readOnly != (class == command.VerbRead) {
				t.Errorf("%s %s read-only=%t, golden %s", definition.Name, verb, admission.readOnly, class)
			}
			if class != command.VerbRead && class != command.VerbWrite {
				subject := program.provisionalSubject(gateRequest{family: definition.Family, name: definition.Name, arguments: base})
				if subject.Member.String() != class && !strings.HasPrefix(subject.Member.String(), class+" ") {
					t.Errorf("%s %s member %q, golden %q", definition.Name, verb, subject.Member, class)
				}
			}
			// A value is never an option: each value-taking option followed by a
			// flag-like value classifies as the option with a plain value.
			for option, optionClass := range golden.Options {
				if optionClass != command.OptionValue {
					continue
				}
				plain := program.admitArguments(definition, true, resource.Definition{}, false, append(slices.Clone(base), option, "value"), false).readOnly
				for _, value := range []string{"--check", "--yes", "--git", "--json"} {
					shape := append(slices.Clone(base), option, value)
					if got := program.admitArguments(definition, true, resource.Definition{}, false, shape, false).readOnly; got != plain {
						t.Errorf("%s %v read-only=%t, with a plain value %t", definition.Name, shape, got, plain)
					}
				}
			}
		}
	}
}

// completeArguments completes a verb so its handler's parser accepts it.
func completeArguments(name, verb string) []string {
	switch name + " " + verb {
	case "network link", "network unlink":
		return []string{"default", "named"}
	case "ssh-agent unlock":
		return []string{"--key", "/tmp/key", "--ttl", "1h"}
	case "profile status", "profile enable", "profile disable", "profile setup":
		return []string{"sample"}
	case "integration enable", "integration disable":
		return []string{"codex"}
	}
	if name != "config" {
		return nil
	}
	switch verb {
	case "set":
		return []string{"SSH_PORT", "2230", "--scope", "yard", "--local"}
	case "unset", "edit":
		return []string{"SSH_PORT", "--scope", "yard", "--local"}
	case "import":
		return []string{"AGENT_codex_RULES", "/tmp/rules", "--scope", "yard", "--local"}
	}
	return nil
}

func shippedManifest(t *testing.T) command.Manifest {
	t.Helper()
	file, err := os.Open(filepath.Join(repositoryRoot(t), "config", "commands.registry"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	manifest, err := command.Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

// The admission of a prepared command is read only by the gate methods and
// Execute; the CLI's pre-dispatch admission only by the files that own
// admission: the invocation stages, the gate and the entry points that carry
// it to a child or a prepared command.
func TestAdmissionIsReadOnlyByTheGate(t *testing.T) {
	allowed := map[string][]string{
		"gateRecord":   {"yard_gate_verdict.go:gateAdmission", "yard_gate_verdict.go:gateSkipped", "cli.go:Handle"},
		"gateDeclared": {"yard_gate_verdict.go:setGateSubject", "yard_gate_verdict.go:gateSubject"},
		"gatePlanned":  {"yard_gate_verdict.go:bindGate", "cli.go:Handle"},
		"gateAdmitted": {"admission.go:admitReleaseGate", "admission.go:admitTeardownGate", "admission.go:admitTeardownInvocation", "admission.go:admitRPCOperation", "invocation.go:run", "invocation.go:internalEntry", "invocation.go:earlyStage", "invocation.go:gateStage", "invocation.go:scopeStage", "cli.go:Handle", "cli.go:runReleaseTransitionYardCommandIO", "registered_yard_migration.go:finishRegisteredInitMigrations", "yard_gate_verdict.go:gateAdmission", "yard_scoped_gate.go:guardEffects", "resource_commands.go:runResourceCommand"},
	}
	files, err := filepath.Glob(filepath.Join(repositoryRoot(t), "internal/cli/*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range parsed.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			site := filepath.Base(path) + ":" + function.Name.Name
			ast.Inspect(function.Body, func(node ast.Node) bool {
				selector, ok := node.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if sites, watched := allowed[selector.Sel.Name]; watched && !slices.Contains(sites, site) {
					t.Errorf("%s reads %s outside the gate", site, selector.Sel.Name)
				}
				return true
			})
		}
	}
}

// Every mutating family without a prepared command declares its gate subject
// by identity or names who decides its gate; a prepared family never does.
func TestNonPreparedMutatorsAreTheHandlersWithoutPrepare(t *testing.T) {
	for _, definition := range shippedManifest(t).Commands() {
		traits := definition.Family.Traits()
		_, declared := releasegate.FamilySubject(definition.Family)
		elsewhere := traits.Subject == command.SubjectElsewhere
		if definition.Effect == command.EffectMutate && !traits.Prepared && !declared && !elsewhere {
			t.Errorf("non-prepared mutator %s declares no gate subject", definition.Name)
		}
		if traits.Prepared && elsewhere {
			t.Errorf("%s is both prepared and admitted elsewhere", definition.Name)
		}
	}
}

// oracleExcluded are commands the host-free oracle cannot run: sessions,
// terminals, network downloads, project copies and internal protocols.
var oracleExcluded = []string{"rpc", "shell", "ssh-agent", "_authorize", "_state", "_project-state", "_migrate", "_release-transition",
	"_vm-start-policy", "_keys-exchange", "_keys-auto-sync", "_keys-init", "svc", "code", "codex", "up", "down", "sync", "bind", "clone", "remote", "update", "test-vms"}

// The differential oracle runs generated shapes of every mutating command on a
// ready release with recording fakes. A shape that reaches any effect was not
// admitted as read-only, and when it ran as a prepared command, that command
// declared its gate subject.
func TestDifferentialAdmissionOracle(t *testing.T) {
	if testing.Short() {
		t.Skip("runs every generated command shape")
	}
	harness := newRepairHarnessWith(t, func(yardFailureScenario, string) {})
	t.Chdir(harness.scenario.fixture.cli.options.RepositoryRoot)
	// The fixture registry carries every command the oracle runs.
	registry := filepath.Join(harness.scenario.fixture.cli.options.RepositoryRoot, "config", "commands.registry")
	present := map[string]bool{}
	for _, line := range strings.Split(string(mustReadConfigFixture(t, registry)), "\n") {
		if fields := strings.Split(line, "|"); len(fields) > 1 && !strings.HasPrefix(line, "#") {
			present[fields[0]] = true
			for _, alias := range strings.Split(fields[1], ",") {
				present[alias] = alias != ""
			}
		}
	}
	for _, line := range strings.Split(string(mustReadConfigFixture(t, filepath.Join(repositoryRoot(t), "config", "commands.registry"))), "\n") {
		fields := strings.Split(line, "|")
		if len(fields) < 2 || strings.HasPrefix(line, "#") || present[fields[0]] || fields[1] != "" && present[fields[1]] {
			continue
		}
		testkit.WriteFile(t, registry, append(mustReadConfigFixture(t, registry), line+"\n"...), 0o600)
	}
	var bound []*preparedCommand
	gateBindObserver = func(prepared *preparedCommand) {
		if prepared.gateAdmission() == nil {
			t.Errorf("Run reached binding for %s without an admission", prepared.Definition.Family)
		}
		bound = append(bound, prepared)
	}
	t.Cleanup(func() { gateBindObserver = nil })
	program := &CLI{}
	networkPolicy, _ := yardnetwork.Decode(nil)
	networkHost := &networkCLIHost{policy: networkPolicy, allowWrites: true, ready: true}
	snapshot := func() string {
		var digest strings.Builder
		for _, root := range []string{filepath.Join(harness.scenario.request.ConfigHome, "yards"), filepath.Join(harness.scenario.request.ConfigHome, "overrides")} {
			for _, path := range filesUnder(t, root) {
				digest.WriteString(path + "=" + string(mustReadConfigFixtureOrEmpty(path)) + "\n")
			}
		}
		return fmt.Sprintf("%d/%d/%s", harness.effects(), networkHost.writes, digest.String())
	}
	shapes, effective := 0, 0
	for _, definition := range shippedManifest(t).Commands() {
		golden, known := command.SpecOf(definition.Name)
		if definition.Effect != command.EffectMutate || !known || slices.Contains(oracleExcluded, definition.Name) {
			continue
		}
		verbs := slices.Clone(definition.Verbs)
		if len(verbs) == 0 {
			verbs = []string{""}
		}
		for _, verb := range verbs {
			base := []string{}
			if verb != "" {
				base = append(base, verb)
			}
			base = append(base, completeArguments(definition.Name, verb)...)
			generated := [][]string{base, append([]string{"--yes"}, base...), append(slices.Clone(base), "--yes")}
			for option, class := range golden.Options {
				switch class {
				case command.OptionValue:
					generated = append(generated, append(slices.Clone(base), option, "x"), append(slices.Clone(base), option+"=x"))
					for _, value := range []string{"--check", "--help", "--yes", "--git"} {
						generated = append(generated, append(slices.Clone(base), option, value))
					}
				default:
					generated = append(generated, append(slices.Clone(base), option))
				}
			}
			for _, shape := range generated {
				shapes++
				before := snapshot()
				bound = nil
				arguments := append([]string{"-Y", "default", definition.Name}, shape...)
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				var stdout, stderr bytes.Buffer
				options := harness.scenario.fixture.cli.options
				options.Arguments, options.Stdout, options.Stderr = arguments, &stdout, &stderr
				options.Prompt = confirmingPrompt{during: func() {}}
				options.Stdin = strings.NewReader("")
				options.AdapterRunner, options.InitPlatform = harness.adapter, harness.platform
				options.NetworkPolicy = &yardnetwork.Service{Host: networkHost, Lock: testNetworkPolicyLock{}}
				cli := mustNew(t, options)
				cli.nestedCommand = func(context.Context, []string, io.Writer) int { return 0 }
				cli.sourceBinding = harness.bindSources
				cli.Run(ctx)
				cancel()
				if strings.Contains(stderr.String(), "unknown command") {
					t.Fatalf("yard %s never reached its handler: %s", strings.Join(arguments, " "), stderr.String())
				}
				if snapshot() == before {
					continue
				}
				effective++
				t.Logf("effect: %s %s", definition.Name, strings.Join(shape, " "))
				if admission := program.admitArguments(definition, true, resource.Definition{}, false, shape, false); admission.readOnly {
					t.Errorf("yard %s reached an effect but was admitted as read-only", strings.Join(arguments, " "))
				}
				for _, prepared := range bound {
					if !prepared.gateSubject().Declared {
						t.Errorf("yard %s ran prepared %s without a declared gate subject", strings.Join(arguments, " "), prepared.Definition.Family)
					}
				}
			}
		}
	}
	// The oracle must observe effects to prove anything. In this host-free
	// fixture the lifecycle, init and local configuration writers reach theirs;
	// most other handlers stop at their own host checks.
	if shapes < 100 || effective < 8 {
		t.Fatalf("%d shapes generated, %d reached an effect", shapes, effective)
	}
	t.Logf("%d shapes, %d reached an effect", shapes, effective)
}

// --check makes a reader only where the handler's parser reads it as the
// flag: bare config sync and update, never as another option's value.
func TestCheckOptionIsReadByTheHandlersParser(t *testing.T) {
	manifest := shippedManifest(t)
	program := &CLI{}
	for _, test := range []struct {
		name      string
		arguments []string
		read      bool
	}{
		{"config", []string{"sync", "--check"}, true},
		{"config", []string{"sync", "push", "-m", "--check", "--yes"}, false},
		{"config", []string{"sync", "push", "--message", "--check"}, false},
		{"config", []string{"sync", "pull", "--check"}, false},
		{"config", []string{"sync", "-m", "--check"}, false},
		{"update", []string{"--check"}, true},
		{"update", []string{"--version", "--check"}, false},
		{"update", []string{"--runtime-root", "--check", "--yes"}, false},
	} {
		definition, ok := manifest.Lookup(test.name)
		if !ok {
			t.Fatal(test.name)
		}
		if got := program.admitArguments(definition, true, resource.Definition{}, false, test.arguments, false).readOnly; got != test.read {
			t.Errorf("%s %v read-only=%t, want %t", test.name, test.arguments, got, test.read)
		}
	}
}
