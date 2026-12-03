package ownerinventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

const yardAdoptionSchema = 1

// YardRename is one owner-side yard rename a controller follows.
type YardRename struct {
	Old string `json:"old"`
	New string `json:"new"`
	ID  string `json:"id"`
	// Merge replaces the new name's controller state, which belonged to the
	// yard reset under that name, with this yard's state.
	Merge bool `json:"merge,omitempty"`
}

// AliasRewrite moves one controller alias registration from a renamed owner
// yard to its new name: only its OWNER_YARD_NAME assignment changes. Applying
// it re-applies that one assignment, so any other edit of the file stays and
// an alias already moved, removed or pointed elsewhere is done.
type AliasRewrite struct {
	Path string `json:"path"`
	Old  string `json:"old"`
	New  string `json:"new"`
}

// AliasRegistrations are the controller alias registrations of owner yards.
// Yards names the owner yards addressed at one destination; Rewrites plans the
// alias files that follow renames there.
type AliasRegistrations interface {
	Yards(destination string) ([]string, error)
	Rewrites(destination string, renames []YardRename) ([]AliasRewrite, error)
}

// YardAdoptionPlan is what a refresh adopts: renames and learned route IDs.
type YardAdoptionPlan struct {
	Renames   []YardRename
	Learned   map[string]string
	Conflicts []error
}

// PlanYardAdoption is pure. known are the controller yard names that carry
// state for this owner (routes, routing directories and aliases). A route's
// stored ID is a hint for finding a renamed yard, never a claim on a name: the
// route follows the yard with that ID only when its name is gone or that yard
// lists the name among its former names. A route without a usable ID follows
// the one yard that lists its absent name as a former name. Otherwise the name
// wins and the route re-learns the ID of the yard now under it; a yard served
// without an ID changes nothing. When the target name already has controller
// state whose route follows the same ID (the owner reset that name and then
// renamed this yard onto it) and that route learns this yard's ID in the same
// refresh, the target's state belonged to the reset yard: this yard's state
// replaces it. The remaining conflicts are a former name several yards claim and a
// target whose state belongs to another yard; they move nothing and yard
// check reports them.
func PlanYardAdoption(connection Connection, known []string, previous *domain.OwnerInventory, current domain.OwnerInventory) YardAdoptionPlan {
	plan := YardAdoptionPlan{Learned: map[string]string{}}
	byName := make(map[string]domain.OwnerYard, len(current.Yards))
	byID := make(map[string]domain.OwnerYard, len(current.Yards))
	for _, yard := range current.Yards {
		byName[yard.Name] = yard
		if yard.ID != "" {
			byID[yard.ID] = yard
		}
	}
	previousID := map[string]string{}
	if previous != nil {
		for _, yard := range previous.Yards {
			previousID[yard.Name] = yard.ID
		}
	}
	routeID := func(name string) string {
		if route, ok := connection.Yards[name]; ok && route.ID != "" {
			return route.ID
		}
		return previousID[name]
	}
	formerOwners := func(name string) []domain.OwnerYard {
		var owners []domain.OwnerYard
		for _, yard := range current.Yards {
			if slices.Contains(yard.FormerNames, name) {
				owners = append(owners, yard)
			}
		}
		return owners
	}
	names := slices.Clone(known)
	sort.Strings(names)
	names = slices.Compact(names)
	state := make(map[string]bool, len(names))
	for _, name := range names {
		state[name] = true
	}
	targets := map[string][]string{}
	type move struct {
		name   string
		target domain.OwnerYard
	}
	var moves []move
	for _, name := range names {
		yard, present := byName[name]
		var target *domain.OwnerYard
		if hinted, found := byID[routeID(name)]; found && hinted.Name != name && (!present || slices.Contains(hinted.FormerNames, name)) {
			target = &hinted
		} else if !present {
			switch candidates := formerOwners(name); len(candidates) {
			case 0:
				continue
			case 1:
				target = &candidates[0]
			default:
				plan.Conflicts = append(plan.Conflicts, fmt.Errorf("OwnerHost %s has several yards that claim former yard %q", current.HostID, name))
				continue
			}
		}
		if target == nil {
			// The name wins: its route re-learns the ID of the yard under it.
			if _, routed := connection.Yards[name]; routed && yard.ID != "" && connection.Yards[name].ID != yard.ID {
				plan.Learned[name] = yard.ID
			}
			continue
		}
		moves = append(moves, move{name, *target})
	}
	moving := map[string]bool{}
	for _, move := range moves {
		moving[move.name] = true
	}
	// The ID a route that stays under its name learns in this refresh. Only
	// state kept for the yard that held the name before (the reset one) is
	// replaced; state the route kept after it learned this ID is newer.
	learnedNow := func(name string) string {
		if moving[name] {
			return ""
		}
		return plan.Learned[name]
	}
	for _, move := range moves {
		name, target := move.name, move.target
		merge := false
		if state[target.Name] {
			if target.ID == "" || learnedNow(target.Name) != target.ID {
				plan.Conflicts = append(plan.Conflicts, fmt.Errorf("OwnerHost %s yard %q was renamed to %q, which already has controller state", current.HostID, name, target.Name))
				continue
			}
			merge = true
		}
		targets[target.Name] = append(targets[target.Name], name)
		plan.Renames = append(plan.Renames, YardRename{Old: name, New: target.Name, ID: target.ID, Merge: merge})
	}
	plan.Renames = slices.DeleteFunc(plan.Renames, func(rename YardRename) bool {
		if len(targets[rename.New]) == 1 {
			return false
		}
		plan.Conflicts = append(plan.Conflicts, fmt.Errorf("OwnerHost %s yard %q was renamed to %q together with %v", current.HostID, rename.Old, rename.New, targets[rename.New]))
		return true
	})
	return plan
}

