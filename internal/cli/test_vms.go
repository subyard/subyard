package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/testvmsruntime"
	"github.com/Subyard/Subyard/internal/application"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

type testVMLogArguments struct {
	lines        int
	follow, help bool
	slotID       string
}

func parseTestVMLogArguments(arguments []string) (testVMLogArguments, error) {
	request := testVMLogArguments{lines: 200}
	actionSeen := false
	for index := 0; index < len(arguments); index++ {
		switch argument := arguments[index]; argument {
		case "logs":
			if actionSeen {
				return request, errors.New("accepts one command")
			}
			actionSeen = true
		case "-n":
			index++
			if index >= len(arguments) {
				return request, errors.New("-n needs a positive number")
			}
			value, err := strconv.Atoi(arguments[index])
			if err != nil || value < 1 || value > 100000 {
				return request, errors.New("-n needs a number from 1 to 100000")
			}
			request.lines = value
		case "-f":
			request.follow = true
		case "--slot":
			index++
			if index >= len(arguments) {
				return request, errors.New("--slot needs a number")
			}
			value, err := strconv.Atoi(arguments[index])
			if err != nil || value < 1 || value > 999 {
				return request, errors.New("--slot needs a number from 1 to 999")
			}
			request.slotID = fmt.Sprintf("slot-%03d", value)
		case "-y", "--yes":
		case "-h", "--help":
			request.help = true
			return request, nil
		default:
			return request, fmt.Errorf("unknown option %q", argument)
		}
	}
	if !actionSeen {
		return request, errors.New("logs command is required")
	}
	return request, nil
}

func (cli *CLI) runTestVMLogs(ctx context.Context, arguments []string) int {
	request, err := parseTestVMLogArguments(arguments)
	if err != nil {
		cli.errorf("test-vms logs: %v", err)
		return 2
	}
	if request.help {
		fmt.Fprintf(cli.options.Stdout, "Usage: %s test-vms logs [-n N] [-f] [--slot N]\n", cli.options.Program)
		return 0
	}

	dataHome := cli.env["SUBYARD_HOME"]
	if dataHome == "" {
		operatorHome := cli.env["SUBYARD_OPERATOR_HOME"]
		if operatorHome == "" {
			operatorHome = cli.env["HOME"]
		}
		if operatorHome == "" || !filepath.IsAbs(operatorHome) {
			cli.errorf("test-vms logs: operator home is unavailable")
			return 1
		}
		dataHome = filepath.Join(operatorHome, ".subyard")
	}
	if !filepath.IsAbs(dataHome) {
		cli.errorf("test-vms logs: Subyard data home must be absolute")
		return 1
	}
	path := filepath.Join(dataHome, "logs", testvmsruntime.HostEventLogName)
	reader := testvmsruntime.HostBrokerEventReader{Path: path, SlotID: request.slotID}
	printCurrent := func() error {
		events, err := reader.Read(request.lines)
		if err != nil {
			return err
		}
		encoder := json.NewEncoder(cli.options.Stdout)
		encoder.SetEscapeHTML(false)
		for _, event := range events {
			if err := encoder.Encode(event); err != nil {
				return err
			}
		}
		return nil
	}
	if err := printCurrent(); err != nil {
		cli.errorf("test-vms logs: %v", err)
		return 1
	}
	if !request.follow {
		return 0
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-ticker.C:
			if err := printCurrent(); err != nil {
				cli.errorf("test-vms logs: %v", err)
				return 1
			}
		}
	}
}

type testVMExecution struct {
	service        *profiles.ServiceSelection
	json           bool
	environment    string
	image          string
	action         string
	slot           int
	identity       testvmsruntime.LeaseIdentity
	hasSnapshot    bool
	legacyRetained bool
	noOp           bool
	snapshot       *testvmsruntime.LeaseSlot
	poolSnapshot   *testvmsruntime.LeasePool
}

const testVMStatusMaxBytes = 64 << 10

