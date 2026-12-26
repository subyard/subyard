package setup

import (
	"fmt"

	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resourceendpoint"
)

func (bootstrap *Bootstrap) OperationSteps() []domain.OperationStep {
	if bootstrap == nil {
		return nil
	}
	steps := []domain.OperationStep{}
	if bootstrap.SelectionPath != "" {
		steps = append(steps, domain.OperationStep{ID: "bootstrap.profile", Target: bootstrap.SelectionPath,
			Observed: "captured protected profile selection", Desired: bootstrap.SelectionEdit.Describe(), Decision: domain.StepApply,
			Preconditions: []string{"protected selection matches its exact captured baseline"}, Verify: "read published selected profiles and validate protected mode", Consequence: "enable profile " + bootstrap.profile})
	}
	if bootstrap.Endpoint != nil {
		observed, decision := "unreserved", domain.StepApply
		host, port, exists, err := resourceendpoint.ReadSaved(bootstrap.Request.Directory, bootstrap.Request.Yard, func() (string, error) { return bootstrap.Request.YardID, nil }, bootstrap.Request.Resource)
		if err == nil && exists {
			observed = fmt.Sprintf("%s:%d", host, port)
			if host == bootstrap.Endpoint.Host && port == bootstrap.Endpoint.Port {
				decision = domain.StepSkip
			}
		}
		steps = append(steps, domain.OperationStep{ID: "bootstrap.endpoint", Target: bootstrap.Request.Directory + ":" + bootstrap.Request.Yard + "/" + bootstrap.Request.Resource,
			Observed: observed, Desired: fmt.Sprintf("%s:%d", bootstrap.Endpoint.Host, bootstrap.Endpoint.Port), Decision: decision,
			Preconditions: []string{"captured configured owner ports and endpoint allocator guard are unchanged"}, Verify: "read saved endpoint and confirm exact owner address and port", Consequence: "reserve the approved owner endpoint"})
	}
	if bootstrap.Init != nil {
		for _, step := range bootstrap.Init.OperationSteps() {
			step.ID = "bootstrap." + step.ID
			for index := range step.DependsOn {
				step.DependsOn[index] = "bootstrap." + step.DependsOn[index]
			}
			if len(steps) > 0 && len(step.DependsOn) == 0 {
				step.DependsOn = []string{steps[len(steps)-1].ID}
			}
			steps = append(steps, step)
		}
	}
	return steps
}

func (bootstrap *Bootstrap) StateBinding() string {
	if bootstrap == nil {
		return ""
	}
	init := ""
	if bootstrap.Init != nil {
		init = bootstrap.Init.StateBinding()
	}
	return appoperation.StateDigest(struct {
		Profile, Command, Path, Profiles, Init, Native string
		Before                                         config.PersistentFileSnapshot
		Endpoint                                       *resourceendpoint.Plan
		Request                                        resourceendpoint.Request
		Context                                        domain.Context
		Settings                                       map[string]config.SettingTrace
	}{
		bootstrap.profile, bootstrap.command, bootstrap.SelectionPath, bootstrap.SelectionEdit.Describe(), init, bootstrap.nativeBinding, bootstrap.Selection, bootstrap.Endpoint, bootstrap.Request, bootstrap.Initial.Context, bootstrap.Initial.Settings})
}
