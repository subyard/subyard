// Package yardrename renames an owner-local yard: its identity and every owner
// record keyed by its name. Native Incus, storage and SSH addresses keep their
// current values, pinned at yard scope, like an owner HostID rename keeps them.
//
// The rename is journaled. Moving yards/OLD to yards/NEW is the commit point:
// recovery before it restores the old registration, after it only moves forward.
package yardrename

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/resourceendpoint"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"golang.org/x/sys/unix"
)

const journalSchema = 1

// NativeKeys are the yard-name-derived native addresses a rename pins.
var NativeKeys = []string{"INCUS_PROJECT", "YARD_INSTANCE_NAME", "SRV_VOLUME", "HOST_BASE", "RESTRICTED_DISK_PATHS", "SSH_HOST"}

// DerivedNativeValue is the value a named yard derives for a native key.
func DerivedNativeValue(key, name string) string {
	switch key {
	case "INCUS_PROJECT":
		return "subyard-" + name
	case "YARD_INSTANCE_NAME", "SSH_HOST":
		return "yard-" + name
	case "SRV_VOLUME":
		return "yard-srv-" + name
	case "HOST_BASE", "RESTRICTED_DISK_PATHS":
		return "/srv/subyard-" + name
	}
	return ""
}

// JournalPath is the owner-local rename journal.
func JournalPath(configHome string) string {
	return filepath.Join(configHome, ".sync", "yard-rename.json")
}

// Facts are the observations the command gathers before planning. Refusals
// holds the independent refusals it determined itself, in stable order.
type Facts struct {
	ConfigHome, DataHome string
	// OperatorHome holds the yard's SSH client snippet and its Include.
	OperatorHome      string
	Old, New          string
	Environment       map[string]string
	Project, Instance string
	InstanceFound     bool
	InstanceMarker    string
	// Profiles have owner services with per-yard state under the old name.
	Profiles []string
	// Credentials are exclusive credentials assigned to the old yard.
	Credentials []string
	// Network reports that the host network policy names the old yard.
	Network bool
	// MintID names the ID to mint when the yard has none yet, so a plan
	// prepared again after confirmation binds the same state.
	MintID string
	// Source is the prepared source step of a yard with Git-managed
	// settings; SourceRefusal is why it could not be prepared.
	Source        *configsync.YardSourceRename
	SourceRefusal error
	Refusals      []error
}

// Plan is the exact rename and, once applied, its journal.
type Plan struct {
	SchemaVersion int    `json:"schemaVersion"`
	ConfigHome    string `json:"configHome"`
	DataHome      string `json:"dataHome"`
	OperatorHome  string `json:"operatorHome,omitempty"`
	// SSHSnippet moves ~/.ssh/subyard-OLD.config and its Include to the new
	// name; the Host block keeps its pinned alias.
	SSHSnippet bool `json:"sshSnippet,omitempty"`
	// SSHInclude moves the config's Include of the snippet: the new line is
	// prepended before the commit point and the old one removed after it.
	SSHInclude         bool     `json:"sshInclude,omitempty"`
	Old                string   `json:"old"`
	New                string   `json:"new"`
	ID                 string   `json:"id"`
	Project            string   `json:"project"`
	Instance           string   `json:"instance"`
	Markers            bool     `json:"markers"`
	Pins               []string `json:"pins,omitempty"`
	RegistrationBefore []byte   `json:"registrationBefore"`
	RegistrationAfter  []byte   `json:"registrationAfter"`
	IdentityBefore     []byte   `json:"identityBefore,omitempty"`
	IdentityAfter      []byte   `json:"identityAfter"`
	Removals           []string `json:"removals,omitempty"`
	Profiles           []string `json:"profiles,omitempty"`
	Credentials        []string `json:"credentials,omitempty"`
	// Network moves the yard's links and binding in the host network policy
	// and the owner label of its network ACL.
	Network bool `json:"network,omitempty"`
	// CreatedDirectory marks a yard registered only by the Git source: the
	// rename creates its local yards/OLD directory before the commit point.
	CreatedDirectory bool                         `json:"createdDirectory,omitempty"`
	Source           *configsync.YardSourceRename `json:"source,omitempty"`
}

