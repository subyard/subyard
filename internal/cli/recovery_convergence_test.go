package cli

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/guestconfig"
	"github.com/Subyard/Subyard/internal/releasegate"
)

// recoveryWorld is a fixture host: a yard gate, an installed-source
// prerequisite and one yard's guest files. Each command and each operator
// step has a pure effect on it, so following the advice that the production
// renderers print, from any entry point, must reach readiness or a named
// terminal step.
type recoveryWorld struct {
	yards     map[string]releasegate.YardState
	everyYard bool
	source    string // a refused source predicate
	files     string // "changed", "unreadable", "unowned-invalid" or "unassessed" in filesYard
	filesYard string
}

func (world recoveryWorld) clone() recoveryWorld {
	world.yards = maps.Clone(world.yards)
	return world
}

func (world recoveryWorld) gate() releasegate.Gate {
	gate := releasegate.Gate{Yards: map[string]*releasegate.YardState{}, EveryYard: world.everyYard}
	for _, name := range slices.Sorted(maps.Keys(world.yards)) {
		state := world.yards[name]
		if state.Failed || state.Drift || state.Pending || state.Config || state.Unreachable {
			gate.Yards[name] = &state
			gate.Order = append(gate.Order, name)
		}
	}
	// Readiness sees the files yard through the one convergence check.
	if !world.filesConverged() {
		if _, found := gate.Yards[world.filesYard]; !found {
			gate.Yards[world.filesYard] = &releasegate.YardState{}
			gate.Order = append(gate.Order, world.filesYard)
			slices.Sort(gate.Order)
		}
		gate.Yards[world.filesYard].Drift = true
	}
	if world.source != "" && slices.ContainsFunc(gate.Order, func(name string) bool { return gate.State(name).RepairOnly() }) {
		gate.Source = &releasegate.SourceRefusal{Predicate: world.source}
	}
	return gate
}

// file is the guest observation of the files yard's one config file: a
// changed file differs from its desired bytes.
func (world recoveryWorld) file() guestconfig.File {
	file := guestconfig.File{Label: "agent", Destination: "/home/dev/.config/agent.md", Token: guestconfig.PayloadToken([]byte("desired\n")), Converged: true}
	switch world.files {
	case "changed":
		file.Token, file.Converged = "sha256:"+strings.Repeat("a", 64), false
	case "unreadable":
		file.Token, file.Converged = guestconfig.TokenUnreadable, false
	case "unowned-invalid", "unassessed":
		file.Token, file.Converged, file.Problem = "", false, guestconfig.Problem(world.files)
	}
	return file
}

// filesConverged is the production state that init, config status and
// release readiness share.
func (world recoveryWorld) filesConverged() bool { return world.file().State() == "converged" }

// refresh is the real effect of init or config apply on the files yard: a
// changed file is written over its fresh observation, any other is refused.
func (world *recoveryWorld) refresh() {
	if world.files == "changed" {
		world.files = ""
	}
}

func (world recoveryWorld) ready() bool {
	return len(world.gate().Order) == 0
}

// entry renders the one next step an entry point prints, through its
// production renderer, and the yard it advises on.
type recoveryEntry struct {
	attempted domain.Action
	render    func(world recoveryWorld, attempted domain.Action) (string, string)
}

func gateEntry(render func(gate releasegate.Gate, yard string, attempted domain.Action) string) func(recoveryWorld, domain.Action) (string, string) {
	return func(world recoveryWorld, attempted domain.Action) (string, string) {
		gate := world.gate()
		// A refused refresh of the files yard names its files and next step.
		files := []guestconfig.File{world.file()}
		if attempted.Verb == domain.VerbConfigApply && attempted.Yard == world.filesYard && !world.filesConverged() {
			// The writer refuses a file the guest changed since the plan.
			written := world.file()
			if world.files == "changed" {
				written.Problem = guestconfig.ProblemChanged
			}
			cause := domain.CollectRefusals(guestconfig.Refusals(world.filesYard, []guestconfig.File{written})...)
			_, next := (&CLI{}).settingsService().ApplyFailure(settings.Assessment{Target: settings.Target{Name: world.filesYard}}, cause).(settings.ApplyRefusal).ActivationDiagnostic()
			return world.filesYard, next
		}
		// config status names the files a refresh refuses, with their step.
		if attempted.Verb == domain.VerbConfigStatus && attempted.Yard == world.filesYard {
			if lines := configFileAttention(settings.Assessment{Target: settings.Target{Name: world.filesYard}, Files: files}); len(lines) != 0 {
				return world.filesYard, lastNext(lines[0])
			}
		}
		yard := gate.Order[0]
		return yard, render(gate, yard, attempted)
	}
}

