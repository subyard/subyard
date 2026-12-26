package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/application/hosts"
	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

type configSourceRepairRequest struct {
	settings.RepairRequest
	check, yes, local bool
}

func parseConfigAliasRepair(arguments []string) (configSourceRepairRequest, error) {
	request := configSourceRepairRequest{}
	var positional []string
	for index := 0; index < len(arguments); index++ {
		switch argument := arguments[index]; argument {
		case "--scope":
			if request.Scope != "" || index+1 == len(arguments) {
				return request, errors.New("one explicit --scope host, shared or yard is required")
			}
			index++
			request.Scope = config.SettingScope(arguments[index])
		case "--local":
			request.local = true
		case "--check":
			request.check = true
		case "--yes", "-y":
			request.yes = true
		default:
			if strings.HasPrefix(argument, "--") {
				return request, errors.New("repair-alias accepts only explicit desired pairs, --scope, --local, --check and --yes")
			}
			positional = append(positional, argument)
		}
	}
	if !request.local || request.Scope != config.ScopeHost && request.Scope != config.ScopeShared && request.Scope != config.ScopeYard {
		return request, errors.New("repair-alias requires --local and one explicit --scope host, shared or yard")
	}
	if len(positional) == 0 || len(positional)%2 != 0 || len(positional) > 8 {
		return request, errors.New("repair-alias requires one to four explicit canonical SETTING VALUE pairs")
	}
	seen := map[string]bool{}
	for index := 0; index < len(positional); index += 2 {
		name := positional[index]
		if !slices.Contains([]string{"YARD_IMAGE", "YARD_IMAGE_FALLBACK"}, name) && !settings.SelectionSetting(name) || seen[name] {
			return request, errors.New("repair-alias accepts each supported non-sensitive canonical alias family at most once")
		}
		seen[name] = true
		request.Choices = append(request.Choices, settings.Choice{Name: name, Value: positional[index+1]})
	}
	return request, nil
}

func (cli *CLI) inspectConfigSourceAdmission(ctx context.Context, runtime hosts.SourceInspector) (releasetransition.SourceAdmission, error) {
	options, available, err := cli.mutationGateReleaseOptions()
	if err != nil || !available {
		return releasetransition.SourceAdmission{}, errors.New("source repair requires verified installed release metadata")
	}
	return runtime.InspectSourceAdmission(ctx, options.RuntimeRoot, options.ConfigHome)
}

func (cli *CLI) runConfigAliasRepair(ctx context.Context, yard string, arguments []string, assumeYes bool) int {
	request, err := parseConfigAliasRepair(arguments)
	if err != nil {
		cli.errorf("config repair-alias: %v", err)
		return 2
	}
	return cli.runConfigSourceRepair(ctx, yard, request, assumeYes)
}