func (plan Plan) yardDir(name string) string { return filepath.Join(plan.ConfigHome, "yards", name) }

// StateDigest binds the exact plan, including the observed file bytes.
func (plan Plan) StateDigest() string {
	payload, _ := json.Marshal(plan)
	return digest(payload)
}

// Consequences describe the rename for the confirmation plan.
func (plan Plan) Consequences() []string {
	result := []string{
		fmt.Sprintf("rename yard %s -> %s (yard ID %s)", plan.Old, plan.New, plan.ID),
		fmt.Sprintf("move the yard configuration yards/%s to yards/%s and record %s as a former name", plan.Old, plan.New, plan.Old),
	}
	if len(plan.Pins) != 0 {
		result = append(result, "keep the native addresses by pinning them at yard scope: "+strings.Join(plan.Pins, ", "))
	} else {
		result = append(result, "keep the native addresses; they are already set explicitly")
	}
	if plan.Markers {
		result = append(result, fmt.Sprintf("relabel the Incus ownership markers of %s/%s", plan.Project, plan.Instance))
	}
	if plan.Network {
		result = append(result, fmt.Sprintf("move the network links and isolation binding of %s to %s; the enforced rules stay", plan.Old, plan.New))
	}
	if plan.SSHSnippet {
		result = append(result, fmt.Sprintf("move the SSH client snippet ~/.ssh/%s and its Include to ~/.ssh/%s; the SSH host alias stays",
			domain.YardSSHSnippetName(plan.Old), domain.YardSSHSnippetName(plan.New)))
	}
	result = append(result,
		"lock the SSH-agent grant of the yard; unlock it again under the new name",
		"keep the running yard, its projects and running project environments; they keep the old SUBYARD_YARD_NAME until they restart",
		"controllers follow the new name on their next inventory refresh")
	if len(plan.Profiles) != 0 {
		result = append(result, fmt.Sprintf("stop and remove the owner services of profiles %s under %s and apply them again under %s; they are unavailable for a few seconds",
			strings.Join(plan.Profiles, ", "), plan.Old, plan.New))
	}
	if len(plan.Credentials) != 0 {
		result = append(result, fmt.Sprintf("assign exclusive credentials %s to yard %s with their next assignment epoch; peers follow on their next sync",
			strings.Join(plan.Credentials, ", "), plan.New))
	}
	return append(result, plan.Source.Consequences()...)
}

