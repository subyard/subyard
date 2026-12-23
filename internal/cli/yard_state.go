package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/application/readiness"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// readiness keeps this owner's recorded yard readiness with this invocation's ports.
func (cli *CLI) readiness() readiness.Service {
	home := cli.hostDataHome()
	if cli.coldNative {
		home = ""
	}
	worker := cli.native().YardStateWorker(environmentList(cli.baseEnv, nil))
	userManager := worker.UserManager
	if cli.yardStateSystemd != nil {
		userManager = cli.yardStateSystemd
	}
	return readiness.Service{
		DataHome: home, Engine: Version, Now: cli.yardStateNow,
		Incus: func() ports.IncusReader {
			incusPort, _ := cli.statusPorts()
			return incusPort
		},
		WriteAdmission: cli.yardStateWriteAdmission,
		OwnerEpoch:     uninstall.ReadOwnerEpoch,
		Base:           func() (config.Loaded, error) { return cli.loadContext("default") },
		LoadYard:       cli.loadInventoryLoaded,
		Facts:          func(loaded config.Loaded) ports.StatusFactsReader { return cli.statusFacts(loaded, "") },
		WorkerProgram:  cli.options.YardStateWorker, StartWorker: worker.Start, StartRefresh: cli.yardStateRefresh,
		UserManager: userManager, RepositoryRoot: cli.options.RepositoryRoot, Environment: cli.env,
		Requested: &cli.yardStateRequested, Bumped: &cli.yardStateBumped,
	}
}

func (cli *CLI) yardStateNow() time.Time {
	if cli.options.Clock != nil {
		return cli.options.Clock.Now()
	}
	return time.Now()
}

// printYardStateSummary prints a local yard's summary row: drift, a security
// failure, or data that is stale or pending. A clean current yard prints
// nothing, and unknown probes belong to detailed status. The first yard that
// needs it starts the refresh.
func (cli *CLI) printYardStateSummary(ctx context.Context, yard domain.Context) {
	state, ok := cli.readiness().Summary(ctx, yard)
	if !ok {
		return
	}
	refresh := "refresh unavailable"
	if cli.yardStateRequested {
		refresh = "refresh started"
	}
	cli.printYardReadinessRow(state, refresh, cli.options.Program+" -Y "+yard.YardName+" status")
}

// printYardReadinessRow prints a yard's summary row from its condensed check:
// only drift, a security failure, or stale or pending data print.
func (cli *CLI) printYardReadinessRow(readiness domain.OwnerYardReadiness, refresh, details string) {
	if readiness.Freshness == domain.ReadinessAbsent || readiness.ObservedAt == nil {
		fmt.Fprintf(cli.options.Stdout, "  checks   pending  (%s)\n", refresh)
		return
	}
	label := "checks"
	if readiness.Findings != 0 || readiness.SecurityFail {
		label = "drift"
	}
	if readiness.Freshness == domain.ReadinessOutdated {
		fmt.Fprintf(cli.options.Stdout, "  %-8s recheck pending after a change  (%s)\n", label, refresh)
		return
	}
	if label == "checks" && readiness.Freshness == domain.ReadinessCurrent {
		return
	}
	var summary []string
	if readiness.Findings == 1 {
		summary = append(summary, "1 finding")
	} else if readiness.Findings > 1 {
		summary = append(summary, fmt.Sprintf("%d findings", readiness.Findings))
	}
	if readiness.SecurityFail {
		summary = append(summary, "security FAIL")
	}
	if len(summary) == 0 {
		summary = append(summary, "ready")
	}
	detail := "as of " + yardStateTime(*readiness.ObservedAt, cli.yardStateNow())
	if readiness.Freshness == domain.ReadinessStale {
		detail += ", stale, " + refresh
	}
	if label == "drift" {
		detail += "; details: " + details
	}
	fmt.Fprintf(cli.options.Stdout, "  %-8s %s  (%s)\n", label, strings.Join(summary, ", "), detail)
}

// yardStateTime is the local observation time, with its date once the data is
// older than a day.
func yardStateTime(observed, now time.Time) string {
	if now.Sub(observed) > 24*time.Hour {
		return observed.Local().Format("2006-01-02 15:04")
	}
	return observed.Local().Format("15:04")
}