func (cli *CLI) runConfigValidate(yard string, arguments []string) int {
	all, structured := false, false
	for _, argument := range arguments {
		switch argument {
		case "--all-local":
			all = true
		case "--json":
			structured = true
		default:
			cli.errorf("config validate accepts --all-local and --json")
			return 2
		}
	}
	if !domain.SafeName(yard) {
		cli.errorf("config validate requires a plain local yard name")
		return 2
	}
	values := cli.settingsService().SourceEnvironment()
	home, err := config.ResolveConfigHome(values["SUBYARD_OPERATOR_HOME"], values)
	if err != nil {
		diagnostic := config.Diagnose("", err)
		message := "local configuration root is unavailable: " + diagnostic.Message("an input is invalid or unavailable")
		if structured {
			type row struct {
				Yard       string `json:"yard"`
				Valid      bool   `json:"valid"`
				Diagnostic string `json:"diagnostic"`
				Retry      string `json:"retry,omitempty"`
			}
			_ = json.NewEncoder(cli.options.Stdout).Encode(struct {
				SchemaVersion  int   `json:"schemaVersion"`
				Configurations []row `json:"configurations"`
			}{1, []row{{Yard: yard, Diagnostic: message, Retry: strings.Join(diagnostic.Next, "; ")}}})
			return 1
		}
		cli.errorf("config validate: %s", message)
		for _, next := range diagnostic.Next {
			cli.errorf("Next: %s", next)
		}
		return 1
	}
	names := []string{yard}
	if all {
		names, err = config.LocalBatchYardNames(home)
	}
	type row struct {
		Yard       string   `json:"yard"`
		Valid      bool     `json:"valid"`
		Diagnostic string   `json:"diagnostic,omitempty"`
		Retry      string   `json:"retry,omitempty"`
		Deprecated []string `json:"deprecated,omitempty"`
		Dead       []string `json:"deadAssignments,omitempty"`
		Ignored    []string `json:"ignored,omitempty"`
	}
	var rows []row
	failed := err != nil
	if err != nil {
		rows = append(rows, row{Diagnostic: "local registration inventory is invalid or unavailable",
			Retry: "restore access to the local registration inventory, then run config validate --all-local"})
	}
	for _, source := range config.CheckSources(config.LoadOptions{RepositoryRoot: cli.options.RepositoryRoot, OperatorHome: values["SUBYARD_OPERATOR_HOME"], Environment: values}, names, all) {
		loaded, err := source.Loaded, source.Err
		result := row{Yard: source.Yard, Valid: err == nil}
		for _, assignment := range loaded.DeadAssignments() {
			result.Dead = append(result.Dead, assignment.String())
		}
		for _, assignment := range loaded.DeprecatedAssignments() {
			result.Deprecated = append(result.Deprecated, assignment.String())
		}
		for _, assignment := range loaded.IgnoredAssignments() {
			result.Ignored = append(result.Ignored, assignment.String())
		}
		if err != nil {
			failed = true
			result.Diagnostic = (settings.ProspectiveError{Home: home, Cause: err}).Error()
			result.Retry = config.SourceRetry(home, source.Yard, err)
		}
		rows = append(rows, result)
	}
	if structured {
		if err := json.NewEncoder(cli.options.Stdout).Encode(struct {
			SchemaVersion  int   `json:"schemaVersion"`
			Configurations []row `json:"configurations"`
		}{1, rows}); err != nil {
			return 1
		}
	} else {
		for _, result := range rows {
			if result.Valid {
				fmt.Fprintf(cli.options.Stdout, "yard %s: configuration schema valid\n", result.Yard)
				for _, note := range result.Dead {
					fmt.Fprintf(cli.options.Stdout, "  %s\n", note)
				}
				for _, note := range result.Deprecated {
					fmt.Fprintf(cli.options.Stdout, "  deprecated: %s\n", note)
				}
				for _, note := range result.Ignored {
					fmt.Fprintf(cli.options.Stdout, "  ignored: %s\n", note)
				}
			} else if result.Yard == "" {
				fmt.Fprintf(cli.options.Stdout, "%s\nRetry: %s\n", result.Diagnostic, result.Retry)
			} else {
				fmt.Fprintf(cli.options.Stdout, "yard %s: %s\nRetry: %s\n", result.Yard, result.Diagnostic, result.Retry)
			}
		}
	}
	if failed {
		return 1
	}
	return 0
}

func (cli *CLI) runConfigSourceRepair(ctx context.Context, yard string, request configSourceRepairRequest, assumeYes bool) int {
	repair, err := cli.settingsService().PlanSourceRepair(ctx, yard, request.RepairRequest)
	if err != nil {
		var refusal settings.RepairRefusal
		if errors.As(err, &refusal) {
			cli.errorf("%s", refusal.Text)
			if refusal.Usage {
				return 2
			}
			return 1
		}
		cli.errorf("%s: %v", request.Command(), err)
		var invalid settings.InvalidSource
		if errors.As(err, &invalid) {
			cli.reportConfigNext(invalid.ProspectiveError)
		}
		return 1
	}
	defer repair.Close()
	fmt.Fprintln(cli.options.Stdout, repair.Consequence)
	if request.check {
		fmt.Fprintln(cli.options.Stdout, "Prospective scoped configuration is valid; source repair has not been applied.")
		return 0
	}
	cli.ensureOperationID()
	operation := "repair-alias"
	if request.Selection {
		operation = "reduce-selection"
	}
	if !cli.planConfigAction(ctx, repair.Loaded, operation, assumeYes || request.yes || cli.env["ASSUME_YES"] == "1", !repair.Changed, repair.Consequence) {
		return 1
	}
	if err := repair.Apply(ctx); err != nil {
		cli.errorf("%s: %v", request.Command(), err)
		return 1
	}
	if request.Selection {
		fmt.Fprintln(cli.options.Stdout, "Reduced persistent selection stored. The interrupted activation remains pending; inspect a fresh sealed-owner migrate plan and consent before recovery.")
	} else {
		fmt.Fprintln(cli.options.Stdout, "Configuration source is canonical and schema-valid. Assess runtime readiness separately with the sealed owner.")
	}
	return 0
}