type testVMStatusResponse struct {
	SchemaVersion int                       `json:"schema_version"`
	Status        string                    `json:"status"`
	Code          string                    `json:"code"`
	Message       string                    `json:"message"`
	Pool          *testvmsruntime.LeasePool `json:"pool"`
}

type testVMArguments struct {
	action, environment, image        string
	jsonOutput                        bool
	slot                              int
	expectedGeneration, expectedEpoch uint64
	expectedGenerationSet             bool
}

func parseTestVMArguments(arguments []string) (testVMArguments, error) {
	action := ""
	jsonOutput := false
	environment := ""
	image := ""
	slot := 0
	var expectedGeneration, expectedEpoch uint64
	var expectedGenerationSet, expectedEpochSet bool
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "--image":
			index++
			if index >= len(arguments) || arguments[index] == "" || image != "" {
				return testVMArguments{}, errors.New("--image requires one image")
			}
			image = arguments[index]
			if err := testvmsruntime.ValidateImage(image); err != nil {
				return testVMArguments{}, err
			}
		case "--json":
			jsonOutput = true
		case "-y", "--yes":
		case "-h", "--help":
			return testVMArguments{}, errors.New("help is not an executable test-vms operation")
		case "--slot":
			index++
			if index >= len(arguments) {
				return testVMArguments{}, errors.New("--slot requires a number")
			}
			var err error
			slot, err = strconv.Atoi(arguments[index])
			if err != nil || slot < 1 {
				return testVMArguments{}, errors.New("--slot requires a positive integer")
			}
		case "--expect-resource-generation", "--expect-lease-epoch":
			option := argument
			index++
			if index >= len(arguments) {
				return testVMArguments{}, fmt.Errorf("%s requires a non-negative integer", option)
			}
			value, err := strconv.ParseUint(arguments[index], 10, 64)
			if err != nil {
				return testVMArguments{}, fmt.Errorf("%s requires a non-negative integer", option)
			}
			if option == "--expect-resource-generation" {
				if expectedGenerationSet {
					return testVMArguments{}, fmt.Errorf("%s may be specified only once", option)
				}
				expectedGeneration, expectedGenerationSet = value, true
			} else {
				if expectedEpochSet {
					return testVMArguments{}, fmt.Errorf("%s may be specified only once", option)
				}
				expectedEpoch, expectedEpochSet = value, true
			}
		default:
			if strings.HasPrefix(argument, "-") {
				return testVMArguments{}, fmt.Errorf("unknown test-vms option %q", argument)
			}
			if action == "refresh" && environment == "" {
				environment = argument
				continue
			}
			if action != "" {
				return testVMArguments{}, errors.New("test-vms accepts one command")
			}
			action = argument
		}
	}
	if image != "" && action != "refresh" {
		return testVMArguments{}, errors.New("--image is valid only for refresh")
	}
	if jsonOutput && action != "status" {
		return testVMArguments{}, errors.New("--json is supported only by test-vms status")
	}
	switch action {
	case "refresh":
		if environment != testvmsruntime.EnvironmentPair && environment != testvmsruntime.EnvironmentAndroid {
			return testVMArguments{}, errors.New("refresh requires subyard-pair or android-test")
		}
		if slot != 0 {
			return testVMArguments{}, errors.New("--slot is not valid for refresh")
		}
	case "status":
		if slot != 0 {
			return testVMArguments{}, errors.New("--slot is not valid for status")
		}
	case "revoke", "recover", "retire-legacy":
		if slot == 0 {
			return testVMArguments{}, fmt.Errorf("%s requires --slot N", action)
		}
	default:
		return testVMArguments{}, fmt.Errorf("unknown test-vms command %q", action)
	}
	if expectedGenerationSet != expectedEpochSet {
		return testVMArguments{}, errors.New("forwarded test VM target identity requires generation and epoch")
	}
	if expectedGenerationSet && (action == "status" || action == "refresh") {
		return testVMArguments{}, errors.New("forwarded test VM target identity requires revoke or recover")
	}
	return testVMArguments{
		action: action, environment: environment, image: image, jsonOutput: jsonOutput, slot: slot,
		expectedGeneration: expectedGeneration, expectedEpoch: expectedEpoch, expectedGenerationSet: expectedGenerationSet,
	}, nil
}