// Prepare plans a rename and collects every independent refusal.
func Prepare(facts Facts) (Plan, error) {
	home := facts.ConfigHome
	var refusals []error
	refuse := func(format string, values ...any) { refusals = append(refusals, fmt.Errorf(format, values...)) }
	exists := func(path string) bool {
		_, err := os.Lstat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			refusals = append(refusals, err)
		}
		return err == nil
	}
	if !filepath.IsAbs(home) || !filepath.IsAbs(facts.DataHome) || !filepath.IsAbs(facts.OperatorHome) {
		return Plan{}, errors.New("yard rename requires absolute configuration, data and operator roots")
	}
	// New name.
	if err := config.ValidateNewYardName(facts.New); err != nil {
		refusals = append(refusals, err)
	} else if facts.New == "default" {
		refuse("the new name cannot be default")
	} else if facts.New == facts.Old {
		refuse("yard %s already has this name", facts.Old)
	}
	// Old yard.
	registration := ""
	switch {
	case facts.Old == "default":
		refuse("the default yard cannot be renamed")
	case !domain.SafeName(facts.Old):
		refuse("invalid yard name %q", facts.Old)
	default:
		path, err := config.FindYardRegistrationFile(home, facts.Old)
		switch {
		case errors.Is(err, config.ErrUnknownYard):
			refuse("yard %s is not registered on this owner", facts.Old)
		case err != nil:
			refusals = append(refusals, err)
		case path == filepath.Join(home, "yards", facts.Old+".env"):
			refuse("yard %s has a flat registration yards/%s.env; run yard config repair-registration %s first", facts.Old, facts.Old, facts.Old)
		case path != filepath.Join(home, "yards", facts.Old, "config.env") && path != filepath.Join(home, config.GitSettingsRelativePath, "yards", facts.Old, "config.env"):
			refuse("yard %s has an unexpected registration %s", facts.Old, path)
		default:
			// A yard registered only by the Git source gets its local
			// yards/OLD/config.env layer when the rename pins native names.
			registration = filepath.Join(home, "yards", facts.Old, "config.env")
		}
		if registration != "" {
			if remote, err := config.RegisteredRemoteAlias(home, facts.Old); err != nil {
				refusals = append(refusals, err)
			} else if remote {
				refuse("yard %s is a remote alias; rename the yard on its owner host", facts.Old)
				registration = ""
			}
		}
		if exists(filepath.Join(home, config.GitSettingsRelativePath, "yards", facts.Old)) {
			switch {
			case facts.SourceRefusal != nil:
				refusals = append(refusals, facts.SourceRefusal)
			case facts.Source == nil:
				refuse("yard %s has Git-managed settings but its source rename was not prepared", facts.Old)
			}
		}
		if reset, err := config.YardFallbackReset(home, facts.Old); err != nil {
			refusals = append(refusals, err)
		} else if reset {
			refuse("yard %s has a configuration reset marker; finish its teardown or init first", facts.Old)
		}
		if exists(config.DeveloperIdentityMarkerPath(home, facts.Old)) {
			refuse("yard %s has a pending developer identity change; finish yard -Y %s init first", facts.Old, facts.Old)
		}
		if entries, err := os.ReadDir(filepath.Join(home, "activation-pending", "v1", facts.Old)); err == nil && len(entries) != 0 {
			refuse("yard %s has pending activation work; finish it with yard -Y %s init first", facts.Old, facts.Old)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			refusals = append(refusals, err)
		}
		if exists(filepath.Join(home, "ownership", "legacy-continuations", facts.Old+".json")) {
			refuse("yard %s continues a legacy installation; renaming it is not supported", facts.Old)
		}
		if facts.InstanceFound && facts.InstanceMarker != "" && facts.InstanceMarker != facts.Old {
			refuse("instance %s/%s belongs to yard %s (user.subyard.name)", facts.Project, facts.Instance, domain.MigrationDiagnosticValue(facts.InstanceMarker))
		}
	}
	// Traces of the new name.
	sshInclude := false
	if domain.SafeName(facts.New) && facts.New != facts.Old {
		for _, path := range []string{
			filepath.Join(home, "yards", facts.New),
			filepath.Join(home, "yards", facts.New+".env"),
			filepath.Join(home, config.GitSettingsRelativePath, "yards", facts.New),
			config.YardResetMarkerPath(home, facts.New),
			config.DeveloperIdentityMarkerPath(home, facts.New),
			filepath.Join(home, "activation-pending", "v1", facts.New),
			filepath.Join(home, "ownership", "legacy-continuations", facts.New+".json"),
			config.AppliedIdentityHintPath(home, facts.New),
			domain.NameArtifacts(facts.OperatorHome, facts.DataHome, facts.New).SSHSnippet,
		} {
			if exists(path) {
				refuse("yard name %s is already used by %s", facts.New, path)
			}
		}
		if include, problems := inspectSSHConfig(facts.OperatorHome, facts.Old, facts.New); len(problems) != 0 {
			refusals = append(refusals, problems...)
		} else {
			sshInclude = include
		}
		if resources, err := resourceendpoint.YardAllocations(filepath.Join(facts.DataHome, "resource-endpoints"), facts.New); err != nil {
			refusals = append(refusals, err)
		} else if len(resources) != 0 {
			refuse("yard name %s already has saved resource endpoints %s", facts.New, strings.Join(resources, ", "))
		}
	}
	refusals = append(refusals, facts.Refusals...)
	if err := domain.CollectRefusals(refusals...); err != nil {
		return Plan{}, err
	}
	plan := Plan{SchemaVersion: journalSchema, ConfigHome: home, DataHome: facts.DataHome, OperatorHome: facts.OperatorHome, Old: facts.Old, New: facts.New,
		Project: facts.Project, Instance: facts.Instance, Markers: facts.InstanceFound, SSHInclude: sshInclude}
	before, err := readOptional(registration)
	if err != nil {
		return Plan{}, err
	}
	if _, err := os.Lstat(filepath.Dir(registration)); errors.Is(err, os.ErrNotExist) {
		plan.CreatedDirectory = true
	} else if err != nil {
		return Plan{}, err
	}
	assigned := map[string]bool{}
	assignments, err := config.ParsePersistentAssignments(registration, before)
	if err != nil {
		return Plan{}, err
	}
	for _, assignment := range assignments {
		assigned[assignment.Name] = true
	}
	var pins []config.PersistentAssignment
	for _, key := range NativeKeys {
		if !assigned[key] && facts.Environment[key] == DerivedNativeValue(key, facts.Old) {
			pins = append(pins, config.PersistentAssignment{Name: key, Value: facts.Environment[key]})
			plan.Pins = append(plan.Pins, key)
		}
	}
	plan.RegistrationBefore, plan.RegistrationAfter = before, before
	if len(pins) != 0 {
		plan.RegistrationAfter, err = config.Catalog{}.EditPersistentAssignmentsContent(registration, before, pins)
		if err != nil {
			return Plan{}, err
		}
	}
	identity, snapshot, err := config.ReadYardIdentity(home, facts.Old)
	if err != nil {
		return Plan{}, err
	}
	next := config.YardIdentity{Schema: 1}
	if identity != nil {
		plan.IdentityBefore = snapshot.Content
		next = *identity
	} else if facts.MintID != "" {
		next.ID = facts.MintID
	} else if next.ID, err = config.NewYardID(); err != nil {
		return Plan{}, err
	}
	next.FormerNames = slices.DeleteFunc(slices.Clone(next.FormerNames), func(name string) bool { return name == facts.New || name == facts.Old })
	next.FormerNames = append(next.FormerNames, facts.Old)
	if len(next.FormerNames) > 64 {
		next.FormerNames = next.FormerNames[len(next.FormerNames)-64:]
	}
	if err := next.Validate(facts.New); err != nil {
		return Plan{}, err
	}
	plan.ID = next.ID
	if plan.IdentityAfter, err = next.Encode(); err != nil {
		return Plan{}, err
	}
	artifacts := domain.NameArtifacts(facts.OperatorHome, facts.DataHome, facts.Old)
	plan.SSHSnippet = exists(artifacts.SSHSnippet)
	// The space cache is derived and rebuilt under the new name; its lock
	// file stays, since a concurrent holder may still have it open.
	for _, path := range append([]string{config.AppliedIdentityHintPath(home, facts.Old)}, artifacts.SpaceCache...) {
		if strings.HasSuffix(path, ".lock") {
			continue
		}
		if exists(path) {
			plan.Removals = append(plan.Removals, path)
		}
	}
	plan.Profiles, plan.Credentials, plan.Source = slices.Clone(facts.Profiles), slices.Clone(facts.Credentials), facts.Source
	plan.Network = facts.Network
	slices.Sort(plan.Profiles)
	slices.Sort(plan.Credentials)
	return plan, nil
}

