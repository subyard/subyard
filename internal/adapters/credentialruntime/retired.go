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
	"strings"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
)

const (
	// unverifiedHistory marks a refusal of history signed by an untrusted
	// key; it crosses the transport as text.
	unverifiedHistory = credential.SyncErrorUnverifiedHistory
	// retiredUnknownExchange is how an older peer answers the retired export.
	retiredUnknownExchange = `unknown keys exchange action "retired-actors"`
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
	retired, err := runtime.retiredActorIDs()
	if err != nil {
		return nil, err
	}
	kept := make([]string, 0, len(actors))
	for _, actor := range actors {
		if !slices.Contains(retired, actor) {
			kept = append(kept, actor)
		}
	}
	return kept, nil
}

// withoutUnmergedRetired drops the revisions of retired actors that are
// neither in the shared ledger tree at their retirement here nor built on by
// another actor: they never become heads, so they are never materialized,
// merged or re-encrypted.
func (runtime *Runtime) withoutUnmergedRetired(ctx context.Context, revisions []domain.CredentialMetadata) ([]domain.CredentialMetadata, error) {
	actors, err := runtime.retiredActorIDs()
	if err != nil || len(actors) == 0 {
		return revisions, err
	}
	retired := map[string]map[string]bool{}
	for _, actor := range actors {
		keys, _, err := runtime.retiredKeys(actor)
		if err != nil {
			return nil, err
		}
		if retired[actor], err = runtime.retiredTree(ctx, keys.retiredAt); err != nil {
			return nil, err
		}
	}
	byID := make(map[string]domain.CredentialMetadata, len(revisions))
	var pending []string
	for _, revision := range revisions {
		byID[revision.RevisionID] = revision
		if tree, isRetired := retired[revision.ActorID]; !isRetired || tree[revision.RevisionID] {
			pending = append(pending, revision.RevisionID)
		}
	}
	kept := map[string]bool{}
	for len(pending) != 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if !kept[id] {
			kept[id] = true
			pending = append(pending, byID[id].Parents...)
		}
	}
	result := make([]domain.CredentialMetadata, 0, len(kept))
	for _, revision := range revisions {
		if kept[revision.RevisionID] {
			result = append(result, revision)
		}
	}
	return result, nil
}

// retiredTree lists the revision IDs recorded in the shared ledger tree of
// commit. A commit not in the local history yet, as after an enrollment
// import before the first sync, lists none until it arrives.
func (runtime *Runtime) retiredTree(ctx context.Context, commit string) (map[string]bool, error) {
	return runtime.ledgerTree(ctx, runtime.shared, commit, true)
}

// ledgerTree lists the revision IDs recorded in the tree of commit in the
// ledger repository. A commit not in its history lists none when
// missingEmpty is set and fails otherwise.
func (runtime *Runtime) ledgerTree(ctx context.Context, repository, commit string, missingEmpty bool) (map[string]bool, error) {
	key := repository + "\x00" + commit
	runtime.retiredMutex.Lock()
	cached, found := runtime.ledgerTrees[key]
	runtime.retiredMutex.Unlock()
	if found {
		return cached, nil
	}
	if _, err := runtime.gitRun(ctx, repository, "cat-file", "-e", commit+"^{commit}"); err != nil {
		if !missingEmpty {
			return nil, fmt.Errorf("ledger commit %s: %w", commit, err)
		}
		return map[string]bool{}, nil
	}
	names, err := runtime.gitRun(ctx, repository, "ls-tree", "-r", "--name-only", commit, "--", "records")
	if err != nil {
		return nil, err
	}
	tree := map[string]bool{}
	for _, name := range strings.Split(string(names), "\n") {
		if revision, ok := strings.CutSuffix(filepath.Base(name), ".json"); ok && strings.HasPrefix(name, "records/") {
			tree[revision] = true
		}
	}
	runtime.retiredMutex.Lock()
	defer runtime.retiredMutex.Unlock()
	if runtime.ledgerTrees == nil {
		runtime.ledgerTrees = map[string]map[string]bool{}
	}
	runtime.ledgerTrees[key] = tree
	return tree, nil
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
		list = append(list, retiredActor{retiredSchema, actor, keys.AgeRecipient, keys.SigningPublic, keys.retiredAt})
	}
	return json.Marshal(list)
}

// retiredImports selects the retired actors an enrolled peer exports that
// are unknown here, skipping this host. An actor still trusted here keeps its
// live keys and is named in kept. A repeated entry, one whose actor ID does
// not derive from its signing key, or one retired here with other keys is
// refused.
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
		if !validRetired(entry) {
			refusals = append(refusals, fmt.Errorf("peer %q exports a malformed retired entry for actor %q", name, entry.ActorID))
			continue
		}
		if entry.ActorID != "host-"+hex.EncodeToString(digest[:8]) {
			refusals = append(refusals, fmt.Errorf("peer %q exports retired actor %q whose keys do not match its ID", name, entry.ActorID))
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
		if err := runtime.writeRetired(entry); err != nil {
			return err
		}
	}
	return nil
}