func lastNext(text string) string {
	index := strings.LastIndex(text, "next: ")
	if index < 0 {
		return ""
	}
	line, _, _ := strings.Cut(text[index+len("next: "):], "\n")
	return strings.TrimSuffix(line, ", then repeat this setting")
}

var recoveryEntries = map[string]recoveryEntry{
	"status": {render: gateEntry(func(gate releasegate.Gate, yard string, _ domain.Action) string {
		var output bytes.Buffer
		(&CLI{options: Options{Stdout: &output}}).printYardAttention(gate, yard)
		return lastNext(output.String())
	})},
	"refusal": {render: gateEntry(func(gate releasegate.Gate, yard string, _ domain.Action) string {
		return lastNext(releasegate.RepairRefusal(yard, gate))
	})},
	"rpc": {render: gateEntry(func(gate releasegate.Gate, yard string, attempted domain.Action) string {
		return gate.Step(yard, attempted)
	})},
	"init": {attempted: domain.Action{Verb: domain.VerbInit, Yard: "named"},
		render: gateEntry(func(gate releasegate.Gate, yard string, attempted domain.Action) string {
			return gate.Step(yard, attempted)
		})},
	"config apply": {attempted: domain.Action{Verb: domain.VerbConfigApply, Yard: "named"},
		render: gateEntry(func(gate releasegate.Gate, yard string, attempted domain.Action) string {
			return gate.Step(yard, attempted)
		})},
	"sync": {attempted: domain.Action{Verb: domain.VerbConfigApply, Yard: "default"},
		render: gateEntry(func(gate releasegate.Gate, yard string, _ domain.Action) string {
			return gate.Step(yard, domain.Action{Verb: domain.VerbConfigApply, Yard: yard})
		})},
	"migrate": {attempted: domain.Action{Verb: domain.VerbMigrate},
		render: gateEntry(func(gate releasegate.Gate, yard string, attempted domain.Action) string {
			return gate.Step(yard, attempted)
		})},
	"migrate --check": {attempted: domain.Action{Verb: domain.VerbMigrateCheck},
		render: gateEntry(func(gate releasegate.Gate, yard string, attempted domain.Action) string {
			return gate.Step(yard, attempted)
		})},
}

// parseStep reads the command of a printed step: a bare command, a command
// with its named cause, an owner's "run" form, or an operator step followed
// by a command. operator reports a step the operator does before it.
func parseStep(text string) (action domain.Action, operator, ok bool) {
	if parsed, err := domain.ParseAction(text); err == nil {
		return parsed, false, true
	}
	if before, _, found := strings.Cut(text, " ("); found {
		if parsed, err := domain.ParseAction(before); err == nil {
			return parsed, false, true
		}
	}
	for _, separator := range []string{"; then run ", ", then run ", ", then "} {
		if _, after, found := strings.Cut(text, separator); found {
			if parsed, _, retry := domain.ParseRetry("run " + strings.TrimPrefix(after, "run ")); retry {
				return parsed, true, true
			}
		}
	}
	if parsed, _, retry := domain.ParseRetry(text); retry {
		return parsed, false, true
	}
	return domain.Action{}, false, false
}