func (cli *CLI) prepareTestVMExecution(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
) (*testVMExecution, error) {
	if loaded.Context.AccessKind != domain.AccessRemote && !loaded.Context.NestedE2EVMs {
		return nil, errors.New("nested E2E VMs are disabled for this yard")
	}
	if loaded.Context.AccessKind != domain.AccessRemote && loaded.Context.YardKind != domain.YardContainer {
		return nil, errors.New("nested E2E VMs require a container yard")
	}
	request, err := parseTestVMArguments(arguments)
	if err != nil {
		return nil, domain.UsageError{Cause: err}
	}
	action, slot := request.action, request.slot

	// A remote invocation is preflighted by the owner after forwarding. A local
	// invocation must prove the yard can run the broker operation before any
	// confirmation is requested.
	if loaded.Context.AccessKind != domain.AccessRemote {
		incusPort, _ := cli.statusPorts()
		instance, err := incusPort.Instance(
			ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName,
		)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(instance.Status, "running") {
			return nil, fmt.Errorf("yard %q must be running", loaded.Context.YardInstanceName)
		}
	}
	execution := &testVMExecution{action: action, slot: slot, environment: request.environment, image: request.image, json: request.jsonOutput}
	if action == "refresh" && loaded.Context.AccessKind != domain.AccessRemote {
		pool, err := cli.probeTestVMPool(ctx, loaded)
		if err != nil {
			return nil, err
		}
		execution.poolSnapshot = pool
	}

	if action != "status" && action != "refresh" {
		slotSnapshot, err := cli.probeTestVMSlot(ctx, loaded, slot)
		if err != nil {
			return nil, err
		}
		slotState := slotSnapshot.State
		execution.legacyRetained = slotSnapshot.LegacyRetained
		execution.snapshot = &slotSnapshot
		execution.identity = testvmsruntime.LeaseIdentity{
			SlotID:             slotSnapshot.SlotID,
			ResourceGeneration: slotSnapshot.ResourceGeneration,
			LeaseEpoch:         slotSnapshot.LeaseEpoch,
		}
		execution.hasSnapshot = true
		if request.expectedGenerationSet &&
			(slotSnapshot.ResourceGeneration != request.expectedGeneration ||
				slotSnapshot.LeaseEpoch != request.expectedEpoch) {
			return nil, fmt.Errorf(
				"%w: test VM lease target changed after remote confirmation",
				domain.ErrPlanStale,
			)
		}
		switch action {
		case "revoke":
			switch slotState {
			case testvmsruntime.SlotAvailable:
				execution.noOp = true
			case testvmsruntime.SlotHeld, testvmsruntime.SlotProvisioning, testvmsruntime.SlotDraining:
			default:
				return nil, fmt.Errorf("test VM slot %d cannot be revoked while %s", slot, slotState)
			}
		case "retire-legacy":
			if !slotSnapshot.LegacyRetained {
				return nil, errors.New("slot has no legacy retained data")
			}
			if slotState != testvmsruntime.SlotAvailable && slotState != testvmsruntime.SlotQuarantined {
				return nil, fmt.Errorf("test VM slot %d cannot be retired while %s", slot, slotState)
			}
		case "recover":
			if slotSnapshot.LegacyRetained {
				return nil, errors.New("legacy retained data requires test-vms retire-legacy --slot N")
			}
			switch slotState {
			case testvmsruntime.SlotAvailable, testvmsruntime.SlotRecovering:
				execution.noOp = true
			case testvmsruntime.SlotQuarantined:
			default:
				return nil, fmt.Errorf("test VM slot %d cannot be recovered while %s", slot, slotState)
			}
		}
		if !execution.noOp {
			if slotSnapshot.ResourceGeneration == 0 || (slotSnapshot.LeaseEpoch == 0 && action != "retire-legacy") {
				return nil, errors.New("test VM broker returned an incomplete lease target identity")
			}
		}
	}
	return execution, nil
}

