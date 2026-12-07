package credentialruntime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
)

// retiredActorIDs lists retired actors that are neither this host nor a peer.
func (runtime *Runtime) retiredActorIDs() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(runtime.config.Root, "retired"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var actors []string
	for _, entry := range entries {
		actor, found := strings.CutSuffix(entry.Name(), ".json")
		if !found || entry.IsDir() || !domain.SafeID(actor) {
			continue
		}
		if _, live, err := runtime.resolveActor(actor, false); err != nil {
			return nil, err
		} else if !live {
			actors = append(actors, actor)
		}
	}
	return actors, nil
}

// withoutRetired drops retired actors from a new revision's recipients.
func (runtime *Runtime) withoutRetired(actors []string) ([]string, error) {
	kept := make([]string, 0, len(actors))
	for _, actor := range actors {
		if _, live, err := runtime.resolveActor(actor, false); err != nil {
			return nil, err
		} else if !live && domain.SafeID(actor) {
			if _, retired, err := runtime.retiredKeys(actor); err != nil {
				return nil, err
			} else if retired {
				continue
			}
		}
		kept = append(kept, actor)
	}
	return kept, nil
}

// historySigners writes the allowed signers of history into directory: live
// signers and retired actors, whose commits carry no trust of their own.
func (runtime *Runtime) historySigners(directory string) (string, error) {
	payload, err := os.ReadFile(runtime.allowedSigners)
	if err != nil {
		return "", err
	}
	actors, err := runtime.retiredActorIDs()
	if err != nil {
		return "", err
	}
	for _, actor := range actors {
		keys, found, err := runtime.retiredKeys(actor)
		if err != nil {
			return "", err
		}
		if fields := strings.Fields(keys.SigningPublic); found && len(fields) >= 2 {
			payload = append(payload, []byte(actor+" "+fields[0]+" "+fields[1]+"\n")...)
		}
	}
	path := filepath.Join(directory, "allowed_signers")
	return path, atomicWrite(path, payload, 0o600)
}

// holds finds revisions that retired actors wrote outside their retired
// history in one ledger snapshot.
type holds struct {
	byID   map[string]domain.CredentialMetadata
	listed map[string]map[string]string
	self   string
}

func (runtime *Runtime) loadHolds(revisions []domain.CredentialMetadata) (*holds, error) {
	actors, err := runtime.retiredActorIDs()
	if err != nil || len(actors) == 0 {
		return nil, err
	}
	identity, err := runtime.Identity()
	if err != nil {
		return nil, err
	}
	result := &holds{byID: map[string]domain.CredentialMetadata{}, listed: map[string]map[string]string{}, self: identity.ActorID}
	for _, actor := range actors {
		keys, _, err := runtime.retiredKeys(actor)
		if err != nil {
			return nil, err
		}
		result.listed[actor] = keys.revisions
	}
	for _, revision := range revisions {
		result.byID[revision.RevisionID] = revision
	}
	return result, nil
}

// actor returns the retired actor of an unlisted revision reachable from
// starts without passing a revision this host signed, or "".
func (h *holds) actor(starts ...string) string {
	if h == nil {
		return ""
	}
	pending, seen := starts, map[string]bool{}
	for len(pending) != 0 {
		revision, found := h.byID[pending[0]]
		pending = pending[1:]
		if !found || seen[revision.RevisionID] || revision.ActorID == h.self {
			continue
		}
		seen[revision.RevisionID] = true
		if list, retired := h.listed[revision.ActorID]; retired {
			if _, ok := list[revision.RevisionID]; !ok {
				return revision.ActorID
			}
		}
		pending = append(pending, revision.Parents...)
	}
	return ""
}

// base returns the nearest ancestor of head that is not held, if any.
func (h *holds) base(head domain.CredentialMetadata) (domain.CredentialMetadata, bool) {
	pending, seen := []string{head.RevisionID}, map[string]bool{}
	for len(pending) != 0 {
		revision, found := h.byID[pending[0]]
		pending = pending[1:]
		if !found || seen[revision.RevisionID] {
			continue
		}
		seen[revision.RevisionID] = true
		if h.actor(revision.RevisionID) == "" {
			return revision, true
		}
		pending = append(pending, revision.Parents...)
	}
	return domain.CredentialMetadata{}, false
}

// trusted replaces each held head with its nearest ancestor that is not
// held; untrusted reports a held head without one.
func (h *holds) trusted(heads []domain.CredentialMetadata) (result []domain.CredentialMetadata, untrusted bool) {
	for _, head := range heads {
		if h.actor(head.RevisionID) == "" {
			result = append(result, head)
		} else if base, found := h.base(head); found {
			result = append(result, base)
		} else {
			untrusted = true
		}
	}
	return result, untrusted
}

// lateCredentials maps each shared credential whose head reaches an unlisted
// revision of a retired actor, without passing a revision this host signed,
// to that actor. Such a credential is held unresolved: only resolve, rotate,
// rollback, revoke and delete act on it.
func (runtime *Runtime) lateCredentials(revisions []domain.CredentialMetadata) (map[string]string, error) {
	result := map[string]string{}
	held, err := runtime.loadHolds(revisions)
	if err != nil || held == nil {
		return result, err
	}
	for _, credentialID := range credentialIDs(revisions) {
		if actor := held.actor(headIDs(credential.Heads(revisions, credentialID))...); actor != "" {
			result[credentialID] = actor
		}
	}
	return result, nil
}

// heldRevisions lists the credentials holding unlisted revisions of actor.
func (runtime *Runtime) heldRevisions(ctx context.Context, actor string) (int, []string, error) {
	keys, found, err := runtime.retiredKeys(actor)
	if err != nil || !found {
		return 0, nil, err
	}
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		return 0, nil, err
	}
	count, credentials := 0, []string{}
	for _, revision := range revisions {
		if _, listed := keys.revisions[revision.RevisionID]; revision.ActorID == actor && !listed {
			count++
			if !slices.Contains(credentials, revision.CredentialID) {
				credentials = append(credentials, revision.CredentialID)
			}
		}
	}
	sort.Strings(credentials)
	return count, credentials, nil
}

func lateCredentialError(credentialID, actor string) error {
	return fmt.Errorf("%s carries a revision that retired actor %s wrote outside its retired history here; resolve, rotate, roll back, revoke or delete it first",
		credentialID, actor)
}

// unverifiedHistory marks a refusal of history signed by an untrusted key;
// it crosses the transport as text.
const unverifiedHistory = "has a commit without an allowed SSH signature"
