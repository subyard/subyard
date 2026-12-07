package credentialruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
		if h.unlisted(revision) {
			return revision.ActorID
		}
		pending = append(pending, revision.Parents...)
	}
	return ""
}

// unlisted reports whether a retired actor wrote revision outside its
// retired history here.
func (h *holds) unlisted(revision domain.CredentialMetadata) bool {
	if h == nil {
		return false
	}
	list, retired := h.listed[revision.ActorID]
	_, listed := list[revision.RevisionID]
	return retired && !listed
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

// retiredUnknownExchange is how an older peer answers the retired export.
const retiredUnknownExchange = `unknown keys exchange action "retired-actors"`

// retiredExport lists this host's retired actors for a host that enrolls it.
func (runtime *Runtime) retiredExport() ([]byte, error) {
	actors, err := runtime.retiredActorIDs()
	if err != nil {
		return nil, err
	}
	list := []retiredActor{}
	for _, actor := range actors {
		keys, _, err := runtime.retiredKeys(actor)
		if err != nil {
			return nil, err
		}
		list = append(list, retiredActor{1, actor, keys.AgeRecipient, keys.SigningPublic, keys.revisions})
	}
	return json.Marshal(list)
}

// retiredImports selects the retired actors an enrolled peer exports that
// are unknown here, skipping this host. An actor still trusted here keeps its
// live keys and is named in kept. An entry whose actor ID does not derive from
// its signing key, with a malformed revision list, repeated, or retired here
// with other keys is refused.
func (runtime *Runtime) retiredImports(name string, payload []byte) (imports []retiredActor, kept []string, err error) {
	var list []retiredActor
	if len(bytes.TrimSpace(payload)) != 0 {
		decoder := json.NewDecoder(bytes.NewReader(payload))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&list); err != nil {
			return nil, nil, fmt.Errorf("peer %q sent invalid retired actors: %w", name, err)
		}
		if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
			return nil, nil, fmt.Errorf("peer %q sent retired actors with trailing data", name)
		}
	}
	identity, err := runtime.Identity()
	if err != nil {
		return nil, nil, err
	}
	var refusals []error
	seen := map[string]bool{}
	for _, entry := range list {
		if seen[entry.ActorID] {
			refusals = append(refusals, fmt.Errorf("peer %q exports retired actor %q more than once", name, entry.ActorID))
			continue
		}
		seen[entry.ActorID] = true
		digest := sha256.Sum256([]byte(entry.SigningPublic + "\n"))
		if entry.SchemaVersion != 1 || entry.ActorID != "host-"+hex.EncodeToString(digest[:8]) ||
			validateIdentity(Identity{SchemaVersion: credentialSchema, ActorID: entry.ActorID, IdentityScope: "host",
				AgeRecipient: entry.AgeRecipient, SigningPublic: entry.SigningPublic}) != nil {
			refusals = append(refusals, fmt.Errorf("peer %q exports retired actor %q whose keys do not match its ID", name, entry.ActorID))
			continue
		}
		valid := true
		for revision, digest := range entry.Revisions {
			valid = valid && domain.SafeID(revision) && len(digest) == 64 && strings.Trim(digest, "0123456789abcdef") == ""
		}
		if !valid {
			refusals = append(refusals, fmt.Errorf("peer %q exports retired actor %q with a malformed revision list", name, entry.ActorID))
			continue
		}
		if entry.ActorID == identity.ActorID {
			continue // the peer retired this host; the new trust enrolls it again there
		}
		if _, live, err := runtime.resolveActor(entry.ActorID, false); err != nil {
			return nil, nil, err
		} else if live {
			kept = append(kept, entry.ActorID)
			continue
		}
		if keys, found, err := runtime.retiredKeys(entry.ActorID); err != nil {
			return nil, nil, err
		} else if found && (keys.SigningPublic != entry.SigningPublic || keys.AgeRecipient != entry.AgeRecipient) {
			refusals = append(refusals, fmt.Errorf("actor %s is retired here with other keys than on peer %q; check both hosts before trusting @%s", entry.ActorID, name, name))
		} else if !found {
			imports = append(imports, entry)
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return nil, nil, err
	}
	return imports, kept, nil
}

// writeRetiredImports stores retired actors selected by retiredImports.
func (runtime *Runtime) writeRetiredImports(imports []retiredActor) error {
	for _, entry := range imports {
		payload, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		if err := atomicWrite(runtime.retiredPath(entry.ActorID), payload, 0o600); err != nil {
			return err
		}
	}
	return nil
}
