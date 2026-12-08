package yardnetwork_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	. "github.com/Subyard/Subyard/internal/yardnetwork"
)

func TestParsePortAcceptsOnlyProtocolAndPort(t *testing.T) {
	for text, want := range map[string]bool{
		"tcp/22": true, "udp/53": true, "tcp/65535": true,
		"22": false, "tcp/0": false, "tcp/65536": false, "tcp/022": false, "sctp/22": false, "tcp/": false, "tcp/22/1": false,
	} {
		if _, _, err := ParsePort(text); (err == nil) != want {
			t.Errorf("ParsePort(%q) error=%v, want accepted=%t", text, err, want)
		}
	}
}

func TestStoredPairsLiveInTheirOwnKey(t *testing.T) {
	policy := Policy{Schema: SchemaVersion, Links: []Link{{A: "a", B: "b"}}, Pairs: []Pair{
		{From: "c", To: "a", Protocol: "tcp", Port: 22, Profile: "client"},
		{From: "a", To: "b", Protocol: "udp", Port: 53},
	}}
	content, pairs, _, err := EncodeStored(policy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "pairs") || !strings.Contains(string(pairs), `"profile":"client"`) {
		t.Fatalf("pairs not split from the policy key: %s | %s", content, pairs)
	}
	// An earlier release decodes the policy key strictly and must accept it.
	if _, err := Decode(content); err != nil {
		t.Fatal(err)
	}
	decoded, _, err := DecodeStored(content, pairs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(decoded.Pairs, []Pair{policy.Pairs[1], policy.Pairs[0]}) {
		t.Fatalf("pairs did not round-trip sorted: %+v", decoded.Pairs)
	}
	if content, pairs, _, err = EncodeStored(Policy{Schema: SchemaVersion}); err != nil || pairs != nil {
		t.Fatalf("a policy without pairs wrote a pairs key: %q %v", pairs, err)
	}
	for name, stored := range map[string]string{
		"duplicate":     `[{"from":"a","to":"b","protocol":"tcp","port":22},{"from":"a","to":"b","protocol":"tcp","port":22}]`,
		"self":          `[{"from":"a","to":"a","protocol":"tcp","port":22}]`,
		"port":          `[{"from":"a","to":"b","protocol":"tcp","port":0}]`,
		"unknown field": `[{"from":"a","to":"b","protocol":"tcp","port":22,"extra":1}]`,
	} {
		if _, _, err := DecodeStored(content, []byte(stored), nil); err == nil {
			t.Errorf("%s pairs accepted", name)
		}
	}
}

func pairRules(t *testing.T, plan Plan, name string) []Rule {
	t.Helper()
	for _, update := range plan.Updates {
		if update.Yard.Name == name {
			var rules []Rule
			for _, rule := range update.ACL.Ingress {
				if rule.Source != "" && rule.DestinationPort != "" && rule.Source != "10.80.0.1/32" {
					rules = append(rules, rule)
				}
			}
			return rules
		}
	}
	return nil
}

func TestPairAdmitsOnlyItsSourceOnItsPortAtTheTarget(t *testing.T) {
	h := newMemoryHost()
	s := memoryService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	h.Events = nil
	pair := &Pair{From: "a", To: "b", Protocol: "tcp", Port: 22}
	plan, err = s.Prepare(context.Background(), fixtureYards(h), Change{Pair: pair})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Updates) != 1 || plan.Updates[0].Yard.Name != "b" {
		t.Fatalf("a pair must update only its target: %+v", plan.Updates)
	}
	want := []Rule{{Action: "allow", State: "enabled", Source: "10.80.0.10/32", Protocol: "tcp", DestinationPort: "22"}}
	if got := pairRules(t, plan, "b"); !slices.Equal(got, want) {
		t.Fatalf("target ingress=%+v, want %+v", got, want)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	for _, event := range h.Events {
		if strings.HasSuffix(event, ":a") || strings.HasSuffix(event, ":c") {
			t.Fatalf("a pair restarted a yard other than its target: %v", h.Events)
		}
	}
	if !slices.Equal(h.Stored.Policy.Pairs, []Pair{*pair}) || h.Stored.Pairs == "" || strings.Contains(h.Stored.Content, "pairs") {
		t.Fatalf("pair not saved in its own key: %+v", h.Stored)
	}
	plan, err = s.Prepare(context.Background(), fixtureYards(h), Change{Unpair: pair})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Policy.Pairs) != 0 || len(plan.Updates) != 1 || len(pairRules(t, plan, "b")) != 0 {
		t.Fatalf("unlink --port kept the pair: %+v", plan.Policy.Pairs)
	}
	if _, err = s.Prepare(context.Background(), fixtureYards(h), Change{Pair: &Pair{From: "a", To: "gone", Protocol: "tcp", Port: 22}}); err == nil {
		t.Fatal("a pair to an unregistered yard was accepted")
	}
}