// operatorStep is what the operator does for a printed prerequisite.
func (world *recoveryWorld) operatorStep(text string) {
	switch {
	case strings.Contains(text, "correct the yard's configuration"):
		for name, state := range world.yards {
			state.Config = false
			world.yards[name] = state
		}
		world.everyYard = false
	case strings.Contains(text, "replace it with a regular file"), strings.Contains(text, "correct or remove it in the yard"):
		world.files = "changed" // replaced, so the next apply plans again
	}
}

func (world *recoveryWorld) apply(action domain.Action) {
	state := world.yards[action.Yard]
	switch action.Verb {
	case domain.VerbUpdate:
		switch world.source {
		case "release-options", "journal-absent", "recovery-history", "source-proof", "proof-transaction", "proof-artifact":
			world.source = ""
		}
	case domain.VerbMigrate:
		switch world.source {
		case "journal-not-complete", "pending-publication", "pending-archive":
			world.source = ""
		}
	case domain.VerbStopForce:
		state.Unreachable, state.Failed = false, true // stopped, not converged until started
	case domain.VerbStart:
		state.Failed = false
	case domain.VerbInit:
		// Init plans for itself on a running, stopped or uninitialized yard.
		state.Failed, state.Drift, state.Pending = false, false, false
		if action.Yard == world.filesYard {
			world.refresh()
		}
	case domain.VerbConfigApply:
		state.Drift = false
		if action.Yard == world.filesYard {
			world.refresh()
		}
	case domain.VerbIntegrationStatus:
		state.Pending, state.Retry = false, "" // the owner's resume finished
	}
	if action.Yard != "" {
		world.yards[action.Yard] = state
	}
}

func TestRecoveryAdviceConvergesFromEveryEntryPoint(t *testing.T) {
	worlds := map[string]recoveryWorld{
		"completed successor with drift":          {yards: map[string]releasegate.YardState{"default": {Drift: true}, "named": {Drift: true}}},
		"failed peer":                             {yards: map[string]releasegate.YardState{"named": {Failed: true}}},
		"default configuration invalid":           {yards: map[string]releasegate.YardState{"default": {Config: true}, "named": {Drift: true}}, everyYard: true},
		"unreachable guest agent":                 {yards: map[string]releasegate.YardState{"named": {Unreachable: true}}},
		"pending owner retry":                     {yards: map[string]releasegate.YardState{"named": {Pending: true, Retry: "run yard -Y named integration status"}}},
		"pending owner retry in prose":            {yards: map[string]releasegate.YardState{"named": {Pending: true, Retry: "restore the settings, then run yard -Y named integration status"}}},
		"stopped uninitialized yard":              {yards: map[string]releasegate.YardState{"named": {Failed: true, Drift: true}}},
		"stopped mid-batch then drift":            {yards: map[string]releasegate.YardState{"a": {Drift: true}, "b": {Failed: true}}},
		"file changed after plan":                 {files: "changed", filesYard: "named", yards: map[string]releasegate.YardState{}},
		"unreadable peer file":                    {files: "unreadable", filesYard: "named", yards: map[string]releasegate.YardState{}},
		"unowned invalid peer file":               {files: "unowned-invalid", filesYard: "named", yards: map[string]releasegate.YardState{}},
		"unassessed peer file":                    {files: "unassessed", filesYard: "named", yards: map[string]releasegate.YardState{}},
		"ready":                                   {yards: map[string]releasegate.YardState{}},
		"wrong tooling":                           {yards: map[string]releasegate.YardState{"named": {Drift: true}}, source: "tooling-dir"},
		"unreadable store":                        {yards: map[string]releasegate.YardState{"named": {Drift: true}}, source: "store"},
		"pending owner retry outside the grammar": {yards: map[string]releasegate.YardState{"named": {Pending: true, Retry: "run yard update for a fresh plan and confirmation"}}},
	}
	for _, predicate := range []string{"release-options", "journal-absent", "journal-not-complete", "pending-publication", "pending-archive", "recovery-history", "source-proof", "proof-transaction", "proof-artifact"} {
		worlds["source "+predicate] = recoveryWorld{yards: map[string]releasegate.YardState{"named": {Drift: true}}, source: predicate}
	}
	// Only these steps may leave the world unready: each names what the
	// operator must do, and none is a command the gate would refuse.
	terminal := map[string]string{
		"wrong tooling":                           "run it with the installed yard command; failed: tooling-dir",
		"unreadable store":                        "failed: store",
		"pending owner retry outside the grammar": "run yard update for a fresh plan and confirmation",
		// Nothing the operator does is known to help a file no observation
		// assesses; the step is only a retry.
		"unassessed peer file": "run yard -Y named config apply",
	}
	for name, initial := range worlds {
		for entryName, entry := range recoveryEntries {
			t.Run(name+"/"+entryName, func(t *testing.T) {
				world, attempted, seen := initial.clone(), entry.attempted, map[string]bool{}
				for hop := 0; !world.ready(); hop++ {
					if hop == 8 {
						t.Fatalf("no convergence in 8 hops: %#v", world)
					}
					// The entry point prints the first step; each command run
					// after it prints the next one, knowing what it attempted.
					render := entry.render
					if hop != 0 {
						render = recoveryEntries["rpc"].render
						if attempted.Verb == domain.VerbConfigApply {
							render = recoveryEntries["config apply"].render
						}
					}
					yard, text := render(world, attempted)
					if strings.Contains(text, "\n") || text == "" {
						t.Fatalf("not one next step for %s: %q", yard, text)
					}
					action, operator, ok := parseStep(text)
					if !ok || action == attempted && action.Verb != domain.VerbConfigApply {
						// After the read-only check, a source finding names its
						// failed predicate as the operator's to resolve.
						inspected := attempted.Verb == domain.VerbMigrateCheck && strings.Contains(text, "; failed: ")
						if want := terminal[name]; !inspected && (want == "" || !strings.Contains(text, want)) {
							t.Fatalf("%s: no admitted step at %s: %q after %#v", name, yard, text, attempted)
						}
						return
					}
					if operator {
						world.operatorStep(text)
					}
					if !world.gate().Admits(action) {
						t.Fatalf("advised %q is not admitted", text)
					}
					key := fmt.Sprintf("%#v|%#v", world, action)
					// A terminal retry repeats without changing the world.
					if want := terminal[name]; seen[key] && want != "" && strings.Contains(text, want) {
						return
					}
					if seen[key] {
						t.Fatalf("repeated state and action: %q in %#v", text, world)
					}
					seen[key] = true
					world.apply(action)
					attempted = action
				}
			})
		}
	}
}