func (execution *testVMExecution) remoteArguments(arguments []string) ([]string, error) {
	if execution == nil || execution.action == "status" || execution.action == "refresh" {
		return append([]string(nil), arguments...), nil
	}
	if !execution.hasSnapshot {
		return nil, errors.New("test VM target snapshot is required for remote forwarding")
	}
	forwarded := make([]string, 0, len(arguments)+4)
	for index := 0; index < len(arguments); index++ {
		switch arguments[index] {
		case "--expect-resource-generation", "--expect-lease-epoch":
			index++
		default:
			forwarded = append(forwarded, arguments[index])
		}
	}
	forwarded = append(forwarded,
		"--expect-resource-generation", strconv.FormatUint(execution.identity.ResourceGeneration, 10),
		"--expect-lease-epoch", strconv.FormatUint(execution.identity.LeaseEpoch, 10),
	)
	return forwarded, nil
}

func (cli *CLI) probeTestVMPool(ctx context.Context, loaded config.Loaded) (*testvmsruntime.LeasePool, error) {
	probeContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := cli.projectDataPlane().Execute(probeContext, loaded.Context, ports.InstanceExecRequest{
		Command: []string{testvmsruntime.DefaultInstalledPath, "_test-vms-worker", "status"},
	})
	if err != nil {
		return nil, fmt.Errorf("read test VM broker status: %w", err)
	}
	if result.ExitCode != 0 {
		return nil, fmt.Errorf("read test VM broker status: exit status %d", result.ExitCode)
	}
	if len(result.Stdout) > testVMStatusMaxBytes {
		return nil, errors.New("test VM broker status exceeds the safe probe limit")
	}
	var response testVMStatusResponse
	if err := json.Unmarshal(result.Stdout, &response); err != nil {
		return nil, fmt.Errorf("decode test VM broker status: %w", err)
	}
	if response.SchemaVersion != testvmsruntime.LeaseProtocolVersion || response.Status != "ok" ||
		response.Pool == nil || (response.Pool.SchemaVersion != 1 && response.Pool.SchemaVersion != testvmsruntime.LeaseSchemaVersion && response.Pool.SchemaVersion != testvmsruntime.LeaseFencedSchemaVersion) ||
		response.Pool.ResourceType != "agent-e2e" || response.Pool.ResourceID != "test-vms" {
		return nil, errors.New("test VM broker returned an invalid status response")
	}
	if err := validateTestVMStatusSlots(response.Pool.Slots); err != nil {
		return nil, errors.New("test VM broker returned an invalid status response")
	}
	return response.Pool, nil
}

func (cli *CLI) probeTestVMSlot(ctx context.Context, loaded config.Loaded, slot int) (testvmsruntime.LeaseSlot, error) {
	pool, err := cli.probeTestVMPool(ctx, loaded)
	if err != nil {
		return testvmsruntime.LeaseSlot{}, err
	}
	wanted := fmt.Sprintf("slot-%03d", slot)
	for _, candidate := range pool.Slots {
		if candidate.SlotID == wanted {
			if pool.SchemaVersion == 1 {
				candidate.LegacyRetained = true
			}
			return candidate, nil
		}
	}
	return testvmsruntime.LeaseSlot{}, fmt.Errorf("test VM slot %d is not configured", slot)
}