// Engine applies and recovers renames. Markers relabels the Incus ownership
// markers; LockAgent revokes the yard's SSH-agent grant before the commit.
// RemoveProfiles and ApplyProfiles run the profiles' owner service contract
// (--remove, --yes) for one yard name; MoveCredentials reassigns exclusive
// credentials; Network moves the yard in the host network policy. Each is
// idempotent, so recovery can repeat it.
type Engine struct {
	Markers         func(ctx context.Context, project, instance, old, renamed string) error
	Network         func(ctx context.Context, old, renamed string) error
	LockAgent       func(ctx context.Context) error
	RemoveProfiles  func(ctx context.Context, yard string, profiles []string) error
	ApplyProfiles   func(ctx context.Context, yard string, profiles []string) error
	MoveCredentials func(ctx context.Context, old, renamed string) error
	failIO          func(string) error
}

func (engine Engine) hit(point string) error {
	if engine.failIO == nil {
		return nil
	}
	return engine.failIO(point)
}

// ErrPending reports an unfinished rename journal.
var ErrPending = errors.New("a yard rename is pending")

// Apply publishes the journal and runs every step. An interruption leaves the
// journal; Recover rolls back before the commit point and forward after it.
func (engine Engine) Apply(ctx context.Context, plan Plan) error {
	if err := validatePlan(plan); err != nil {
		return err
	}
	if err := engine.requires(plan); err != nil {
		return err
	}
	// The configuration root lock covers each file step. Profile, credential
	// and Incus steps load configuration themselves and run between them; the
	// owner mutation barrier and the journal keep other writers out.
	if err := locked(plan.ConfigHome, func() error { return engine.publishJournal(plan) }); err != nil {
		return err
	}
	if err := engine.prepareCommit(ctx, plan); err != nil {
		return err
	}
	if err := locked(plan.ConfigHome, func() error { return engine.commit(plan) }); err != nil {
		// A source that moved since confirmation is refused before the
		// commit point; restore the old yard at once.
		if errors.Is(err, domain.ErrPlanStale) {
			if rollbackErr := engine.rollback(ctx, plan); rollbackErr != nil {
				return errors.Join(err, rollbackErr)
			}
		}
		return err
	}
	return engine.forward(ctx, plan)
}

