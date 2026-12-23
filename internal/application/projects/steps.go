package projects

import (
	"fmt"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
)

func (execution *Execution) OperationSteps(commandName string) []domain.OperationStep {
	if execution == nil {
		return nil
	}
	if commandName != "sync" && commandName != "clone" {
		return execution.otherSteps(commandName)
	}
	target := execution.Loaded.Context.IncusProject + "/" + execution.Loaded.Context.YardInstanceName + ":" + execution.Record.YardPath
	allocation := "exact name " + execution.RequestedName
	if execution.automaticCopy() {
		// Automatic suffix is an approved allocation rule, not a fixed preview ID.
		target = execution.Loaded.Context.IncusProject + "/" + execution.Loaded.Context.YardInstanceName + ":/srv/workspaces/new copy"
		allocation = "one fresh safe name using " + execution.RequestedName + " and its automatic suffix"
	}
	payload := "revision " + execution.CloneRevision
	verification := "checkout HEAD equals prepared revision before owner finalization"
	if execution.CloneUnborn {
		payload = "empty repository with unborn HEAD and no refs"
		verification = "valid unborn repository has no refs or working files before owner finalization"
	}
	if commandName == "sync" {
		payload = fmt.Sprintf("archive sha256 %s bytes %d", execution.sourceDigest, execution.SourceSize)
		verification = "extracted payload compares equal to retained archive before owner finalization"
	}
	return []domain.OperationStep{{
		ID: "project.copy", Target: target, Observed: "new independent copy; " + allocation,
		Desired: payload, Decision: domain.StepApply,
		Preconditions: []string{"unchanged owner identity and project role", "exclusive fresh workspace admission", allocation},
		Verify:        verification, Consequence: "create one independent project copy with the prepared source",
	}, {
		ID: "project.copy.commit", Target: target, Observed: "project admission not finalized", Desired: "verified project metadata registered on owner",
		Decision: domain.StepConditional, DependsOn: []string{"project.copy"},
		Preconditions: []string{"physical verification succeeded", allocation}, Verify: "owner finalization succeeds and controller inventory is invalidated",
		Consequence: "register the verified project copy",
	}}
}

