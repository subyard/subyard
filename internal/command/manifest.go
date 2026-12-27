package command

import (
	"slices"
	"strings"
)

type RemotePlane string

const (
	RemoteLocal   RemotePlane = "local"
	RemoteForward RemotePlane = "forward"
	RemoteDeny    RemotePlane = "deny"
)

type Effect string

const (
	EffectRead   Effect = "read"
	EffectMutate Effect = "mutate"
)

type Confirmation string

const (
	ConfirmationNever   Confirmation = "never"
	ConfirmationDynamic Confirmation = "dynamic"
)

type Visibility string

const (
	VisibilityPublic Visibility = "public"
	VisibilityHidden Visibility = "hidden"
)

type Definition struct {
	Name         string
	Aliases      []string
	Family       Family
	Arg0         string
	Remote       RemotePlane
	Effect       Effect
	Confirmation Confirmation
	Visibility   Visibility
	Section      string
	Completion   string
	Display      string
	Summary      string
	Options      []string
	// Unlisted are options the parser takes that help and completion do not offer.
	Unlisted []string
	// Values are the Options and Unlisted that take a value, which a yard
	// selector after the command must skip.
	Values []string
	Verbs  []string
	// Readers are the Verbs that only read. They decide admission for access,
	// config, host, integration, network, profile, ssh-agent and test-vms; the
	// grammar decides for the other commands, such as keys, codex and remote.
	Readers []string
}

type Manifest struct {
	commands []Definition
	lookup   map[string]int
}

// Shipped returns the core commands.
func Shipped() Manifest {
	manifest := Manifest{commands: table, lookup: make(map[string]int)}
	for index, definition := range table {
		for _, name := range append([]string{definition.Name}, definition.Aliases...) {
			manifest.lookup[name] = index
		}
	}
	return manifest
}

// VerbReads reports a verb of the named core command that only reads.
func VerbReads(name, verb string) bool {
	return slices.ContainsFunc(table, func(definition Definition) bool {
		return definition.Name == name && slices.Contains(definition.Readers, verb)
	})
}

func (manifest Manifest) Lookup(name string) (Definition, bool) {
	index, ok := manifest.lookup[name]
	if !ok {
		return Definition{}, false
	}
	return manifest.commands[index].Clone(), true
}

func (manifest Manifest) Commands() []Definition {
	result := slices.Clone(manifest.commands)
	for i := range result {
		result[i] = result[i].Clone()
	}
	return result
}

func (manifest Manifest) PublicNames() []string {
	names := make([]string, 0, len(manifest.commands))
	for _, definition := range manifest.commands {
		if definition.Visibility == VisibilityPublic {
			names = append(names, definition.Name)
		}
	}
	return names
}

func (manifest Manifest) Section(name string) []Definition {
	definitions := make([]Definition, 0)
	for _, definition := range manifest.commands {
		if definition.Visibility == VisibilityPublic && definition.Section == name {
			definitions = append(definitions, definition)
		}
	}
	return definitions
}

// Row is the definition as a row of config/commands.registry.
func (definition Definition) Row() string {
	return strings.Join([]string{
		definition.Name,
		strings.Join(definition.Aliases, ","),
		definition.Family.String(),
		definition.Arg0,
		string(definition.Remote),
		string(definition.Effect),
		string(definition.Confirmation),
		string(definition.Visibility),
		definition.Section,
		definition.Completion,
		definition.Display,
		definition.Summary,
		strings.Join(definition.Options, " "),
		strings.Join(definition.Verbs, " "),
	}, "|")
}

// Clone returns an independent command declaration.
func (definition Definition) Clone() Definition {
	definition.Aliases = slices.Clone(definition.Aliases)
	definition.Options = slices.Clone(definition.Options)
	definition.Unlisted = slices.Clone(definition.Unlisted)
	definition.Values = slices.Clone(definition.Values)
	definition.Verbs = slices.Clone(definition.Verbs)
	definition.Readers = slices.Clone(definition.Readers)
	return definition
}
