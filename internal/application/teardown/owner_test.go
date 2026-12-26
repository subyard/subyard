package teardown

import (
	"context"
	"errors"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestTeardownPhysicalOwnerPersistsAndRejectsChangedBaseline(t *testing.T) {
	service, _ := newTestService(t)
	loaded := testYard(t, service, "default")
	loaded.Environment["DEV_USER"], loaded.Environment["ENVIRONMENT_PROFILES"] = "other", ""
	instance := loaded.Context.IncusProject + "/" + loaded.Context.YardInstanceName
	incus := &testkit.Incus{Instances: map[string]ports.InstanceInfo{instance: {Status: "Running"}}}
	installed := domain.YardOwner{User: "dev", UID: 1000, Profiles: "sample"}
	service.Incus = incus
	service.InstalledOwner = func(context.Context, config.Loaded) domain.YardOwner { return installed }
	execution := &Execution{}
	service.SelectYard(execution, loaded)
	if err := service.bindOwner(context.Background(), loaded, execution); err != nil {
		t.Fatal(err)
	}
	values := service.CommandContext(loaded)
	applyOwner(values, execution)
	if values["DEV_USER"] != "dev" || values["DEV_UID"] != "1000" || execution.Yards[0].Environment[ownerUser] != "dev" || values["ENVIRONMENT_PROFILES"] != "sample" || execution.Yards[0].Environment[ownerProfiles] != "sample" {
		t.Fatal("teardown owner was not persisted or projected")
	}
	before := execution.Binding()
	installed.User = "replacement"
	if err := service.bindOwner(context.Background(), loaded, execution); !errors.Is(err, domain.ErrPlanStale) || execution.Binding() != before {
		t.Fatalf("teardown owner race: %v", err)
	}
	installed.User, installed.Profiles = "dev", ""
	if err := service.bindOwner(context.Background(), loaded, execution); !errors.Is(err, domain.ErrPlanStale) || execution.Binding() != before {
		t.Fatalf("teardown profile race: %v", err)
	}
	delete(execution.activeYard.Environment, ownerProfiles)
	legacyBinding := execution.Binding()
	if err := service.bindOwner(context.Background(), loaded, execution); err != nil || execution.Binding() != legacyBinding {
		t.Fatalf("legacy teardown gained unapproved profile projection: %v", err)
	}
	legacy := map[string]string{"ENVIRONMENT_PROFILES": "legacy-selection"}
	applyOwner(legacy, execution)
	if legacy["ENVIRONMENT_PROFILES"] != "legacy-selection" {
		t.Fatal("legacy teardown profile environment was overwritten")
	}
	// Existing cleanup continues once the original guest is gone.
	delete(incus.Instances, instance)
	if err := service.bindOwner(context.Background(), loaded, execution); err != nil {
		t.Fatal(err)
	}
}
