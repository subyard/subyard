package credentialruntime

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

// lateCredentials maps each shared credential whose head reaches an unlisted
// revision of a retired actor, without passing a revision this host signed,
// to that actor. Such a credential is unresolved: it is neither materialized
// nor merged or re-encrypted automatically until an explicit resolve, rotate
// or rollback.
func (runtime *Runtime) lateCredentials(revisions []domain.CredentialMetadata) (map[string]string, error) {
	result := map[string]string{}
	actors, err := runtime.retiredActorIDs()
	if err != nil || len(actors) == 0 {
		return result, err
	}
	listed := map[string]map[string]string{}
	for _, actor := range actors {
		keys, _, err := runtime.retiredKeys(actor)
		if err != nil {
			return nil, err
		}
		listed[actor] = keys.revisions
	}
	identity, err := runtime.Identity()
	if err != nil {
		return nil, err
	}
	byID := make(map[string]domain.CredentialMetadata, len(revisions))
	for _, revision := range revisions {
		byID[revision.RevisionID] = revision
	}
	for _, credentialID := range credentialIDs(revisions) {
		pending := headIDs(credential.Heads(revisions, credentialID))
		seen := map[string]bool{}
		for len(pending) != 0 && result[credentialID] == "" {
			revision, found := byID[pending[0]]
			pending = pending[1:]
			if !found || seen[revision.RevisionID] || revision.ActorID == identity.ActorID {
				continue
			}
			seen[revision.RevisionID] = true
			if list, retired := listed[revision.ActorID]; retired {
				if _, ok := list[revision.RevisionID]; !ok {
					result[credentialID] = revision.ActorID
				}
			}
			pending = append(pending, revision.Parents...)
		}
	}
	return result, nil
}

func lateCredentialError(credentialID, actor string) error {
	return fmt.Errorf("%s carries a revision that retired actor %s wrote outside its retired history here; resolve, rotate or roll it back before materializing",
		credentialID, actor)
}
