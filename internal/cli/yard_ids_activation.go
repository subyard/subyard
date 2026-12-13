package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
)

// yardIDsActivation gives every local registered yard, and the installed
// default yard, a stable ID and marks the yard's instance and owned project
// with it. It runs first, so later owners and the boot reconciler see the
// markers. Everything it writes is additive: the previous release ignores the
// identity record and the marker, so rollback needs no reverse step. Each step
// is idempotent and a rerun resumes an interrupted one.
type yardIDsActivation struct {
	cli      *CLI
	home     string
	desired  releasetransition.Fingerprint
	warnings []string
}

func (*yardIDsActivation) ID() string { return "yard-ids" }

func (owner *yardIDsActivation) activationConfiguration() *CLI { return owner.cli }

// yardIDTarget is one local yard's identity record and native ID markers.
// instance and project are set only for an instance of this yard in a project
// this installation owns; a legacy-continuation yard has neither.
type yardIDTarget struct {
	name, local           string
	snapshot              config.PersistentFileSnapshot
	context               domain.Context
	instance, project     bool
	instanceID, projectID string
	// first is the instance read before the markers; managed is the managed
	// instance read that carries instanceID. The project markers come from a
	// read between them.
	first, managed ports.InstanceInfo
	// leftToInit is a yard whose last init did not finish: that init records
	// its ID before its stages and marks its instance and project after them.
	leftToInit bool
}

// owned is the target this owner converges: a yard left to its init keeps
// its record and its markers' claims, and its markers stay that init's work.
func (target yardIDTarget) owned() yardIDTarget {
	if target.leftToInit {
		target.instance, target.project = false, false
	}
	return target
}

// native is the ID the yard's own markers carry, the instance's first.
func (target yardIDTarget) native() string {
	for _, marker := range []struct {
		present bool
		id      string
	}{{target.instance, target.instanceID}, {target.project, target.projectID}} {
		if marker.present && domain.YardIDShape(marker.id) {
			return marker.id
		}
	}
	return ""
}

func (target yardIDTarget) converged(id string) bool {
	return target.local == id && (!target.instance || target.instanceID == id) && (!target.project || target.projectID == id)
}

// observeYardIDTarget reads one yard's identity and markers without writing.
// eligible is false for a remote alias, a yard only in the synced Git source
// and a yard that has neither an identity record nor an instance yet: init
// gives that yard its ID, so a registration alone is not activation drift.
func observeYardIDTarget(ctx context.Context, incus ports.Incus, loaded config.Loaded) (yardIDTarget, bool, error) {
	yard := loaded.Context
	name := firstNonempty(yard.YardName, "default")
	target := yardIDTarget{name: name, context: yard}
	if yard.AccessKind == domain.AccessRemote {
		return target, false, nil
	}
	if name != "default" {
		if registered, err := config.LocalYardRegistered(yard.Paths.ConfigHome, name); err != nil || !registered {
			return target, false, err
		}
	}
	var err error
	installed := false
	if target.local, target.snapshot, err = config.ReadYardIdentity(yard.Paths.ConfigHome, name); err != nil {
		return target, false, err
	}
	if incus != nil && !ports.LocalInstallationAbsent(incus) {
		// A yard without an instance has nothing to mark; its init does that.
		if target.first, err = incus.Instance(ctx, yard.IncusProject, yard.YardInstanceName); errors.Is(err, ports.ErrInstanceNotFound) {
			return target, target.local != "", nil
		} else if err != nil {
			return target, false, err
		}
		state, err := incus.ReconcileState(ctx, yard.IncusProject, yard.YardInstanceName,
			loaded.Environment["SRV_POOL"], loaded.Environment["SRV_VOLUME"], yard.IncusBridge)
		if err != nil {
			return target, false, err
		}
		// Names stay authoritative in this release; an ID marker that differs
		// from the record is resolved by the duplicate rule, not by ownership.
		project := state.ProjectConfig
		installation := project["user.subyard.installation"]
		target.project = state.ProjectFound && (installation == "1" || installation == domain.AdoptedInstallation) &&
			project["user.subyard.operator_uid"] == strconv.Itoa(os.Getuid()) &&
			project["user.subyard.data_home"] == yard.Paths.DataHome && project["user.subyard.config_home"] == yard.Paths.ConfigHome &&
			project["user.subyard.yard_name"] == name && project["user.subyard.instance_name"] == yard.YardInstanceName
		instance := state.Instance.Config
		installed = state.InstanceFound && instance["user.subyard.managed"] == "true" && instance["user.subyard.name"] == name
		if installed {
			target.managed = state.Instance
		}
		target.instance = target.project && installed
		target.projectID, target.instanceID = project[domain.YardIDKey], instance[domain.YardIDKey]
	}
	return target, target.local != "" || installed, nil
}

