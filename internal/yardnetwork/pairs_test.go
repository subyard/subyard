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
	}, Services: []HostService{{From: "a", Protocol: "tcp", Port: 5432, Destination: ServiceGateway, Profile: "db"}}}
	content, pairs, services, err := EncodeStored(policy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "pairs") || !strings.Contains(string(pairs), `"profile":"client"`) ||
		strings.Contains(string(content), "services") || !strings.Contains(string(services), `"destination":"gateway"`) {
		t.Fatalf("pairs and services not split from the policy key: %s | %s | %s", content, pairs, services)
	}
	// An earlier release decodes the policy key strictly and must accept it.
	if _, err := Decode(content); err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeStored(content, pairs, services)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(decoded.Pairs, []Pair{policy.Pairs[1], policy.Pairs[0]}) || !slices.Equal(decoded.Services, policy.Services) {
		t.Fatalf("pairs or services did not round-trip sorted: %+v %+v", decoded.Pairs, decoded.Services)
	}
	if content, pairs, services, err = EncodeStored(Policy{Schema: SchemaVersion}); err != nil || pairs != nil || services != nil {
		t.Fatalf("a policy without pairs or services wrote their keys: %q %q %v", pairs, services, err)
	}
	for name, stored := range map[string]string{
		"duplicate":     `[{"from":"a","protocol":"tcp","port":22,"destination":"gateway","profile":"p"},{"from":"a","protocol":"tcp","port":22,"destination":"gateway","profile":"p"}]`,
		"destination":   `[{"from":"a","protocol":"tcp","port":22,"destination":"10.0.0.1/8","profile":"p"}]`,
		"profile":       `[{"from":"a","protocol":"tcp","port":22,"destination":"gateway","profile":""}]`,
		"unknown field": `[{"from":"a","protocol":"tcp","port":22,"destination":"gateway","profile":"p","extra":1}]`,
	} {
		if _, err := DecodeStored(content, nil, []byte(stored)); err == nil {
			t.Errorf("%s services accepted", name)
		}
	}
	for name, stored := range map[string]string{
		"duplicate":     `[{"from":"a","to":"b","protocol":"tcp","port":22},{"from":"a","to":"b","protocol":"tcp","port":22}]`,
		"self":          `[{"from":"a","to":"a","protocol":"tcp","port":22}]`,
		"port":          `[{"from":"a","to":"b","protocol":"tcp","port":0}]`,
		"unknown field": `[{"from":"a","to":"b","protocol":"tcp","port":22,"extra":1}]`,
	} {
		if _, err := DecodeStored(content, []byte(stored), nil); err == nil {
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
	// With isolation off, unsaved declared pairs restrict nothing; yard
	// init treats them as converged, and so does status.
	status, err := s.Status(context.Background(), fixtureYards(h))
	if err != nil {
		t.Fatal(err)
	}
	if !status.Converged || status.Diagnostic != "" {
		t.Fatalf("status reported unsaved declared pairs as drift with isolation off: %+v", status)
	}
	h.Stored.Policy.Isolation, h.Stored.Policy.AppliedIsolation = true, true
	if status, err = s.Status(context.Background(), fixtureYards(h)); err != nil {
		t.Fatal(err)
	}
	if status.Diagnostic != ErrPairsNotSaved.Error() {
		t.Fatalf("status hid unsaved declared pairs under isolation: %+v", status)
	}
	h.Stored.Policy.Isolation, h.Stored.Policy.AppliedIsolation = false, false
	plan, err := s.Prepare(context.Background(), []Yard{h.Snapshot.Yards[0].Yard}, Change{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Pair{declared, manual, other}
	if !slices.Equal(plan.Policy.Pairs, want) {
		t.Fatalf("pairs=%+v, want %+v", plan.Policy.Pairs, want)
	}
	// Reconcile saves the declared pairs with isolation off as well.
	if err = s.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.Stored.Policy.Pairs, want) {
		t.Fatalf("saved pairs=%+v, want %+v", h.Stored.Policy.Pairs, want)
	}
	s.PairSource = func(Yard) ([]Pair, bool, error) { return nil, false, errors.New("registry unreadable") }
	// With isolation off, status does not resolve profile pairs at all.
	if status, err = s.Status(context.Background(), fixtureYards(h)); err != nil || !status.Converged || status.Diagnostic != "" {
		t.Fatalf("isolation-off status depended on the pair source: %+v, %v", status, err)
	}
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