func validateTestVMStatusSlots(slots []testvmsruntime.LeaseSlot) error {
	seen := make(map[int]struct{}, len(slots))
	for _, slot := range slots {
		const prefix = "slot-"
		if !strings.HasPrefix(slot.SlotID, prefix) {
			return errors.New("invalid slot id")
		}
		number, err := strconv.Atoi(strings.TrimPrefix(slot.SlotID, prefix))
		if err != nil || number < 1 || number > len(slots) ||
			slot.SlotID != fmt.Sprintf("slot-%03d", number) {
			return errors.New("invalid slot id")
		}
		if _, duplicate := seen[number]; duplicate {
			return errors.New("duplicate slot id")
		}
		seen[number] = struct{}{}
		switch slot.State {
		case testvmsruntime.SlotAvailable, testvmsruntime.SlotProvisioning,
			testvmsruntime.SlotHeld, testvmsruntime.SlotDraining,
			testvmsruntime.SlotQuarantined, testvmsruntime.SlotRecovering,
			testvmsruntime.SlotUnavailable:
		default:
			return errors.New("unknown slot state")
		}
	}
	return nil
}

func (execution *testVMExecution) actionPlan() (domain.ActionID, domain.ActionDelta, error) {
	if execution == nil {
		return "", domain.ActionDelta{}, errors.New("test-vms execution is required")
	}
	consequences := []string{"read the configured test VM lease pool"}
	switch execution.action {
	case "refresh":
		return "test-vms.refresh", domain.ActionDelta{Changed: true, Consequences: []string{
			"build and validate a new immutable base for " + execution.environment + " image=" + testVMImage(execution.image),
			"reserve builder resources; preserve active leases and the previous base on failure",
		}}, nil
	case "status":
		return "test-vms.status", domain.ActionDelta{Consequences: consequences}, nil
	case "retire-legacy":
		consequences = []string{
			fmt.Sprintf("permanently delete the stopped retained guest disks and snapshots of slot %d", execution.slot),
			"retained guest files cannot be recovered; subsequent leases start with clean disposable disks",
		}
		return "test-vms.retire-legacy", domain.ActionDelta{Changed: !execution.noOp, Consequences: consequences}, nil
	case "revoke":
		consequences = []string{
			fmt.Sprintf("fence and stop active lease slot %d", execution.slot),
			"delete disposable guest disks and snapshots after verified stop",
		}
		if execution.legacyRetained {
			consequences[1] = "retain legacy guest disks until explicit retirement"
		}
		return "test-vms.revoke", domain.ActionDelta{Changed: !execution.noOp, Consequences: consequences}, nil
	case "recover":
		consequences = []string{
			fmt.Sprintf("immediately recover quarantined lease slot %d", execution.slot),
			"save incident evidence, then stop and delete exact allocation-owned VM disks and snapshots",
			"verify empty working storage before publishing the slot as available",
		}
		if hold := execution.holdConsequence(); hold != "" {
			consequences = append(consequences, hold)
		}
		return "test-vms.recover", domain.ActionDelta{Changed: !execution.noOp, Consequences: consequences}, nil
	default:
		return "", domain.ActionDelta{}, fmt.Errorf(
			"%w: unknown test-vms action %q", domain.ErrActionPolicyInvalid, execution.action,
		)
	}
}