// A refused installed source names its predicate and the command that makes
// it hold, at every entry point; no repair is advised behind it.
func TestSourceRefusalNamesItsPredicateAndRemedy(t *testing.T) {
	for predicate, want := range map[string]string{
		"proof-transaction":   "yard update (the installed release source belongs to another transaction; failed: proof-transaction",
		"pending-publication": "yard migrate (finish the pending protected publication with its sealed owner before source repair; failed: pending-publication",
		"journal-absent":      "yard update (",
		"tooling-dir":         "run it with the installed yard command; failed: tooling-dir",
	} {
		gate := recoveryWorld{yards: map[string]releasegate.YardState{"named": {Drift: true}}, source: predicate}.gate()
		refusal, step := releasegate.RepairRefusal("named", gate), gate.Step("named", domain.Action{})
		if !strings.Contains(step, want) || !strings.Contains(refusal, "next: "+step) || strings.Contains(step, "init") {
			t.Fatalf("%s: refusal %q, step %q", predicate, refusal, step)
		}
		if gate.Admits(domain.Action{Verb: domain.VerbInit, Yard: "named"}) || gate.Admits(domain.Action{Verb: domain.VerbConfigApply, Yard: "named"}) {
			t.Fatalf("%s: a repair was admitted with a refused installed source", predicate)
		}
	}
	if text := (releasegate.SourceRefusal{Predicate: "proof-artifact"}).Error(); !strings.Contains(text, "failed: proof-artifact; next: yard update") {
		t.Fatalf("refusal text %q", text)
	}
}