// resolveYardIDs applies the duplicate rule: an ID stays with the yard whose
// native marker carries it, a recorded ID stays with its yard while no marker
// claims it elsewhere, and every other yard gets a new one from mint.
func resolveYardIDs(targets []yardIDTarget, mint func() (string, error)) (map[string]string, error) {
	resolved, claimed := map[string]string{}, map[string]bool{}
	claim := func(target yardIDTarget, id string) {
		if _, done := resolved[target.name]; !done && id != "" && !claimed[id] {
			resolved[target.name], claimed[id] = id, true
		}
	}
	for _, target := range targets {
		if target.native() == target.local {
			claim(target, target.native())
		}
	}
	for _, target := range targets {
		claim(target, target.native())
	}
	for _, target := range targets {
		claim(target, target.local)
	}
	for _, target := range targets {
		if _, done := resolved[target.name]; done {
			continue
		}
		id, err := mint()
		if err != nil {
			return nil, err
		}
		resolved[target.name] = id
	}
	return resolved, nil
}

// uuidNamedYardWarning reports a yard that a stable ID cannot be given to.
func uuidNamedYardWarning(name string) string {
	return fmt.Sprintf("yard %s: its name has the form of a stable yard ID, so it gets none; register it under another name", name)
}

func (owner *yardIDsActivation) observeTargets(ctx context.Context) ([]yardIDTarget, error) {
	owner.warnings = nil
	names, namesErr := config.YardNames(owner.home)
	if len(names) == 0 {
		return nil, namesErr
	}
	incus, _ := owner.cli.statusPorts()
	var targets []yardIDTarget
	var refusals []error
	for _, name := range names {
		// A yard name of the ID form could be mistaken for another yard's ID:
		// it keeps working by name and gets no ID, without blocking the release.
		if domain.YardIDShape(name) {
			owner.warnings = append(owner.warnings, uuidNamedYardWarning(name))
			continue
		}
		// A yard whose settings cannot be read is reported by the owners
		// that read them; it gets its ID once they load.
		loaded, err := owner.cli.loadNativeTargetContext(name, owner.home, nil, "")
		if err != nil {
			continue
		}
		target, eligible, err := observeYardIDTarget(ctx, incus, loaded)
		if err == nil && eligible {
			// The decision only narrows, so an unfinished init seen by either
			// instance read covers the markers read between and with them: an
			// init that finishes meanwhile is never judged by its newer flag.
			yard := configTarget{Name: name, Loaded: loaded}
			target.leftToInit = owner.cli.noteYardUninitialized(yard, target.first) ||
				owner.cli.noteYardUninitialized(yard, target.managed)
		}
		if errors.Is(err, domain.ErrIncusAccessDenied) {
			refusals = append(refusals, domain.IncusAccessRefusal(name, err))
		} else if err != nil {
			refusals = append(refusals, fmt.Errorf("yard %s: %w", name, err))
		} else if eligible {
			targets = append(targets, target)
		}
	}
	// Target order, like the other registered-yard readers: default first, then by name.
	return targets, domain.CollectOrderedRefusals(refusals...)
}

func (owner *yardIDsActivation) Observe(ctx context.Context, _ releasetransition.ReleasePair, _ releasetransition.ReleaseLinks) (releasetransition.V2ActivationObservation, error) {
	targets, err := owner.observeTargets(ctx)
	if err != nil {
		return releasetransition.V2ActivationObservation{}, err
	}
	resolved, _ := resolveYardIDs(targets, func() (string, error) { return "", nil })
	var shape, actual strings.Builder
	var consequences []string
	converged := true
	for _, target := range targets {
		fmt.Fprintf(&shape, "%s instance=%t project=%t\n", target.name, target.instance, target.project)
		fmt.Fprintf(&actual, "%s %s %s %s\n", target.name, target.local, target.instanceID, target.projectID)
		id, owned := resolved[target.name], target.owned()
		if id != "" && owned.converged(id) {
			continue
		}
		converged = false
		step := fmt.Sprintf("yard %s: record its stable yard ID", target.name)
		if owned.instance || owned.project {
			step += " and mark its instance and project with it"
		}
		consequences = append(consequences, step)
	}
	desired := sha256.Sum256([]byte(shape.String()))
	observation := releasetransition.V2ActivationObservation{
		Desired: releasetransition.Fingerprint(fmt.Sprintf("%x", desired)), Converged: converged, Consequences: consequences,
		Warnings: owner.warnings,
	}
	// The engine bounds an owner's warnings.
	if len(observation.Warnings) > 16 {
		observation.Warnings = append(observation.Warnings[:16:16], fmt.Sprintf("%d more yards have names of the stable yard ID form", len(owner.warnings)-16))
	}
	observation.Actual = observation.Desired
	if !converged {
		digest := sha256.Sum256([]byte(shape.String() + actual.String()))
		observation.Actual = releasetransition.Fingerprint(fmt.Sprintf("%x", digest))
	}
	owner.desired = observation.Desired
	return observation, nil
}