func (cli *CLI) executeTestVMs(
	ctx context.Context,
	orchestrator *application.Orchestrator,
	loaded config.Loaded,
	plan domain.OperationPlan,
	execution *testVMExecution,
	diagnostics io.Writer,
) (domain.AdapterResult, error) {
	if execution == nil {
		return domain.AdapterResult{}, errors.New("test-vms execution is required")
	}
	if execution.service != nil {
		if err := cli.profileService().CheckServiceSelection(ctx, loaded, execution.service); err != nil {
			return domain.AdapterResult{}, err
		}
	}
	if execution.snapshot != nil {
		current, err := cli.probeTestVMSlot(ctx, loaded, execution.slot)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if testVMSlotBinding(current) != testVMSlotBinding(*execution.snapshot) {
			return domain.AdapterResult{}, fmt.Errorf("%w: test VM slot changed after confirmation", domain.ErrPlanStale)
		}
	}
	if execution.poolSnapshot != nil {
		current, err := cli.probeTestVMPool(ctx, loaded)
		if err != nil {
			return domain.AdapterResult{}, err
		}
		if testVMPoolBinding(*current) != testVMPoolBinding(*execution.poolSnapshot) {
			return domain.AdapterResult{}, fmt.Errorf("%w: test VM pool changed after confirmation", domain.ErrPlanStale)
		}
	}
	if execution.noOp {
		return domain.AdapterResult{
			Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID, Status: "ok",
		}, nil
	}
	incusPort, _ := cli.statusPorts()
	instance, err := incusPort.Instance(ctx, loaded.Context.IncusProject, loaded.Context.YardInstanceName)
	if err != nil {
		return domain.AdapterResult{}, err
	}
	if !strings.EqualFold(instance.Status, "running") {
		return domain.AdapterResult{}, fmt.Errorf("yard %q must be running", loaded.Context.YardInstanceName)
	}
	argument := execution.action
	if execution.action == "revoke" {
		argument = fmt.Sprintf("revoke-slot-%d", execution.slot)
	} else if execution.action == "recover" {
		argument = fmt.Sprintf("recover-slot-%d", execution.slot)
	} else if execution.action == "retire-legacy" {
		argument = fmt.Sprintf("retire-legacy-slot-%d", execution.slot)
	}
	if execution.action == "refresh" {
		argument = "refresh-" + execution.environment
	}
	arguments := []string{argument}
	if execution.action == "refresh" {
		arguments = append(arguments, "--yes")
		if execution.image != "" {
			arguments = append(arguments, "--image", execution.image)
		}
	}
	if execution.action != "status" && execution.action != "refresh" {
		arguments = append(arguments,
			"--expect-resource-generation", strconv.FormatUint(execution.identity.ResourceGeneration, 10),
			"--expect-lease-epoch", strconv.FormatUint(execution.identity.LeaseEpoch, 10),
			"--yes",
		)
	}
	request := domain.AdapterRequest{
		Schema: domain.AdapterProtocolSchema, OperationID: plan.OperationID,
		Adapter: "test-vms", Action: execution.action, Arguments: arguments,
		Context: structuredCommandContext(loaded),
	}
	result, stderr, err := orchestrator.RunAdapter(ctx, plan, request, nil)
	if execution.action == "status" && execution.service != nil && err == nil {
		var response map[string]json.RawMessage
		if json.Unmarshal([]byte(stderr), &response) == nil {
			response["service"], _ = json.Marshal(execution.service.Record.Public)
			if payload, marshalErr := json.Marshal(response); marshalErr == nil {
				stderr = string(payload) + "\n"
			}
		}
	}
	if execution.action == "status" && !execution.json {
		var formatted bytes.Buffer
		if json.Indent(&formatted, []byte(stderr), "", "  ") == nil {
			stderr = formatted.String()
		}
	}
	writeAdapterDiagnostics(diagnostics, stderr)
	var exitErr *exec.ExitError
	if err != nil && errors.As(err, &exitErr) &&
		exitErr.ExitCode() == testvmsruntime.LeaseTargetStaleExitCode {
		return result, fmt.Errorf(
			"%w: test VM lease target changed after confirmation",
			domain.ErrPlanStale,
		)
	}
	if err == nil && result.Status == "ok" && execution.snapshot != nil {
		current, verifyErr := cli.probeTestVMSlot(ctx, loaded, execution.slot)
		if verifyErr != nil {
			return result, verifyErr
		}
		expectedGeneration := execution.identity.ResourceGeneration
		if execution.action == "recover" {
			expectedGeneration++
		}
		if expectedGeneration == 0 || current.State != testvmsruntime.SlotAvailable || current.LeaseID != "" || current.ResourceGeneration != expectedGeneration || current.LeaseEpoch != execution.identity.LeaseEpoch || (execution.action == "retire-legacy" && current.LegacyRetained) {
			return result, errors.New("test VM physical cleanup did not publish the approved available slot")
		}
	}
	return result, err
}