// RoutedYardNames lists the yard directories under this owner's routing state.
func (store Connections) RoutedYardNames(hostID string) ([]string, error) {
	entries, err := os.ReadDir(store.routingPath(hostID))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() && domain.SafeName(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

type yardAdoptionJournal struct {
	SchemaVersion int            `json:"schemaVersion"`
	OldConnection Connection     `json:"oldConnection"`
	NewConnection Connection     `json:"newConnection"`
	Renames       []YardRename   `json:"renames"`
	Aliases       []AliasRewrite `json:"aliases,omitempty"`
	Snapshot      Snapshot       `json:"snapshot"`
}

// YardAdoptionJournalName is the pending journal of a yard rename adoption.
const YardAdoptionJournalName = "yard-rename-adoption.json"

func (store Connections) yardAdoptionPath() string {
	return filepath.Join(store.Root, YardAdoptionJournalName)
}

// AdoptYardRenames follows owner-side yard renames observed in one trusted
// refresh. It is journaled: once the journal is published every later step
// moves forward, and Recover completes an interrupted adoption.
func (store Connections) AdoptYardRenames(connection Connection, snapshot Snapshot, aliases AliasRegistrations) (YardAdoptionPlan, error) {
	releaseMutation, err := store.acquireHostMutations(context.Background(), []string{connection.HostID}, true, false)
	if err != nil {
		return YardAdoptionPlan{}, err
	}
	defer releaseMutation()
	connectionsMu.Lock()
	defer connectionsMu.Unlock()
	release, err := store.lock()
	if err != nil {
		return YardAdoptionPlan{}, err
	}
	defer release()
	if err := store.recoverPendingLocked(connection.HostID); err != nil {
		return YardAdoptionPlan{}, err
	}
	if snapshot.Inventory.HostID != connection.HostID || snapshot.FetchedAt.IsZero() {
		return YardAdoptionPlan{}, errors.New("yard rename adoption requires this owner's authoritative inventory")
	}
	// The caller may hold an effective connection with compatibility routes;
	// only the persisted registration is adopted.
	registered, err := store.list()
	if err != nil {
		return YardAdoptionPlan{}, err
	}
	found := false
	for _, current := range registered {
		if current.HostID == connection.HostID && current.Destination == connection.Destination {
			connection, found = current, true
		}
	}
	if !found {
		return YardAdoptionPlan{}, nil
	}
	routed, err := store.RoutedYardNames(connection.HostID)
	if err != nil {
		return YardAdoptionPlan{}, err
	}
	var previous *domain.OwnerInventory
	if cached, err := store.cache().Read(connection.HostID); err == nil {
		previous = &cached.Inventory
	}
	known := append(slices.Collect(maps.Keys(connection.Yards)), routed...)
	if aliases != nil {
		aliasYards, err := aliases.Yards(connection.Destination)
		if err != nil {
			return YardAdoptionPlan{}, fmt.Errorf("read alias registrations: %w", err)
		}
		known = append(known, aliasYards...)
	}
	plan := PlanYardAdoption(connection, known, previous, snapshot.Inventory)
	if len(plan.Renames) == 0 && len(plan.Learned) == 0 {
		return plan, nil
	}
	updated := connection
	updated.Yards = maps.Clone(connection.Yards)
	for name, id := range plan.Learned {
		route := updated.Yards[name]
		route.ID = id
		updated.Yards[name] = route
	}
	for _, rename := range plan.Renames {
		route, ok := updated.Yards[rename.Old]
		if !ok {
			continue
		}
		delete(updated.Yards, rename.Old)
		route.ID = rename.ID
		updated.Yards[rename.New] = route
	}
	if len(plan.Renames) == 0 {
		return plan, store.writeConnectionFile(updated)
	}
	journal := yardAdoptionJournal{
		SchemaVersion: yardAdoptionSchema, OldConnection: connection, NewConnection: updated,
		Renames: plan.Renames, Snapshot: snapshot,
	}
	if aliases != nil {
		journal.Aliases, err = aliases.Rewrites(connection.Destination, plan.Renames)
		if err != nil {
			return plan, fmt.Errorf("plan alias rewrites: %w", err)
		}
	}
	if err := validateYardAdoptionJournal(journal); err != nil {
		return plan, err
	}
	payload, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return plan, err
	}
	if err := store.writeJournal(store.yardAdoptionPath(), append(payload, '\n')); err != nil {
		return plan, err
	}
	return plan, store.applyYardAdoptionLocked(journal)
}

func (store Connections) recoverYardAdoptionLocked(heldHostIDs ...string) error {
	journal, exists, err := store.readYardAdoptionJournal()
	if err != nil || !exists {
		return err
	}
	release, err := store.acquireRecoveryMutation(heldHostIDs, []string{journal.NewConnection.HostID})
	if err != nil {
		return err
	}
	defer release()
	return store.applyYardAdoptionLocked(journal)
}

func (store Connections) applyYardAdoptionLocked(journal yardAdoptionJournal) error {
	if err := store.writeConnectionFile(journal.NewConnection); err != nil {
		return err
	}
	hostRouting := store.routingPath(journal.NewConnection.HostID)
	for _, rename := range journal.Renames {
		oldPath, newPath := filepath.Join(hostRouting, rename.Old), filepath.Join(hostRouting, rename.New)
		_, oldErr := os.Lstat(oldPath)
		_, newErr := os.Lstat(newPath)
		switch {
		case oldErr == nil && errors.Is(newErr, os.ErrNotExist):
			if err := store.hitIO(ownerIORoutingRename); err != nil {
				return err
			}
			if err := os.Rename(oldPath, newPath); err != nil {
				return err
			}
			if err := store.syncDirectory(hostRouting); err != nil {
				return err
			}
		case errors.Is(oldErr, os.ErrNotExist):
			// Either no routing state existed or a previous apply moved it.
		case oldErr == nil && newErr == nil && rename.Merge:
			// The reset yard's state goes first; a rerun then moves this
			// yard's state like any other rename.
			if err := store.hitIO(ownerIORoutingRename); err != nil {
				return err
			}
			if err := os.RemoveAll(newPath); err != nil {
				return err
			}
			if err := os.Rename(oldPath, newPath); err != nil {
				return err
			}
			if err := store.syncDirectory(hostRouting); err != nil {
				return err
			}
		case oldErr == nil && newErr == nil:
			// State that appeared under the new name meanwhile wins; the old
			// state stays, and the next refresh reports it as a conflict.
		default:
			return errors.Join(oldErr, newErr)
		}
	}
	for _, alias := range journal.Aliases {
		if err := store.applyAliasRewrite(alias); err != nil {
			return err
		}
	}
	if err := store.cache().Write(journal.Snapshot); err != nil {
		return err
	}
	if err := store.hitIO(ownerIOJournalCleanup); err != nil {
		return err
	}
	path := store.yardAdoptionPath()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return store.syncDirectory(filepath.Dir(path))
}

func (store Connections) applyAliasRewrite(alias AliasRewrite) error {
	info, err := os.Lstat(alias.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil // Replaced by the operator: not the adoption's to edit.
	}
	current, err := os.ReadFile(alias.Path)
	if err != nil {
		return err
	}
	assignments, err := config.ParsePersistentAssignments(alias.Path, current)
	if err != nil {
		return nil // An operator edit; config validation reports it.
	}
	value := "default"
	for _, assignment := range assignments {
		if assignment.Name == "OWNER_YARD_NAME" && assignment.Value != "" {
			value = assignment.Value
		}
	}
	if value != alias.Old {
		return nil
	}
	after, err := config.Catalog{}.EditPersistentAssignmentsContent(alias.Path, current, []config.PersistentAssignment{{Name: "OWNER_YARD_NAME", Value: alias.New}})
	if err != nil {
		return nil
	}
	if err := store.hitIO(ownerIOConnectionWrite); err != nil {
		return err
	}
	return safefs.WriteFile(alias.Path, after, safefs.Options{Mode: info.Mode().Perm(), ExactMode: true, TempPattern: ".alias-*"})
}

func validateYardAdoptionJournal(journal yardAdoptionJournal) error {
	if journal.SchemaVersion != yardAdoptionSchema || len(journal.Renames) == 0 ||
		journal.OldConnection.HostID != journal.NewConnection.HostID ||
		journal.OldConnection.Destination != journal.NewConnection.Destination ||
		journal.Snapshot.Inventory.HostID != journal.NewConnection.HostID || journal.Snapshot.FetchedAt.IsZero() {
		return errors.New("yard rename adoption journal is invalid")
	}
	if err := journal.OldConnection.Validate(); err != nil {
		return err
	}
	if err := journal.NewConnection.Validate(); err != nil {
		return err
	}
	if err := journal.Snapshot.Inventory.Validate(); err != nil {
		return err
	}
	for _, rename := range journal.Renames {
		if !domain.SafeName(rename.Old) || !domain.SafeName(rename.New) || rename.Old == rename.New || !domain.OwnerYardIDShape(rename.ID) {
			return errors.New("yard rename adoption journal has an invalid rename")
		}
	}
	for _, alias := range journal.Aliases {
		if !filepath.IsAbs(alias.Path) || !domain.SafeName(alias.Old) || !domain.SafeName(alias.New) || alias.Old == alias.New {
			return errors.New("yard rename adoption journal has an invalid alias rewrite")
		}
	}
	return nil
}

func (store Connections) readYardAdoptionJournal() (yardAdoptionJournal, bool, error) {
	payload, err := os.ReadFile(store.yardAdoptionPath())
	if errors.Is(err, os.ErrNotExist) {
		return yardAdoptionJournal{}, false, nil
	}
	if err != nil {
		return yardAdoptionJournal{}, false, err
	}
	if len(payload) > 8*1024*1024 {
		return yardAdoptionJournal{}, false, errors.New("yard rename adoption journal is too large")
	}
	var journal yardAdoptionJournal
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&journal); err != nil {
		return yardAdoptionJournal{}, false, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return yardAdoptionJournal{}, false, errors.New("yard rename adoption journal has trailing data")
	}
	return journal, true, validateYardAdoptionJournal(journal)
}