func (execution *Execution) otherSteps(commandName string) []domain.OperationStep {
	target := execution.Loaded.Context.IncusProject + "/" + execution.Loaded.Context.YardInstanceName + ":" + execution.Record.YardPath
	decision := domain.StepApply
	if !execution.ActionChanged {
		decision = domain.StepSkip
	}
	step := domain.OperationStep{ID: "project." + commandName, Target: target, Observed: "prepared project identity", Desired: "prepared project state", Decision: decision, Preconditions: []string{"unchanged owner identity, project record and role"}, Verify: "native postcondition is observed", Consequence: "apply the prepared project action"}
	switch commandName {
	case "export":
		return execution.exportOperationSteps()
	case "bind":
		deviceDecision, metadataDecision := domain.StepApply, domain.StepApply
		deviceObserved, metadataObserved := "missing", "different or missing"
		if execution.bindDeviceConverged {
			deviceDecision, deviceObserved = domain.StepSkip, "exact desired device"
		}
		if execution.bindMetadataConverged {
			metadataDecision, metadataObserved = domain.StepSkip, "exact desired metadata"
		}
		metadata, _ := application.ProjectMetadata(execution.Record, execution.Loaded.Context.YardName)
		return []domain.OperationStep{{ID: "project.bind.device", Target: target, Observed: deviceObserved, Desired: "bind source " + execution.Record.HostPath + " with shift enabled", Decision: deviceDecision, Preconditions: []string{"unchanged source directory identity and permissions", "exact source, target and shift device guard"}, Verify: "exact device source/path/shift is observed", Consequence: "attach the prepared host workspace bind device"},
			{ID: "project.bind.metadata", Target: target, Observed: metadataObserved, Desired: "metadata " + appoperation.StateDigest(string(metadata)), Decision: metadataDecision, Preconditions: []string{"unchanged project identity"}, DependsOn: []string{"project.bind.device"}, Verify: "exact project metadata is read back", Consequence: "register prepared bind project metadata"}}
	case "up", "down":
		step.Target = execution.Loaded.Context.IncusProject + "/" + execution.Loaded.Context.YardInstanceName + ":project environment " + execution.Record.ProjectID
		step.Observed = execution.EnvironmentObserved
		if power, _, structured := strings.Cut(step.Observed, "\t"); structured {
			step.Observed = power + " native identity sha256:" + appoperation.StateDigest(execution.EnvironmentObserved)
		}
		if step.Observed == "" {
			step.Observed = "owner preparation required"
		}
		manifest, _ := application.ProjectEnvironmentManifest(execution.Record, execution.Profile, execution.SecretPath != "")
		step.Desired = "running with manifest " + appoperation.StateDigest(string(manifest))
		if commandName == "down" {
			step.Desired = "stopped owned environment"
		}
		step.Verify = "owned container identity, requested power and manifest are observed"
		step.Consequence = "apply the prepared project environment power and profile"
	case "remove":
		steps := make([]domain.OperationStep, 0, 4)
		observation := execution.Removal
		for _, item := range []struct {
			id               string
			checked, present bool
			suffix           string
		}{
			{"environment", observation.EnvironmentChecked, observation.EnvironmentPresent, "owned project environment"},
			{"environment-files", observation.StagedEnvironmentChecked, observation.StagedEnvironmentPresent, "project environment files"},
			{"device", observation.DeviceChecked, observation.DevicePresent, "owned project bind device"},
			{"workspace", observation.WorkspaceChecked, observation.WorkspacePresent, "owned workspace"},
		} {
			if !item.checked {
				continue
			}
			current := domain.StepSkip
			observed := "absent"
			if item.present {
				current = domain.StepApply
				observed = "present"
			}
			consequence := "remove only the prepared " + item.suffix
			if item.id == "workspace" {
				consequence = "delete the project workspace at its approved path"
			}
			if item.id == "device" {
				consequence += " without deleting the host directory"
			}
			steps = append(steps, domain.OperationStep{ID: "project.remove." + item.id, Target: target + ":" + item.suffix, Observed: observed, Desired: "absent", Decision: current, Preconditions: []string{"unchanged project ownership and scope"}, Verify: "target absence is observed", Consequence: consequence})
		}
		stateConsequence := "remove project registration after verified cleanup"
		if execution.Environment["SUBYARD_PROJECT_REMOVE_SOFT"] == "1" {
			stateConsequence += " and keep the project workspace"
		}
		steps = append(steps, domain.OperationStep{ID: "project.remove.state", Target: target, Observed: "registered project identity", Desired: "project registration removed after physical verification", Decision: domain.StepApply, Preconditions: []string{"unchanged project identity", "prepared physical cleanup verified"}, Verify: "owner registration removal succeeds", Consequence: stateConsequence})
		return steps
	default:
		return nil
	}
	return []domain.OperationStep{step}
}

func (execution *Execution) exportOperationSteps() []domain.OperationStep {
	decision := domain.StepApply
	dependent := domain.StepConditional
	if !execution.ActionChanged {
		decision, dependent = domain.StepSkip, domain.StepSkip
	}
	ownerTarget := execution.Loaded.Context.IncusProject + "/" + execution.Loaded.Context.YardInstanceName + ":" + execution.Record.YardPath
	destination := "controller native export destination"
	if execution.ControllerExport != nil {
		destination = "controller:" + execution.ControllerExport.Path()
	}
	if execution.OwnerExport != nil {
		destination = "controller:" + execution.OwnerExport.descriptor.Destination
	}
	return []domain.OperationStep{{ID: "project.export.diff", Target: ownerTarget, Observed: "yard tree " + execution.ExportObservedTree, Desired: "patch from source tree " + execution.ExportSourceTree + " to yard tree " + execution.ExportObservedTree, Decision: decision,
		Preconditions: []string{"unchanged owner context and project record", "retained controller archive and native guest source", "exclusive operation-owned temporary snapshot"}, Verify: "portable diff uses the approved archive and unchanged guest tree", Consequence: "compare the retained controller copy with the exact owner project"},
		{ID: "project.export.owner.verify", Target: ownerTarget, Observed: "export data plane not verified", Desired: "owner verifies approved project, baseline and source trees", Decision: dependent, DependsOn: []string{"project.export.diff"}, Preconditions: []string{"same retained owner session and operation digest"}, Verify: "owner native readback equals captured source facts", Consequence: "verify the exact project difference before publishing"},
		{ID: "project.export.publish", Target: destination, Observed: "patch absent", Desired: "exact retained portable patch with file mode 0600 and directory mode 0700", Decision: dependent, DependsOn: []string{"project.export.owner.verify"}, Preconditions: []string{"controller destination identity remains unchanged", "owner finalization succeeded"}, Verify: "published bytes, inode, ownership and protected modes match", Consequence: "publish the verified patch at the exact controller destination"}}
}