func testVMSlotBinding(slot testvmsruntime.LeaseSlot) string {
	// Heartbeat/deadline telemetry does not expand the captured allocation scope.
	slot.LastHeartbeatAt = time.Time{}
	slot.ExpiresAt = time.Time{}
	slot.NextRecoveryAt = time.Time{}
	return appoperation.StateDigest(slot)
}
func testVMPoolBinding(pool testvmsruntime.LeasePool) string {
	var bindings []string
	for _, slot := range pool.Slots {
		bindings = append(bindings, testVMSlotBinding(slot))
	}
	return appoperation.StateDigest(bindings)
}
func (execution *testVMExecution) binding() string {
	if execution.service != nil {
		copy := *execution
		copy.service = nil
		return appoperation.StateDigest(struct {
			Service any
			Slot    string
		}{execution.service.Record, copy.binding()})
	}
	if execution.snapshot != nil {
		return testVMSlotBinding(*execution.snapshot)
	}
	if execution.poolSnapshot != nil {
		return testVMPoolBinding(*execution.poolSnapshot)
	}
	return appoperation.StateDigest(struct{ Action, Environment, Image string }{execution.action, execution.environment, testVMImage(execution.image)})
}
func (execution *testVMExecution) steps() []domain.OperationStep {
	if execution.service != nil && execution.action != "status" {
		copy := *execution
		copy.service = nil
		return append([]domain.OperationStep{execution.service.OperationStep()}, copy.steps()...)
	}
	decision := domain.StepApply
	if execution.noOp {
		decision = domain.StepSkip
	}
	if execution.action == "status" {
		return nil
	}
	if execution.action == "refresh" {
		return []domain.OperationStep{{ID: "base", Target: "test-vms/base/" + execution.environment + "/" + testVMImage(execution.image), Observed: "captured active lease pool", Desired: "validated immutable base for approved environment; active allocations retained", Decision: decision, Preconditions: []string{"captured pool allocation identities remain unchanged"}, Verify: "native base validation succeeds before immutable publication", Consequence: "publish the validated immutable test VM base while retaining active allocations"}}
	}
	observed := "captured lease identity"
	if execution.snapshot != nil {
		observed = string(execution.snapshot.State) + " generation=" + strconv.FormatUint(execution.snapshot.ResourceGeneration, 10) + " epoch=" + strconv.FormatUint(execution.snapshot.LeaseEpoch, 10)
	}
	desired := "available; disposable owned guest disks and snapshots absent"
	if execution.noOp && execution.snapshot != nil && execution.snapshot.State == testvmsruntime.SlotRecovering {
		desired = "existing native recovery retained"
	}
	if execution.legacyRetained && execution.action == "revoke" {
		desired = "available; legacy retained disks preserved"
	}
	_, delta, err := execution.actionPlan()
	if err != nil {
		return nil // The plan's own assessment reports the unknown action.
	}
	return []domain.OperationStep{{ID: "slot", Target: fmt.Sprintf("test-vms/slot-%03d", execution.slot), Observed: observed, Desired: desired, Decision: decision, Preconditions: []string{"captured resource generation and lease epoch match native CAS"}, Verify: "native stop/empty-storage verification and available pool status", Consequence: strings.Join(delta.Consequences, "; ")}}
}

// holdConsequence warns that a recovery lifts the slot's loop-protection hold.
func (execution *testVMExecution) holdConsequence() string {
	if execution.action != "recover" || execution.snapshot == nil || !execution.snapshot.HoldUntil.After(time.Now()) {
		return ""
	}
	return fmt.Sprintf("lift the loop-protection hold that keeps slot %d until %s; further quarantines start a longer hold",
		execution.slot, execution.snapshot.HoldUntil.UTC().Format(time.RFC3339))
}

func testVMImage(image string) string {
	if image == "" {
		return testvmsruntime.DefaultImage
	}
	return image
}