// requires checks, before any step, that the engine has every hook the plan
// runs, so no step after the commit point refuses for a missing one.
func (engine Engine) requires(plan Plan) error {
	var missing []error
	if plan.Markers && engine.Markers == nil {
		missing = append(missing, errors.New("yard rename requires an Incus marker writer"))
	}
	if len(plan.Profiles) != 0 && (engine.RemoveProfiles == nil || engine.ApplyProfiles == nil) {
		missing = append(missing, errors.New("yard rename requires the profile service runtime"))
	}
	if plan.Network && engine.Network == nil {
		missing = append(missing, errors.New("yard rename requires the network policy runtime"))
	}
	if len(plan.Credentials) != 0 && engine.MoveCredentials == nil {
		missing = append(missing, errors.New("yard rename requires the credential runtime"))
	}
	return domain.CollectRefusals(missing...)
}

func locked(configHome string, run func() error) error {
	unlock, err := config.LockRoot(configHome, true)
	if err != nil {
		return err
	}
	defer unlock()
	return run()
}

func (engine Engine) publishJournal(plan Plan) error {
	if _, err := os.Lstat(JournalPath(plan.ConfigHome)); err == nil {
		return ErrPending
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	current, err := readOptional(filepath.Join(plan.yardDir(plan.Old), "config.env"))
	if err != nil || !bytes.Equal(current, plan.RegistrationBefore) || (current == nil) != (plan.RegistrationBefore == nil) {
		return fmt.Errorf("%w: yard %s registration changed", domain.ErrPlanStale, plan.Old)
	}
	if _, err := os.Lstat(plan.yardDir(plan.Old)); errors.Is(err, os.ErrNotExist) != plan.CreatedDirectory {
		return fmt.Errorf("%w: yards/%s changed", domain.ErrPlanStale, plan.Old)
	}
	identity, err := readOptional(filepath.Join(plan.yardDir(plan.Old), "identity.json"))
	if err != nil || !bytes.Equal(identity, plan.IdentityBefore) {
		return fmt.Errorf("%w: yard %s identity changed", domain.ErrPlanStale, plan.Old)
	}
	if _, err := os.Lstat(plan.yardDir(plan.New)); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: yards/%s appeared", domain.ErrPlanStale, plan.New)
	}
	payload, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	if err := engine.hit("journal-write"); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(JournalPath(plan.ConfigHome)), 0o700); err != nil {
		return err
	}
	if err := safefs.WriteFile(JournalPath(plan.ConfigHome), append(payload, '\n'), safefs.Options{Mode: 0o600, ExactMode: true}); err != nil {
		return err
	}
	if plan.CreatedDirectory {
		if err := engine.hit("directory-create"); err != nil {
			return err
		}
		if err := os.MkdirAll(plan.yardDir(plan.Old), 0o700); err != nil {
			return err
		}
	}
	if err := engine.writeExpected(filepath.Join(plan.yardDir(plan.Old), "config.env"), plan.RegistrationBefore, plan.RegistrationAfter, "registration-write"); err != nil {
		return err
	}
	if err := engine.writeExpected(filepath.Join(plan.yardDir(plan.Old), "identity.json"), plan.IdentityBefore, plan.IdentityAfter, "identity-write"); err != nil {
		return err
	}
	if plan.SSHInclude {
		return engine.addSSHInclude(plan)
	}
	return nil
}

