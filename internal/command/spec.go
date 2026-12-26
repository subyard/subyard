package command

import (
	"fmt"
	"slices"
	"strings"
)

// Spec is the typed declaration of one registry row: how admission classifies
// each of its verbs and options. The family's Traits hold the rest of its policy.
// The grammar reads the verb classes through VerbReads; the tests pin the
// declarations to the registry and the golden command table.
type Spec struct {
	// Verbs maps each registry verb, or "" for a command without verbs, to
	// VerbRead, VerbWrite, VerbEarly or the repair member its parser declares.
	Verbs map[string]string
	// Options maps each registry option to OptionRead (the invocation reads),
	// OptionValue (it takes a value) or OptionFlag. It also names the options a
	// parser takes without a registry entry, so that their values are known.
	Options map[string]string
}

const (
	VerbRead  = "read"
	VerbWrite = "write"
	// VerbEarly is dispatched before the release gate.
	VerbEarly = "early"

	OptionRead  = "read"
	OptionValue = "value"
	OptionFlag  = "flag"
)

func options(names ...string) map[string]string {
	result := map[string]string{"--yes": OptionFlag, "--help": OptionRead}
	for _, name := range names {
		class := OptionFlag
		if kind, option, found := strings.Cut(name, ":"); found {
			class, name = kind, option
		}
		result[name] = class
	}
	return result
}

func verbs(class string, names ...string) map[string]string {
	result := map[string]string{}
	for _, name := range names {
		result[name] = class
	}
	return result
}

func only(class string) map[string]string { return map[string]string{"": class} }

// specs has one entry per row of the shipped registry.
var specs = map[string]Spec{
	"check":       {only(VerbRead), options("--json", "--host")},
	"security":    {only(VerbRead), options("--quiet", "--require-live")},
	"network":     {map[string]string{"status": VerbRead, "link": VerbWrite, "unlink": VerbWrite, "isolation": VerbWrite, "reconcile": VerbWrite}, options("--json", "value:--port")},
	"init":        {only("init"), options("--configs", "--reset", "value:--profile", "--adopt")},
	"start":       {only("start"), options()},
	"status":      {only(VerbRead), options("--all", "--refresh")},
	"space":       {only(VerbRead), options("--refresh")},
	"cleanup":     {only(VerbWrite), options("--soft", "--hard")},
	"logs":        {only(VerbRead), options("-f", "value:-n", "--updates", "--audit", "--rpc")},
	"usage":       {only(VerbRead), options()},
	"keys":        {verbs(VerbWrite, "trust", "untrust", "add", "import", "list", "status", "history", "sync", "auto-sync", "materialize", "rotate", "rollback", "revoke", "delete", "resolve", "move"), options("value:--kind", "value:--zone", "value:--consumer", "value:--file", "--local-only", "--exclusive", "--dry-run", "--manual-only", "--all", "--now", "value:--label", "value:--choose", "--rotate")},
	"access":      {map[string]string{"add": VerbWrite, "list": VerbRead, "revoke": VerbWrite}, options("value:--key", "value:--label", "--json")},
	"ssh-agent":   {map[string]string{"unlock": VerbWrite, "status": VerbRead, "lock": VerbRead}, options("value:--key", "value:--ttl", "--json")},
	"shell":       {only("shell"), options("--root")},
	"provision":   {only(VerbWrite), options("-l", "--list", "value:--scope", "--git")},
	"service":     {verbs(VerbWrite, "register", "install", "start", "stop", "update", "remove"), options("value:--owner", "value:--pool", "value:--yard")},
	"test-vms":    {map[string]string{"logs": VerbRead, "status": VerbRead, "refresh": VerbWrite, "revoke": VerbWrite, "recover": VerbWrite, "retire-legacy": VerbWrite}, options("value:--owner", "value:--pool", "value:--slot", "value:-n", "-f", "--json")},
	"stop":        {only("stop"), options("--force")},
	"teardown":    {only("teardown"), options("--keep-data", "--reset-config", "--full")},
	"sync":        {only(VerbWrite), options("value:--name", "value:--target")},
	"bind":        {only(VerbWrite), options("value:--name", "value:--target")},
	"clone":       {only(VerbWrite), options("value:--name", "value:--target")},
	"list":        {only(VerbRead), options("--live", "--complete-yards", "--complete-projects", "--complete-profiles")},
	"code":        {only(VerbWrite), options()},
	"codex":       {verbs(VerbRead, "export", "open"), options("--check", "value:--config")},
	"export":      {only(VerbWrite), options()},
	"remove":      {only(VerbWrite), options("--soft", "--purge")},
	"up":          {only(VerbWrite), options("--rebuild")},
	"down":        {only(VerbWrite), options()},
	"info":        {only(VerbRead), options()},
	"yards":       {only(VerbRead), options("-v", "--verbose", "--json")},
	"rename":      {only(VerbEarly), options("read:--check")},
	"host":        {map[string]string{"add": VerbWrite, "list": VerbRead, "rename": VerbWrite, "remove": VerbWrite, "repair": VerbWrite}, options("value:--source-host-id")},
	"remote":      {verbs(VerbWrite, "add", "repair-key", "remove", "list"), options("value:--yard")},
	"update":      {only(VerbWrite), options("read:--check", "--json", "value:--version", "--offline", "--rollback", "--force", "value:--channel", "value:--runtime-root")},
	"migrate":     {only(VerbWrite), options("--check", "--json")},
	"version":     {only(VerbRead), options()},
	"integration": {map[string]string{"enable": VerbWrite, "disable": "integration disable", "status": VerbRead}, options("--json")},
	"profile":     {map[string]string{"list": VerbRead, "enable": VerbWrite, "disable": "profile disable", "setup": VerbWrite, "status": VerbRead}, options("--json", "value:--scope", "--local", "--git", "value:--field")},
	"config": {map[string]string{"fields": VerbRead, "show": VerbRead, "paths": VerbRead, "validate": VerbEarly, "repair-alias": VerbEarly, "reduce-selection": VerbEarly,
		"set": "config", "unset": "config", "import": "config", "edit": "config", "repair-registration": VerbWrite, "status": VerbRead, "apply": "config", "sync": "config"},
		options("--all-local", "--json", "--check", "--adopt", "value:--host-id", "value:--checkout", "--set-aside", "--offline", "--apply", "--init", "value:--scope", "--local", "--git", "--pull", "value:-m", "value:--message")},
	"help":                {only(VerbRead), map[string]string{}},
	"rpc":                 {only(VerbWrite), map[string]string{"--stdio": OptionFlag, "--protected-input": OptionFlag, "--root-password": OptionFlag}},
	"svc":                 {only(VerbWrite), options()},
	"_info":               {only(VerbRead), map[string]string{}},
	"_authorize":          {only(VerbWrite), map[string]string{}},
	"_state":              {only(VerbWrite), map[string]string{}},
	"_project-state":      {only(VerbWrite), map[string]string{}},
	"_migrate":            {verbs(VerbWrite, "paths", "check"), map[string]string{}},
	"_release-transition": {only(VerbWrite), map[string]string{}},
	"_vm-start-policy":    {only(VerbWrite), map[string]string{}},
	"_keys-exchange":      {only(VerbWrite), map[string]string{}},
	"_keys-auto-sync":     {only(VerbWrite), map[string]string{}},
	"_keys-init":          {only(VerbWrite), map[string]string{}},
}