// YardAdoptionProblemsName holds, per owner, why the last refresh could not
// adopt its yard renames. A refresh still succeeds and stores its snapshot;
// yard check reports the problem, and the next successful adoption clears it.
const YardAdoptionProblemsName = "yard-rename-adoption-problems"

func (store Connections) yardAdoptionProblemPath(hostID string) string {
	return filepath.Join(store.Root, YardAdoptionProblemsName, hostID)
}

// RecordYardAdoptionProblem keeps the refusal of one owner's adoption.
func (store Connections) RecordYardAdoptionProblem(hostID string, problem error) error {
	if !domain.SafeName(hostID) {
		return errors.New("invalid owner HostID")
	}
	if err := os.MkdirAll(filepath.Join(store.Root, YardAdoptionProblemsName), 0o700); err != nil {
		return err
	}
	return safefs.WriteFile(store.yardAdoptionProblemPath(hostID), []byte(problem.Error()+"\n"), safefs.Options{Mode: 0o600, ExactMode: true})
}

// ClearYardAdoptionProblem forgets a problem after a successful adoption.
func (store Connections) ClearYardAdoptionProblem(hostID string) error {
	if !domain.SafeName(hostID) {
		return nil
	}
	if err := os.Remove(store.yardAdoptionProblemPath(hostID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// YardAdoptionProblems lists the recorded problems by owner HostID.
func (store Connections) YardAdoptionProblems() (map[string]string, error) {
	entries, err := os.ReadDir(filepath.Join(store.Root, YardAdoptionProblemsName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	problems := map[string]string{}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !domain.SafeName(entry.Name()) {
			continue
		}
		content, err := os.ReadFile(filepath.Join(store.Root, YardAdoptionProblemsName, entry.Name()))
		if err != nil {
			return nil, err
		}
		problems[entry.Name()] = string(bytes.TrimSpace(content))
	}
	return problems, nil
}