func (engine Engine) commit(plan Plan) error {
	// Nothing in the source changed before the commit point, so a source
	// that moved since planning refuses here and recovery rolls back.
	if plan.Source != nil {
		if err := plan.Source.Verify(plan.ConfigHome); err != nil {
			return err
		}
	}
	if err := engine.hit("commit"); err != nil {
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, plan.yardDir(plan.Old), unix.AT_FDCWD, plan.yardDir(plan.New), unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("commit yard rename: %w", err)
	}
	return syncDirectory(filepath.Join(plan.ConfigHome, "yards"))
}

func (engine Engine) prepareCommit(ctx context.Context, plan Plan) error {
	if err := engine.hit("agent-lock"); err != nil {
		return err
	}
	if engine.LockAgent != nil {
		if err := engine.LockAgent(ctx); err != nil {
			return fmt.Errorf("lock the yard SSH-agent grant: %w", err)
		}
	}
	if len(plan.Profiles) != 0 {
		if err := engine.hit("profiles-remove"); err != nil {
			return err
		}
		if err := engine.RemoveProfiles(ctx, plan.Old, plan.Profiles); err != nil {
			return fmt.Errorf("remove profile services of yard %s: %w", plan.Old, err)
		}
	}
	return nil
}

// writeExpected publishes after over before; after already present is done.
func (engine Engine) writeExpected(path string, before, after []byte, point string) error {
	if before == nil && after == nil {
		return nil
	}
	current, err := readOptional(path)
	if err != nil {
		return err
	}
	if bytes.Equal(current, after) && current != nil {
		return nil
	}
	if !bytes.Equal(current, before) {
		return fmt.Errorf("%s changed during yard rename", path)
	}
	if err := engine.hit(point); err != nil {
		return err
	}
	return safefs.WriteFile(path, after, safefs.Options{Mode: 0o600, ExactMode: true})
}

func (engine Engine) forward(ctx context.Context, plan Plan) error {
	// The yard's settings follow its directory first, so every later step
	// loads the renamed yard with its Git-managed layer. A source that moved
	// on since cannot take the commit; that is a yard check finding.
	if plan.Source != nil {
		err := locked(plan.ConfigHome, func() error {
			return plan.Source.Publish(plan.ConfigHome, engine.failIO)
		})
		var deferred *configsync.SourceDeferred
		if errors.As(err, &deferred) {
			err = configsync.RecordYardRenameSourceFinding(plan.ConfigHome, plan.Old, plan.New, deferred)
		}
		if err != nil {
			return fmt.Errorf("publish the source rename: %w", err)
		}
	}
	if plan.Markers {
		if err := engine.hit("markers"); err != nil {
			return err
		}
		if err := engine.Markers(ctx, plan.Project, plan.Instance, plan.Old, plan.New); err != nil {
			return fmt.Errorf("relabel Incus markers: %w", err)
		}
	}
	if plan.Network {
		if err := engine.hit("network"); err != nil {
			return err
		}
		// A policy edited out of band to name both yards is a yard check
		// finding; the rename finishes.
		err := engine.Network(ctx, plan.Old, plan.New)
		if conflict := (*yardnetwork.RenameConflict)(nil); errors.As(err, &conflict) {
			err = recordNetworkFinding(plan.ConfigHome, plan.Old, plan.New, conflict)
		}
		if err != nil {
			return fmt.Errorf("move the yard in the network policy: %w", err)
		}
	}
	if plan.SSHSnippet {
		if err := engine.moveSSHSnippet(plan); err != nil {
			return fmt.Errorf("move the SSH client snippet: %w", err)
		}
	}
	if plan.SSHInclude {
		if err := engine.removeSSHInclude(plan.OperatorHome, plan.Old, "ssh-include"); err != nil {
			return fmt.Errorf("remove the old SSH Include: %w", err)
		}
	}
	if err := engine.hit("endpoints"); err != nil {
		return err
	}
	if err := resourceendpoint.RenameYard(ctx, filepath.Join(plan.DataHome, "resource-endpoints"), plan.Old, plan.New); err != nil {
		return fmt.Errorf("rename saved resource endpoints: %w", err)
	}
	if len(plan.Credentials) != 0 {
		if err := engine.hit("credentials"); err != nil {
			return err
		}
		if err := engine.MoveCredentials(ctx, plan.Old, plan.New); err != nil {
			return fmt.Errorf("assign exclusive credentials to yard %s: %w", plan.New, err)
		}
	}
	if len(plan.Profiles) != 0 {
		if err := engine.hit("profiles-apply"); err != nil {
			return err
		}
		// A failed apply is a yard check finding; the rename finishes.
		if err := engine.applyProfilesOrRecord(ctx, plan.ConfigHome, plan.New, plan.Profiles); err != nil {
			return fmt.Errorf("apply profile services of yard %s: %w", plan.New, err)
		}
	}
	return locked(plan.ConfigHome, func() error { return engine.finish(plan) })
}

