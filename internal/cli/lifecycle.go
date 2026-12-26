package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/application/lifecycle"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

func prepareLifecycleExecution(
	definition command.Definition,
	arguments []string,
) (*lifecycle.Execution, error) {
	if definition.Family != command.FamilyLifecycle ||
		(definition.Name != "start" && definition.Name != "stop") {
		return nil, errors.New("invalid lifecycle command")
	}
	force, err := grammar.ParsePower(definition.Name, arguments)
	if err != nil {
		return nil, err
	}
	return &lifecycle.Execution{Action: definition.Name, Force: force}, nil
}

// yardLifecycle changes the power of a yard with this invocation's ports.
func (cli *CLI) yardLifecycle(loaded config.Loaded) lifecycle.Service {
	incusPort, _ := cli.statusPorts()
	return lifecycle.Service{
		Loaded: loaded, Incus: incusPort,
		Network:        func() *yardnetwork.Service { return cli.networkService([]domain.Context{loaded.Context}) },
		InstalledOwner: func(ctx context.Context) domain.YardOwner { return cli.physicalOwner(ctx, loaded) },
		NativeAdapters: cli.options.AdapterRunner == nil, NativePolicy: cli.options.NetworkPolicy == nil,
		AdapterContext: structuredAdapterContext, DispatcherPath: cli.options.DispatcherPath,
		CompleteDiskTmp: func(ctx context.Context, guard func() error) (bool, error) {
			return cli.completeDiskTmp(ctx, loaded, guard)
		},
		Profiles: cli.startedProfiles(),
	}
}

// lifecycleRun carries out a confirmed action, reporting to diagnostics.
func (cli *CLI) lifecycleRun(action string, orchestrator *application.Orchestrator, plan domain.OperationPlan, diagnostics io.Writer) lifecycle.Run {
	return lifecycle.Run{
		Orchestrator: orchestrator, Plan: plan,
		Privileges: lifecyclePrivileges{cli: cli, action: action, diagnostics: diagnostics},
		Reporter:   lifecycleReporter{output: diagnostics},
	}
}

func (cli *CLI) lifecyclePowerService() (application.PowerService, error) {
	incusPort, _ := cli.statusPorts()
	return lifecycle.PowerService(incusPort)
}

// lifecyclePrivileges asks on the operator's terminal and explains itself in
// diagnostics.
type lifecyclePrivileges struct {
	cli         *CLI
	action      string
	diagnostics io.Writer
}

func (privileges lifecyclePrivileges) NetworkManagerActive(ctx context.Context) (bool, error) {
	return privileges.cli.networkManagerActive(ctx)
}

func (privileges lifecyclePrivileges) PrepareNetworkManager(ctx context.Context) error {
	return privileges.cli.prepareStartNetworkManagerPrivileges(
		ctx, privileges.diagnostics, privileges.cli.effectiveUID(), privileges.action)
}

func (privileges lifecyclePrivileges) PrepareSudo(ctx context.Context) error {
	return privileges.cli.prepareSudoPrivileges(
		ctx, privileges.diagnostics, privileges.cli.effectiveUID(), privileges.action)
}

func (privileges lifecyclePrivileges) SudoPreauthorized() bool {
	return privileges.cli.sudoPreauthorized()
}

type lifecycleReporter struct{ output io.Writer }

func (reporter lifecycleReporter) Diagnostics(value string) {
	writeAdapterDiagnostics(reporter.output, value)
}

func (reporter lifecycleReporter) Started(yard domain.Context) {
	fmt.Fprintf(reporter.output, "  [ ok ] %s started (desired=running)\n", yard.YardInstanceName)
}

func (reporter lifecycleReporter) Stopped(yard domain.Context) {
	fmt.Fprintf(reporter.output, "  [ ok ] %s stopped (desired=stopped)\n", yard.YardInstanceName)
}

func (reporter lifecycleReporter) StopRecorded(yard domain.Context) {
	fmt.Fprintf(reporter.output, "  [ ok ] %s was already stopped; recorded as stopped (desired=stopped)\n", yard.YardInstanceName)
}

func (reporter lifecycleReporter) PublicationRetryPending(yard domain.Context, addresses []string, cause error) {
	fmt.Fprintf(reporter.output, "warning: yard %s: publication on %s waits for its address and its retry is not scheduled: %v; run yard -Y %s start in an operator terminal, or yard -Y %s init if that fails too\n",
		yard.YardName, strings.Join(addresses, ", "), cause, yard.YardName, yard.YardName)
}

func (reporter lifecycleReporter) DiskTmpActive(yard domain.Context) {
	fmt.Fprintf(reporter.output, "  [ ok ] %s restarted; disk-backed /tmp is active (desired=running)\n", yard.YardInstanceName)
}

func (reporter lifecycleReporter) DiskTmpPending(yard domain.Context, cause error) {
	fmt.Fprintf(reporter.output, "warning: yard %s: disk-/tmp completion pending: %v; run yard update --yes\n", yard.YardName, cause)
}

func (reporter lifecycleReporter) WaitingForProfiles() {
	fmt.Fprintln(reporter.output, "  waiting for installed profile services")
}
