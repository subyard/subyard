package domain

import (
	"strings"
	"testing"
	"time"
)

func TestOwnerInventoryValidationRejectsIdentityCollisions(t *testing.T) {
	base := OwnerInventory{
		Schema: OwnerInventorySchema, HostID: "owner-a", ObservedAt: time.Now(),
		Yards: []OwnerYard{{
			Name: "one", Kind: "container", Instance: "subyard-one", State: "RUNNING",
			SSHPort: 2222, DevUser: "dev",
			Projects: []OwnerProject{{ProjectID: "p-1", Name: "Demo", Mode: "sync", Target: "yard"}},
		}},
	}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	duplicateYard := base
	duplicateYard.Yards = append(duplicateYard.Yards, base.Yards[0])
	if err := duplicateYard.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate owner yard") {
		t.Fatalf("duplicate yard accepted: %v", err)
	}
	duplicateProject := base
	duplicateProject.Yards = append([]OwnerYard(nil), base.Yards...)
	duplicateProject.Yards[0].Projects = append(
		duplicateProject.Yards[0].Projects, base.Yards[0].Projects[0],
	)
	if err := duplicateProject.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate project") {
		t.Fatalf("duplicate project accepted: %v", err)
	}
	duplicateName := base
	duplicateName.Yards = append([]OwnerYard(nil), base.Yards...)
	duplicateName.Yards[0].Projects = append(
		append([]OwnerProject(nil), base.Yards[0].Projects...),
		OwnerProject{ProjectID: "p-2", Name: "demo", Mode: "git", Target: "yard"},
	)
	if err := duplicateName.Validate(); err == nil ||
		!strings.Contains(err.Error(), "duplicate project name") {
		t.Fatalf("duplicate project name accepted: %v", err)
	}
	shadowedID := base
	shadowedID.Yards = append([]OwnerYard(nil), base.Yards...)
	shadowedID.Yards[0].Projects = append(
		append([]OwnerProject(nil), base.Yards[0].Projects...),
		OwnerProject{ProjectID: "Demo", Name: "Other", Mode: "git", Target: "yard"},
	)
	if err := shadowedID.Validate(); err == nil || !strings.Contains(err.Error(), "shadows") {
		t.Fatalf("foreign project ID shadow accepted: %v", err)
	}
}

func TestOwnerInventoryValidationRejectsInvalidAddressWait(t *testing.T) {
	for _, test := range []struct {
		name      string
		state     StartState
		addresses []string
		valid     bool
	}{
		{name: "legacy", valid: true},
		{name: "waiting", state: StartWaitingForAddress, addresses: []string{"192.0.2.12", "fe80::12%eth0"}, valid: true},
		{name: "unknown state", state: "other", addresses: []string{"192.0.2.12"}},
		{name: "missing addresses", state: StartWaitingForAddress},
		{name: "missing state", addresses: []string{"192.0.2.12"}},
		{name: "hostname", state: StartWaitingForAddress, addresses: []string{"example.invalid"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			inventory := OwnerInventory{
				Schema: OwnerInventorySchema, HostID: "owner-a", ObservedAt: time.Now(),
				Yards: []OwnerYard{{Name: "one", Kind: "container", Instance: "yard-one", State: "STOPPED",
					SSHPort: 2222, DevUser: "dev", StartState: test.state, WaitingForAddresses: test.addresses}},
			}
			if err := inventory.Validate(); (err == nil) != test.valid {
				t.Fatalf("validation=%v want valid=%v", err, test.valid)
			}
		})
	}
}

func TestOwnerInventoryValidationChecksOptionalYardIdentity(t *testing.T) {
	yard := func(name, id string, former ...string) OwnerYard {
		return OwnerYard{Name: name, ID: id, FormerNames: former, Kind: "container", Instance: "yard-" + name, State: "RUNNING", SSHPort: 2222, DevUser: "dev"}
	}
	const id = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	for name, test := range map[string]struct {
		yards []OwnerYard
		want  string
	}{
		"identity":           {[]OwnerYard{yard("work", id, "vpn")}, ""},
		"no identity":        {[]OwnerYard{yard("work", "")}, ""},
		"former without ID":  {[]OwnerYard{yard("work", "", "vpn")}, "former names without an ID"},
		"malformed ID":       {[]OwnerYard{yard("work", "WORK")}, "invalid ID"},
		"duplicate ID":       {[]OwnerYard{yard("work", id), yard("play", id)}, "duplicate owner yard ID"},
		"own name as former": {[]OwnerYard{yard("work", id, "work")}, "invalid former name"},
		"duplicate former":   {[]OwnerYard{yard("work", id, "vpn", "vpn")}, "invalid former name"},
	} {
		err := OwnerInventory{Schema: OwnerInventorySchema, HostID: "owner-a", ObservedAt: time.Now(), Yards: test.yards}.Validate()
		if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
			t.Errorf("%s: error = %v, want %q", name, err, test.want)
		}
	}
}