func TestDeclaredPairsReplaceOnlyTheirSourceYardsProfilePairs(t *testing.T) {
	h := newMemoryHost()
	manual := Pair{From: "a", To: "b", Protocol: "tcp", Port: 80}
	stale := Pair{From: "a", To: "b", Protocol: "tcp", Port: 23, Profile: "old"}
	other := Pair{From: "c", To: "b", Protocol: "tcp", Port: 22, Profile: "client"}
	h.Stored.Policy.Pairs = []Pair{manual, stale, other}
	declared := Pair{From: "a", To: "b", Protocol: "tcp", Port: 22, Profile: "client"}
	s := memoryService(h)
	gone := Pair{From: "a", To: "gone", Protocol: "tcp", Port: 22, Profile: "client"}
	s.PairSource = func(y Yard) ([]Pair, bool, error) {
		switch y.Name {
		case "a":
			return []Pair{declared, declared, gone}, true, nil
		case "c":
			// A yard the loader cannot find keeps its saved profile pairs.
			return nil, false, nil
		}
		return nil, true, nil
	}
	status, err := s.Status(context.Background(), fixtureYards(h))
	if err != nil {
		t.Fatal(err)
	}
	if status.Converged || status.Diagnostic != ErrPairsNotSaved.Error() {
		t.Fatalf("status hid unsaved declared pairs: %+v", status)
	}
	plan, err := s.Prepare(context.Background(), []Yard{h.Snapshot.Yards[0].Yard}, Change{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Pair{declared, manual, other}
	if !slices.Equal(plan.Policy.Pairs, want) {
		t.Fatalf("pairs=%+v, want %+v", plan.Policy.Pairs, want)
	}
	s.PairSource = func(Yard) ([]Pair, bool, error) { return nil, false, errors.New("registry unreadable") }
	if _, err = s.Prepare(context.Background(), fixtureYards(h), Change{}); err == nil || !strings.Contains(err.Error(), "registry unreadable") {
		t.Fatalf("pair source failure did not stop planning: %v", err)
	}
}

func TestStartEnforcesSavedPairsWithoutSavingDeclaredOnes(t *testing.T) {
	h := newMemoryHost()
	s := bootService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on, Pair: &Pair{From: "a", To: "b", Protocol: "tcp", Port: 22}})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	s.PairSource = func(y Yard) ([]Pair, bool, error) {
		if y.Name == "c" {
			return []Pair{{From: "c", To: "b", Protocol: "tcp", Port: 22, Profile: "client"}}, true, nil
		}
		return nil, true, nil
	}
	h.Events = nil
	if err = s.WithStart(context.Background(), h.Snapshot.Yards[2].Yard, func() error { return nil }); err != nil {
		t.Fatalf("a declared pair refused an unrelated start: %v", err)
	}
	if len(h.Events) != 0 || len(h.Stored.Policy.Pairs) != 1 {
		t.Fatalf("start saved or applied a declared pair: %v %+v", h.Events, h.Stored.Policy.Pairs)
	}
	h.Snapshot.Yards[1].ACL.Ingress = slices.DeleteFunc(slices.Clone(h.Snapshot.Yards[1].ACL.Ingress), func(rule Rule) bool { return rule.DestinationPort == "22" && rule.Source == "10.80.0.10/32" })
	if err = s.Check(context.Background(), h.Snapshot.Yards[1].Yard); !errors.Is(err, ErrNotConverged) {
		t.Fatalf("a target without its saved pair rule passed the start check: %v", err)
	}
}