func (engine Engine) finish(plan Plan) error {
	for _, path := range plan.Removals {
		if err := engine.hit("removal"); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := engine.hit("journal-cleanup"); err != nil {
		return err
	}
	if err := os.Remove(JournalPath(plan.ConfigHome)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirectory(filepath.Dir(JournalPath(plan.ConfigHome)))
}

// Pending reads the rename journal without acting on it.
func Pending(configHome string) (Plan, bool, error) {
	payload, err := os.ReadFile(JournalPath(configHome))
	if errors.Is(err, os.ErrNotExist) {
		return Plan{}, false, nil
	}
	if err != nil {
		return Plan{}, false, err
	}
	if len(payload) > 16<<20 {
		return Plan{}, false, errors.New("yard rename journal is too large")
	}
	var plan Plan
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&plan); err != nil {
		return Plan{}, false, fmt.Errorf("invalid yard rename journal: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return Plan{}, false, errors.New("yard rename journal has trailing data")
	}
	if plan.ConfigHome != configHome {
		return Plan{}, false, errors.New("yard rename journal belongs to another configuration root")
	}
	return plan, true, validatePlan(plan)
}

// Recover finishes a pending rename. It reports whether the rename committed;
// an uncommitted rename is rolled back to the old yard.
func (engine Engine) Recover(ctx context.Context, configHome string) (Plan, bool, error) {
	plan, pending, err := Pending(configHome)
	if err != nil || !pending {
		return plan, false, err
	}
	if err := engine.requires(plan); err != nil {
		return plan, false, err
	}
	var oldErr, newErr error
	if err := locked(configHome, func() error {
		_, oldErr = os.Lstat(plan.yardDir(plan.Old))
		_, newErr = os.Lstat(plan.yardDir(plan.New))
		return nil
	}); err != nil {
		return plan, false, err
	}
	switch {
	case oldErr == nil && errors.Is(newErr, os.ErrNotExist),
		// Interrupted before a source-only yard's directory was created.
		plan.CreatedDirectory && errors.Is(oldErr, os.ErrNotExist) && errors.Is(newErr, os.ErrNotExist):
		return plan, false, engine.rollback(ctx, plan)
	case errors.Is(oldErr, os.ErrNotExist) && newErr == nil:
		return plan, true, engine.forward(ctx, plan)
	default:
		return plan, false, fmt.Errorf("yards/%s and yards/%s are both present or both absent; keep the journal %s and restore one of them", plan.Old, plan.New, JournalPath(configHome))
	}
}

func (engine Engine) rollback(ctx context.Context, plan Plan) error {
	if err := locked(plan.ConfigHome, func() error { return restoreFiles(plan) }); err != nil {
		return err
	}
	if plan.SSHInclude {
		if err := engine.removeSSHInclude(plan.OperatorHome, plan.New, "ssh-include-rollback"); err != nil {
			return fmt.Errorf("remove the new SSH Include: %w", err)
		}
	}
	// Profile services removed under the old name before the commit come back.
	if len(plan.Profiles) != 0 {
		if err := engine.applyProfilesOrRecord(ctx, plan.ConfigHome, plan.Old, plan.Profiles); err != nil {
			return fmt.Errorf("restore profile services of yard %s: %w", plan.Old, err)
		}
	}
	return locked(plan.ConfigHome, func() error {
		if err := os.Remove(JournalPath(plan.ConfigHome)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return syncDirectory(filepath.Dir(JournalPath(plan.ConfigHome)))
	})
}

func restoreFiles(plan Plan) error {
	for _, file := range []struct {
		name          string
		before, after []byte
	}{{"config.env", plan.RegistrationBefore, plan.RegistrationAfter}, {"identity.json", plan.IdentityBefore, plan.IdentityAfter}} {
		path := filepath.Join(plan.yardDir(plan.Old), file.name)
		current, err := readOptional(path)
		if err != nil {
			return err
		}
		// A file that is neither state was edited since; the edit stays.
		switch {
		case bytes.Equal(current, file.before) && (current != nil) == (file.before != nil):
		case bytes.Equal(current, file.after) && (current != nil) == (file.after != nil):
			if file.before == nil {
				if err := os.Remove(path); err != nil {
					return err
				}
			} else if err := safefs.WriteFile(path, file.before, safefs.Options{Mode: 0o600, ExactMode: true}); err != nil {
				return err
			}
		}
	}
	if plan.CreatedDirectory {
		// A directory holding an edit made since keeps it.
		if err := os.Remove(plan.yardDir(plan.Old)); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ENOTEMPTY) {
			return fmt.Errorf("remove the created yards/%s: %w", plan.Old, err)
		}
	}
	return nil
}

func validatePlan(plan Plan) error {
	if plan.SchemaVersion != journalSchema || !filepath.IsAbs(plan.ConfigHome) || !filepath.IsAbs(plan.DataHome) ||
		!domain.SafeName(plan.Old) || !domain.SafeName(plan.New) || plan.Old == plan.New || plan.Old == "default" || plan.New == "default" ||
		!config.LooksLikeYardID(plan.ID) || len(plan.RegistrationAfter) == 0 && len(plan.RegistrationBefore) != 0 || len(plan.IdentityAfter) == 0 {
		return errors.New("invalid yard rename plan")
	}
	if (plan.SSHSnippet || plan.SSHInclude) && !filepath.IsAbs(plan.OperatorHome) {
		return errors.New("invalid yard rename operator root")
	}
	if plan.Markers && (!domain.SafeName(plan.Project) && plan.Project != "default" || plan.Instance == "") {
		return errors.New("invalid yard rename native target")
	}
	for _, name := range plan.Profiles {
		if !domain.SafeName(name) {
			return errors.New("invalid yard rename profile")
		}
	}
	for _, id := range plan.Credentials {
		if id == "" || strings.ContainsAny(id, "/\x00") {
			return errors.New("invalid yard rename credential")
		}
	}
	for _, path := range plan.Removals {
		if !filepath.IsAbs(path) || !(strings.HasPrefix(path, plan.ConfigHome+"/") || strings.HasPrefix(path, plan.DataHome+"/")) {
			return errors.New("invalid yard rename removal")
		}
	}
	if _, err := config.DecodeYardIdentity(plan.New, plan.IdentityAfter); err != nil {
		return err
	}
	if plan.Source != nil && (plan.Source.Old != plan.Old || plan.Source.New != plan.New || plan.Source.AfterCommit == "") {
		return errors.New("invalid yard rename source step")
	}
	return nil
}

func readOptional(path string) ([]byte, error) {
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return content, err
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func digest(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}
