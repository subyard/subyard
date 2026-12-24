package releasegate

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/command"
)

// The verdict table is the gate's contract. Columns are the selected yard's
// state, then another yard's: o open, p pending findings only, r limited to
// repair. Cells: ok, refuse, repair (admitted as the selected yard's repair),
// skip (an optional action left out), repair+skip.
func TestVerdictTable(t *testing.T) {
	const other = "other"
	family := func(family command.Family) Subject {
		subject, declared := FamilySubject(family)
		if !declared {
			t.Fatalf("family %v declares no subject", family)
		}
		return subject
	}
	columns := []string{"oo", "op", "or", "po", "pp", "pr", "ro", "rp", "rr"}
	for _, row := range []struct {
		name    string
		subject Subject
		want    string
	}{
		{"undeclared", Subject{}, "ok refuse refuse refuse refuse refuse refuse refuse refuse"},
		{"selected writer", SelectedSubject(), "ok ok ok refuse refuse refuse refuse refuse refuse"},
		{"writer kept by pending", Subject{Declared: true, Pending: true}, "ok ok ok ok ok ok refuse refuse refuse"},
		{"plain init", InitSubject(false, false, true), "ok ok ok ok ok ok repair repair repair"},
		{"init --reset", InitSubject(true, false, false), "ok ok ok refuse refuse refuse repair repair repair"},
		{"partial init", InitSubject(false, true, false), "ok ok ok refuse refuse refuse refuse refuse refuse"},
		{"start", LifecycleSubject("start"), "ok ok ok ok ok ok repair repair repair"},
		{"disable verb", VerbSubject("disable", MemberProfileDisable), "ok ok ok refuse refuse refuse repair repair repair"},
		{"enable verb", VerbSubject("enable", MemberProfileDisable), "ok ok ok refuse refuse refuse refuse refuse refuse"},
		// The credential ledger belongs to the host: no yard's state closes it.
		{"keys", family(command.FamilyKeys), "ok ok ok ok ok ok ok ok ok"},
		{"shell", family(command.FamilyShell), "ok ok ok ok ok ok repair repair repair"},
		{"every yard's writer", Subject{Declared: true, Scope: ScopeEvery}, "ok refuse refuse refuse refuse refuse refuse refuse refuse"},
		{"named yard's configuration repair", Subject{Declared: true, Member: MemberConfig, Scope: ScopeNamed, Named: []string{other}}, "ok refuse ok refuse refuse refuse repair refuse repair"},
		{"link to another yard", Subject{Declared: true, Host: true, Pending: true, Acts: []YardAction{{Yard: other}}}, "ok ok refuse ok ok refuse ok ok refuse"},
		{"link from the selected yard", Subject{Declared: true, Host: true, Pending: true, Acts: []YardAction{{Yard: "selected"}, {Yard: other}}}, "ok ok refuse ok ok refuse refuse refuse refuse"},
		{"policy change of another yard", Subject{Declared: true, Host: true, Pending: true, Acts: []YardAction{{Yard: other, RefusePending: true}}}, "ok refuse refuse ok refuse refuse ok refuse refuse"},
		{"apply to every local yard", Subject{Declared: true, Member: MemberConfig, Acts: []YardAction{{Yard: other, Optional: true}}}, "ok skip skip refuse refuse refuse repair repair+skip repair+skip"},
	} {
		want := strings.Fields(row.want)
		if len(want) != len(columns) {
			t.Fatalf("row %q has no complete expectation", row.name)
		}
		for index, column := range columns {
			gate := Gate{Yards: map[string]*YardState{}}
			for yard, code := range map[string]byte{"selected": column[0], other: column[1]} {
				switch code {
				case 'p':
					gate.Yards[yard] = &YardState{Pending: true}
				case 'r':
					gate.Yards[yard] = &YardState{Failed: true}
				default:
					continue
				}
				gate.Order = append(gate.Order, yard)
			}
			slices.Sort(gate.Order)
			verdict := gate.Verdict("selected", row.subject)
			var got []string
			if verdict.Repair {
				got = append(got, "repair")
			}
			if len(verdict.Skip) != 0 {
				got = append(got, "skip")
			}
			cell := strings.Join(got, "+")
			if verdict.Err() != nil {
				cell = "refuse"
			} else if cell == "" {
				cell = "ok"
			}
			if cell != want[index] {
				t.Errorf("%s with %s: %s, want %s (%v)", row.name, column, cell, want[index], verdict.Err())
			}
		}
	}
}