func TestRemovalForgetsPairsAndRestartsTheirTarget(t *testing.T) {
	h := newMemoryHost()
	s := memoryService(h)
	on := true
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on, Pair: &Pair{From: "a", To: "b", Protocol: "tcp", Port: 22}})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	removal, err := s.PrepareRemoval(context.Background(), h.Snapshot.Yards[0].Yard)
	if err != nil {
		t.Fatal(err)
	}
	if !removal.Cleanup || !strings.Contains(strings.Join(removal.Consequences, "; "), "pairs") {
		t.Fatalf("removal of a paired yard skipped cleanup: %+v", removal)
	}
	if err = s.WithRemoval(context.Background(), removal, func() error {
		h.Snapshot.Yards[0].InstanceFound = false
		h.Snapshot.Yards[0].InstanceInfo.Status = "Stopped"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(h.Stored.Policy.Pairs) != 0 || slices.ContainsFunc(h.Snapshot.Yards[1].ACL.Ingress, func(rule Rule) bool { return rule.Source == "10.80.0.10/32" }) {
		t.Fatalf("removal kept the pair: %+v %+v", h.Stored.Policy.Pairs, h.Snapshot.Yards[1].ACL.Ingress)
	}
}

// Pairs follow the policy's stable-ID keys, so a rename keeps them.
func TestPairsAreKeyedByStableYardID(t *testing.T) {
	ctx := context.Background()
	host := newMemoryHost()
	service := memoryService(host)
	service.Host = r3WritableHost(host)
	on := true
	plan, err := service.Prepare(ctx, fixtureYards(host), Change{Isolation: &on, Pair: &Pair{From: "a", To: "c", Protocol: "tcp", Port: 22}})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(host.Stored.Pairs, `"from":"`+r3YardA+`"`) || !strings.Contains(host.Stored.Pairs, `"to":"c"`) {
		t.Fatalf("pairs not keyed like the policy: %s", host.Stored.Pairs)
	}
	stored, err := service.Host.ReadPolicy(ctx)
	if err != nil || !slices.Equal(stored.Policy.Pairs, []Pair{{From: "a", To: "c", Protocol: "tcp", Port: 22}}) {
		t.Fatalf("ID-keyed pairs did not read back by name: %+v %v", stored.Policy.Pairs, err)
	}
	again, err := service.Prepare(ctx, fixtureYards(host), Change{})
	if err != nil || again.Changed {
		t.Fatalf("ID-keyed pairs are not converged: %+v, %v", again.Updates, err)
	}
}

func TestUnlinkPortRefusesAProfilePair(t *testing.T) {
	h := newMemoryHost()
	declared := Pair{From: "a", To: "b", Protocol: "tcp", Port: 22, Profile: "client"}
	h.Stored.Policy.Pairs = []Pair{declared}
	s := memoryService(h)
	unpair := &Pair{From: "a", To: "b", Protocol: "tcp", Port: 22}
	_, err := s.Prepare(context.Background(), fixtureYards(h), Change{Unpair: unpair})
	if err == nil || !strings.Contains(err.Error(), "declared by profile client; deselect the profile in yard a") {
		t.Fatalf("unlink --port of a profile pair: %v", err)
	}
	// An operator pair with the same port is removed; the profile pair stays.
	h.Stored.Policy.Pairs = []Pair{*unpair, declared}
	plan, err := s.Prepare(context.Background(), fixtureYards(h), Change{Unpair: unpair})
	if err != nil || !slices.Equal(plan.Policy.Pairs, []Pair{declared}) {
		t.Fatalf("operator pair beside a profile pair: %+v %v", plan.Policy.Pairs, err)
	}
}

func TestPairChangesReportOnlyTheYardsUnsavedPairsUnderIsolation(t *testing.T) {
	h := newMemoryHost()
	stale := Pair{From: "a", To: "c", Protocol: "tcp", Port: 23, Profile: "client"}
	kept := Pair{From: "b", To: "c", Protocol: "tcp", Port: 23, Profile: "client"}
	h.Stored.Policy.Pairs = []Pair{stale, kept}
	declared := Pair{From: "a", To: "b", Protocol: "tcp", Port: 22, Profile: "client"}
	s := memoryService(h)
	s.PairSource = func(y Yard) ([]Pair, bool, error) {
		if y.Name != "a" {
			return nil, false, nil
		}
		return []Pair{declared}, true, nil
	}
	if added, removed, err := s.PairChanges(context.Background(), h.Snapshot.Yards[0].Yard); err != nil || added != nil || removed != nil {
		t.Fatalf("pairs reported without isolation: %+v %+v %v", added, removed, err)
	}
	h.Stored.Policy.Isolation = true
	added, removed, err := s.PairChanges(context.Background(), h.Snapshot.Yards[0].Yard)
	if err != nil || !slices.Equal(added, []Pair{declared}) || !slices.Equal(removed, []Pair{stale}) {
		t.Fatalf("added=%+v removed=%+v err=%v", added, removed, err)
	}
	if err := s.Ensure(context.Background(), h.Snapshot.Yards[0].Yard); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.Stored.Policy.Pairs, []Pair{declared, kept}) {
		t.Fatalf("ensure saved %+v", h.Stored.Policy.Pairs)
	}
}