// VerbReads reports a verb the shipped row's Spec declares a reader.
func VerbReads(name, verb string) bool {
	spec, ok := specs[name]
	return ok && spec.Verbs[verb] == VerbRead
}

// SpecOf returns the declaration of a shipped registry row.
func SpecOf(name string) (Spec, bool) {
	spec, ok := specs[name]
	if !ok {
		return Spec{}, false
	}
	return Spec{Verbs: clone(spec.Verbs), Options: clone(spec.Options)}, true
}

func clone(values map[string]string) map[string]string {
	result := make(map[string]string, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}

// Specs checks the manifest against the declarations: every row with a Spec
// classifies each of its verbs and options. A complete manifest, such as the
// shipped registry, also has a row for every Spec and a Spec for every row.
func (manifest Manifest) Specs(complete bool) error {
	var refusals []string
	seen := map[string]bool{}
	for _, definition := range manifest.commands {
		seen[definition.Name] = true
		spec, ok := specs[definition.Name]
		if !ok {
			if complete {
				refusals = append(refusals, fmt.Sprintf("registry row %q has no command spec", definition.Name))
			}
			continue
		}
		rowVerbs := definition.Verbs
		if len(rowVerbs) == 0 {
			rowVerbs = []string{""}
		}
		for _, verb := range rowVerbs {
			if _, ok := spec.Verbs[verb]; !ok {
				refusals = append(refusals, fmt.Sprintf("%s verb %q is unclassified", definition.Name, verb))
			}
		}
		for _, option := range definition.Options {
			if _, ok := spec.Options[option]; !ok {
				refusals = append(refusals, fmt.Sprintf("%s option %q is unclassified", definition.Name, option))
			}
		}
		if complete {
			for verb := range spec.Verbs {
				if !slices.Contains(rowVerbs, verb) {
					refusals = append(refusals, fmt.Sprintf("%s spec verb %q is not in the registry", definition.Name, verb))
				}
			}
		}
	}
	if complete {
		for name := range specs {
			if !seen[name] {
				refusals = append(refusals, fmt.Sprintf("command spec %q has no registry row", name))
			}
		}
	}
	if len(refusals) == 0 {
		return nil
	}
	slices.Sort(refusals)
	return fmt.Errorf("command specs: %s", strings.Join(refusals, "; "))
}