func TestEveryRepairFindingGatesAlike(t *testing.T) {
	for _, finding := range []YardState{{Drift: true}, {Failed: true}, {Config: true}, {Unreachable: true}} {
		gate := Gate{Yards: map[string]*YardState{"selected": &finding}, Order: []string{"selected"}}
		if verdict := gate.Verdict("selected", InitSubject(false, false, true)); !verdict.Repair || verdict.Err() != nil {
			t.Errorf("finding %+v is not repaired by init: %v", finding, verdict.Err())
		}
		if verdict := gate.Verdict("selected", SelectedSubject()); verdict.Err() == nil {
			t.Errorf("finding %+v admits a non-repair", finding)
		}
		// A configuration refresh repairs drift and nothing else.
		refresh := HostSubject()
		refresh.Member, refresh.Acts = MemberConfig, []YardAction{{Yard: "selected", DriftOnly: true, RefusePending: true}}
		if verdict := gate.Verdict("selected", refresh); (verdict.Err() == nil) != finding.Drift {
			t.Errorf("finding %+v on a configuration refresh: %v", finding, verdict.Err())
		}
	}
}

// Refusals come in a stable order: the selected yard, written yards, then
// acted-on yards, each once.
func TestVerdictRefusesEachYardOnceInOrder(t *testing.T) {
	gate := Gate{Yards: map[string]*YardState{"selected": {Failed: true}, "a": {Pending: true}, "b": {Failed: true}}, Order: []string{"a", "b", "selected"}}
	verdict := gate.Verdict("selected", Subject{Declared: true, Scope: ScopeNamed, Named: []string{"a"}, Acts: []YardAction{{Yard: "b"}, {Yard: "a", RefusePending: true}}})
	var refusals Refusals
	if !errors.As(verdict.Err(), &refusals) || len(refusals) != 3 || !strings.Contains(refusals[0].Error(), "yard selected") ||
		!strings.Contains(refusals[1].Error(), "yard a") || !strings.Contains(refusals[2].Error(), "yard b") {
		t.Fatalf("refusal order: %v", verdict.Err())
	}
}

// A refusal always names its yard, why it is refused and the next command,
// also when the observation recorded no message.
func TestRepairRefusalNamesTheCause(t *testing.T) {
	for _, test := range []struct {
		name, yard string
		gate       Gate
		want       []string
	}{
		{"no recorded message", "work", Gate{Yards: map[string]*YardState{"work": {Failed: true}}, Order: []string{"work"}},
			[]string{"yard work needs repair: the release is active and complete, but this yard needs attention\n", "yard -Y work init"}},
		{"drift without a message", "work", Gate{Yards: map[string]*YardState{"work": {Drift: true}}, Order: []string{"work"}},
			[]string{"yard work needs repair: its release runtime is not repaired yet", "yard -Y work init"}},
		{"recorded messages", "work", Gate{Yards: map[string]*YardState{"work": {Failed: true, Messages: []string{"guest exec failed", "a", "b"}}}, Order: []string{"work"}},
			[]string{"yard work needs repair: guest exec failed (and 2 more; yard migrate --check)\n"}},
		{"invalid default configuration", "work", Gate{EveryYard: true, Yards: map[string]*YardState{"default": {Config: true}}, Order: []string{"default"}},
			[]string{"yard default needs repair: the default yard's configuration is invalid", "yard -Y default config validate"}},
		{"another yard's pending configuration", "work", Gate{Yards: map[string]*YardState{"other": {Pending: true, Retry: "run yard -Y other init"}}, Order: []string{"other"}},
			[]string{"a host or shared setting reaches yard other", "yard -Y other init, then repeat this setting"}},
	} {
		text := RepairRefusal(test.yard, test.gate)
		for _, want := range test.want {
			if !strings.Contains(text, want) {
				t.Errorf("%s: refusal lacks %q:\n%s", test.name, want, text)
			}
		}
	}
}