// Provision saves the pairs its yard declares and restarts only their running
// target; other unapplied network changes stay with yard network reconcile.
func TestPreparePairsSavesDeclaredPairsAndNamesTheRestartedTarget(t *testing.T) {
	h := newMemoryHost()
	s := memoryService(h)
	declared := Pair{From: "a", To: "b", Protocol: "tcp", Port: 22, Profile: "client"}
	s.PairSource = func(y Yard) ([]Pair, bool, error) {
		if y.Name != "a" {
			return nil, false, nil
		}
		return []Pair{declared}, true, nil
	}
	a := h.Snapshot.Yards[0].Yard
	if plan, err := s.PreparePairs(context.Background(), a); err != nil || !plan.Empty() {
		t.Fatalf("pairs planned without isolation: %+v %v", plan, err)
	}
	on := true
	plan, err := memoryService(h).Prepare(context.Background(), fixtureYards(h), Change{Isolation: &on})
	if err != nil {
		t.Fatal(err)
	}
	if err = memoryService(h).Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	pairs, err := s.PreparePairs(context.Background(), a)
	if err != nil || !slices.Equal(pairs.Added, []Pair{declared}) || len(pairs.Removed) != 0 || !slices.Equal(pairs.Restarts, []string{"b"}) {
		t.Fatalf("pairs = %+v, %v", pairs, err)
	}
	h.Events = nil
	if err = s.ApplyPairs(context.Background(), pairs); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(h.Events, "stop:b") || !slices.Contains(h.Events, "start:b") {
		t.Fatalf("the target did not restart: %v", h.Events)
	}
	for _, event := range h.Events {
		if strings.HasSuffix(event, ":a") || strings.HasSuffix(event, ":c") {
			t.Fatalf("saving a pair restarted a yard other than its target: %v", h.Events)
		}
	}
	if !slices.Equal(h.Stored.Policy.Pairs, []Pair{declared}) {
		t.Fatalf("saved pairs %+v", h.Stored.Policy.Pairs)
	}
	if again, err := s.PreparePairs(context.Background(), a); err != nil || !again.Empty() {
		t.Fatalf("saved pairs planned again: %+v %v", again, err)
	}

	// A deselected profile's pair is dropped; unrelated drift refuses.
	s.PairSource = func(Yard) ([]Pair, bool, error) { return nil, true, nil }
	if pairs, err = s.PreparePairs(context.Background(), a); err != nil || len(pairs.Added) != 0 || !slices.Equal(pairs.Removed, []Pair{declared}) || !slices.Equal(pairs.Restarts, []string{"b"}) {
		t.Fatalf("deselected pair = %+v, %v", pairs, err)
	}
	h.Stored.Policy.Revision++
	h.Snapshot.Yards[2].ACL.Ingress = nil
	_, err = s.PreparePairs(context.Background(), a)
	if err == nil || !strings.Contains(err.Error(), "not applied yet") || !strings.Contains(err.Error(), "yard c differ") {
		t.Fatalf("unrelated drift was not refused in full: %v", err)
	}
	h.Stored.Policy.Revision--
	if _, err = s.PreparePairs(context.Background(), a); err == nil || !strings.Contains(err.Error(), "yard c differ") || strings.Contains(err.Error(), "not applied yet") {
		t.Fatalf("drift of another yard alone = %v", err)
	}
}

// Under isolation on by default, a pair to a pending target saves the policy
// and restarts nothing.
func TestPreparePairsToAPendingTargetRestartsNothing(t *testing.T) {
	h := defaultHost(t)
	s := defaultService(h, false)
	declared := Pair{From: "a", To: "b", Protocol: "tcp", Port: 22, Profile: "client"}
	s.PairSource = func(y Yard) ([]Pair, bool, error) {
		if y.Name != "a" {
			return nil, false, nil
		}
		return []Pair{declared}, true, nil
	}
	pairs, err := s.PreparePairs(context.Background(), h.Snapshot.Yards[0].Yard)
	if err != nil || !slices.Equal(pairs.Added, []Pair{declared}) || len(pairs.Restarts) != 0 {
		t.Fatalf("pairs = %+v, %v", pairs, err)
	}
	h.Events = nil
	if err = s.ApplyPairs(context.Background(), pairs); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.Stored.Policy.Pairs, []Pair{declared}) || len(bound(h)) != 0 {
		t.Fatalf("policy %+v", h.Stored.Policy)
	}
	if !slices.Equal(h.Events, []string{"policy", "policy"}) && !slices.Equal(h.Events, []string{"policy"}) {
		t.Fatalf("saving a pair to a pending target changed more than the policy: %v", h.Events)
	}
}