func (owner *yardIDsActivation) Reconcile(ctx context.Context, links releasetransition.ReleaseLinks) error {
	expected := owner.desired
	observation, err := owner.Observe(ctx, releasetransition.ReleasePair{}, links)
	if err != nil {
		return err
	}
	if expected != "" && observation.Desired != expected {
		return fmt.Errorf("%w: local yards changed since the yard ID plan", domain.ErrPlanStale)
	}
	if observation.Converged {
		return nil
	}
	targets, err := owner.observeTargets(ctx)
	if err != nil {
		return err
	}
	resolved, err := resolveYardIDs(targets, config.NewYardID)
	if err != nil {
		return err
	}
	incus, _ := owner.cli.statusPorts()
	var refusals []error
	for _, target := range targets {
		refusals = append(refusals, applyYardID(ctx, incus, target.owned(), resolved[target.name], true))
	}
	return domain.CollectRefusals(refusals...)
}

// applyYardID records id and then marks the yard's native instance and owned
// project with it. Without replace it only fills absent markers.
func applyYardID(ctx context.Context, incus ports.Incus, target yardIDTarget, id string, replace bool) error {
	if target.local != id {
		if err := config.WriteYardIdentity(target.context.Paths.ConfigHome, target.name, id, target.snapshot); err != nil {
			return fmt.Errorf("yard %s: record stable yard ID: %w", target.name, err)
		}
	}
	values := map[string]string{domain.YardIDKey: id}
	if target.instance && target.instanceID != id && (replace || target.instanceID == "") {
		writer, ok := incus.(ports.InstanceConfigWriter)
		if !ok {
			return errors.New("instance configuration writes are unavailable")
		}
		if err := writer.SetInstanceConfig(ctx, target.context.IncusProject, target.context.YardInstanceName, values); err != nil {
			return fmt.Errorf("yard %s: mark instance with its yard ID: %w", target.name, err)
		}
	}
	if target.project && target.projectID != id && (replace || target.projectID == "") {
		writer, ok := incus.(ports.ProjectConfigWriter)
		if !ok {
			return errors.New("project configuration writes are unavailable")
		}
		if err := writer.SetProjectConfig(ctx, target.context.IncusProject, values); err != nil {
			return fmt.Errorf("yard %s: mark project with its yard ID: %w", target.name, err)
		}
	}
	return nil
}

// initYardID gives the initialized yard its ID: its own record unless another
// yard records the same ID and this yard's marker does not carry it, then the
// ID its own marker carries unless another yard records it, otherwise a new
// one. With markers it also fills the yard's absent native markers; it never
// replaces a differing marker, which only release activation resolves.
func (cli *CLI) initYardID(ctx context.Context, loaded config.Loaded, markers bool) error {
	if loaded.Context.AccessKind == domain.AccessRemote {
		return nil
	}
	incus, _ := cli.statusPorts()
	target, eligible, err := observeYardIDTarget(ctx, incus, loaded)
	if err != nil {
		return err
	}
	if !eligible && target.name != "default" {
		// An initialized named yard is registered even before its instance exists.
		if registered, err := config.LocalYardRegistered(loaded.Context.Paths.ConfigHome, target.name); err != nil || !registered {
			return err
		}
	}
	// Another yard's unreadable record does not block this yard's init.
	records := config.YardIDRecords(loaded.Context.Paths.ConfigHome)
	shared := func(id string) bool { return config.YardIDShared(records, target.name, id) }
	id := target.local
	if id != "" && id != target.native() && shared(id) {
		id = ""
	}
	if id == "" {
		if id = target.native(); id != "" && shared(id) {
			id = ""
		}
	}
	if id == "" {
		if id, err = config.NewYardID(); err != nil {
			return err
		}
	}
	if !markers {
		target.instance, target.project = false, false
	}
	return applyYardID(ctx, incus, target, id, false)
}

// keysYardID is the yard's stable ID for credential assignments, or "" when
// it has none. It reports an identity record that cannot be read or that
// another yard records too, since then the yard may still be assigned by an
// ID it cannot recognize.
func keysYardID(yard domain.Context) (string, error) {
	name := firstNonempty(yard.YardName, "default")
	id, err := config.ReadYardID(yard.Paths.ConfigHome, name)
	if err != nil {
		return "", fmt.Errorf("read yard identity: %w", err)
	}
	if id != "" && config.YardIDShared(config.YardIDRecords(yard.Paths.ConfigHome), name, id) {
		return "", errors.New("another yard records the same stable yard ID")
	}
	return id, nil
}

// localYardID is the yard's stable ID for native ownership checks, or "" when
// it has none, it cannot be read or another yard records it too; the check
// then compares names only.
func localYardID(yard domain.Context) string {
	name := firstNonempty(yard.YardName, "default")
	records := config.YardIDRecords(yard.Paths.ConfigHome)
	if id := records[name]; id != "" && !config.YardIDShared(records, name, id) {
		return id
	}
	return ""
}
