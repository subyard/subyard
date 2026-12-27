package cli

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/audit"
)

type hostLogOptions struct {
	mode  string
	lines int // Zero without -n.
	run   string
	help  bool
}

func (cli *CLI) runHostLogs(arguments []string) int {
	options, err := parseHostLogOptions(arguments)
	if err != nil {
		cli.errorf("logs: %v", err)
		return 2
	}
	if options.help {
		mode := options.mode
		if mode == "--runs" {
			mode = "--runs [RUN]"
		}
		fmt.Fprintf(cli.options.Stdout, "Usage: %s logs %s [-n LINES]\n", cli.options.Program, mode)
		return 0
	}
	home := cli.hostDataHome()
	if home == "" {
		cli.errorf("logs: Subyard data home is unavailable")
		return 1
	}
	if options.mode == "--runs" && options.run != "" {
		return cli.printRunOutput(home, options.run, options.lines)
	}
	if options.lines == 0 {
		options.lines = 20
	}
	if options.mode == "--runs" {
		records, err := (audit.RunHistory{Home: home}).Read(options.lines)
		if err != nil {
			cli.errorf("logs: read run history: %v", err)
			return 1
		}
		for _, record := range records {
			fmt.Fprintf(cli.options.Stdout, "%s run=%s yard=%s command=%s status=%s operation=%s\n",
				record.StartedAt.Format(time.RFC3339), record.RunID, record.Yard, record.Command, record.Status, record.OperationID)
		}
		return 0
	}
	if options.mode == "--rpc" {
		records, err := (audit.RPCErrorLog{Home: home}).Read(options.lines)
		if err != nil {
			cli.errorf("logs: read RPC errors: %v", err)
			return 1
		}
		for _, record := range records {
			fmt.Fprintf(cli.options.Stdout, "%s request=%s", record.At.Format(time.RFC3339), printable(record.Request))
			if record.Operation != "" && record.Operation != record.Request {
				fmt.Fprintf(cli.options.Stdout, " operation=%s", printable(record.Operation))
			}
			fmt.Fprintf(cli.options.Stdout, " method=%s code=%s -- %s\n",
				printable(record.Method), printable(record.Code), printable(record.Error))
		}
		return 0
	}
	if options.mode == "--audit" {
		lines, err := audit.ReadAuditLines(home, options.lines)
		if err != nil {
			cli.errorf("logs: read audit history: %v", err)
			return 1
		}
		for _, line := range lines {
			fmt.Fprintln(cli.options.Stdout, line)
		}
		return 0
	}
	records, err := (audit.UpdateHistory{Home: home}).Read(options.lines)
	if err != nil {
		cli.errorf("logs: read update history: %v", err)
		return 1
	}
	for _, record := range records {
		fmt.Fprintf(cli.options.Stdout,
			"%s attempt=%s operation=%s direction=%s status=%s phase=%s source=%s target=%s",
			record.StartedAt.Format(time.RFC3339), record.AttemptID, record.OperationID,
			record.Direction, record.Status, record.Phase,
			firstNonempty(record.SourceVersion, record.SourceRelease, "unknown"),
			firstNonempty(record.TargetVersion, record.TargetRelease, "unknown"),
		)
		if record.ErrorCode != "" {
			fmt.Fprintf(cli.options.Stdout, " code=%s", record.ErrorCode)
		}
		fmt.Fprintln(cli.options.Stdout)
		for _, event := range record.Events {
			fmt.Fprintf(cli.options.Stdout, "  %s phase=%s status=%s",
				event.At.Format(time.RFC3339), event.Phase, event.Status)
			if event.ErrorCode != "" {
				fmt.Fprintf(cli.options.Stdout, " code=%s", event.ErrorCode)
			}
			fmt.Fprintln(cli.options.Stdout)
		}
	}
	return 0
}

// printRunOutput shows the kept output of one run, or its last lines.
func (cli *CLI) printRunOutput(home, run string, limit int) int {
	records, err := (audit.RunHistory{Home: home}).Read(math.MaxInt)
	if err != nil {
		cli.errorf("logs: read run history: %v", err)
		return 1
	}
	index := slices.IndexFunc(records, func(record audit.RunRecord) bool { return record.RunID == run })
	if index < 0 {
		cli.errorf("logs: no run %q is kept; list the runs with: %s logs --runs", run, cli.options.Program)
		return 1
	}
	record := records[index]
	if record.Output == "" {
		cli.errorf("logs: run %s has the status %s and no kept output", run, record.Status)
		return 1
	}
	lines := strings.Split(strings.TrimSuffix(record.Output, "\n"), "\n")
	if limit > 0 && limit < len(lines) {
		lines = lines[len(lines)-limit:]
	} else if record.Truncated {
		fmt.Fprintln(cli.options.Stdout, "(the beginning of the output was not kept)")
	}
	fmt.Fprintln(cli.options.Stdout, strings.Join(lines, "\n"))
	return 0
}

func parseHostLogOptions(arguments []string) (hostLogOptions, error) {
	result := hostLogOptions{}
	for index := 0; index < len(arguments); index++ {
		switch argument := arguments[index]; argument {
		case "--updates", "--audit", "--rpc", "--runs":
			if result.mode != "" && result.mode != argument {
				return hostLogOptions{}, errors.New("choose exactly one of --updates, --audit, --rpc or --runs")
			}
			result.mode = argument
		case "-n":
			index++
			if index >= len(arguments) {
				return hostLogOptions{}, errors.New("-n needs a positive number")
			}
			lines, err := strconv.Atoi(arguments[index])
			if err != nil || lines < 1 || lines > 1000 {
				return hostLogOptions{}, errors.New("-n needs a number from 1 to 1000")
			}
			result.lines = lines
		case "-y", "--yes":
		case "-h", "--help":
			result.help = true
		case "-f":
			return hostLogOptions{}, errors.New("-f is supported only for yard runtime logs")
		default:
			if strings.HasPrefix(argument, "-") {
				return hostLogOptions{}, fmt.Errorf("unknown option %q", argument)
			}
			if result.run != "" {
				return hostLogOptions{}, errors.New("choose at most one run")
			}
			result.run = argument
		}
	}
	if result.mode == "" {
		return hostLogOptions{}, errors.New("host log selector is required")
	}
	if result.run != "" && result.mode != "--runs" {
		return hostLogOptions{}, errors.New("host logs do not accept a systemd unit")
	}
	return result, nil
}

// printable escapes control and format characters, so a record stays one
// terminal line that cannot carry escape sequences.
func printable(value string) string {
	quoted := strconv.Quote(value)
	return quoted[1 : len(quoted)-1]
}

// hostDataHome is the absolute Subyard data home of this host, or empty.
func (cli *CLI) hostDataHome() string {
	home := cli.env["SUBYARD_HOME"]
	if home == "" {
		operatorHome := firstNonempty(cli.env["SUBYARD_OPERATOR_HOME"], cli.env["HOME"])
		if operatorHome != "" {
			home = filepath.Join(operatorHome, ".subyard")
		}
	}
	if !filepath.IsAbs(home) {
		return ""
	}
	return home
}

func firstNonempty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
