package credentialruntime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

// PQIdentityPending reports whether ensurePQIdentity has work: an initialized
// host with a classic age identity and no own post-quantum statement yet.
func (runtime *Runtime) PQIdentityPending() (bool, error) {
	if !runtime.Initialized() {
		return false, nil
	}
	identity, err := runtime.rawIdentity()
	if err != nil {
		return false, err
	}
	if credential.IsPQRecipient(identity.AgeRecipient) {
		return false, nil
	}
	_, _, found, err := runtime.storedPQStatement(identity.ActorID)
	return !found && err == nil, err
}

// ensurePQIdentity gives a classic host its set-once PQ identity: it creates
// identity/age-pq.txt when absent, derives its recipient and stores the
// statement signed with the unchanged signing key. A stored statement is never
// replaced, so a key that does not match it stays blocked in InspectPQIdentity.
func (runtime *Runtime) ensurePQIdentity(ctx context.Context) error {
	return runtime.withLock(ctx, func() error {
		pending, err := runtime.PQIdentityPending()
		if err != nil || !pending {
			return err
		}
		identity, err := runtime.rawIdentity()
		if err != nil {
			return err
		}
		if _, err := os.Lstat(runtime.agePQIdentity); errors.Is(err, fs.ErrNotExist) {
			key, err := runtime.run(ctx, runtime.ageKeygen, []string{"-pq"}, nil, nil)
			if err != nil {
				return fmt.Errorf("generate post-quantum age identity: %w", err)
			}
			err = safefs.WriteFile(runtime.agePQIdentity, key, safefs.Options{
				Mode: 0o600, ParentMode: 0o700, TempPattern: ".subyard-write-*", NoReplace: true,
			})
			clear(key)
			if err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		derived, err := runtime.run(ctx, runtime.ageKeygen, []string{"-y", runtime.agePQIdentity}, nil, nil)
		if err != nil {
			return fmt.Errorf("derive post-quantum recipient: %w", err)
		}
		statement := credential.PQStatement{
			SchemaVersion: 1, Kind: credential.PQStatementKind, ActorID: identity.ActorID,
			AgeRecipient: identity.AgeRecipient, SigningPublic: identity.SigningPublic,
			PQRecipient: strings.TrimSpace(string(derived)),
		}
		if err := credential.ValidatePQRecipient(statement.PQRecipient); err != nil {
			return fmt.Errorf("%s does not hold a post-quantum age identity: %w", runtime.agePQIdentity, err)
		}
		payload, err := credential.CanonicalPQStatement(statement)
		if err != nil {
			return err
		}
		signature, err := runtime.signPQStatement(ctx, payload)
		if err != nil {
			return err
		}
		own := actorKeys{AgeRecipient: identity.AgeRecipient, SigningPublic: identity.SigningPublic, live: true}
		if err := runtime.verifyPQEntry(ctx, statement, payload, signature, own); err != nil {
			return fmt.Errorf("own post-quantum statement: %w", err)
		}
		path := runtime.pqStatementPath(identity.ActorID)
		if err := atomicWrite(path+".sig", signature, 0o600); err != nil {
			return err
		}
		if err := safefs.WriteFile(path, payload, safefs.Options{
			Mode: 0o600, ParentMode: 0o700, TempPattern: ".subyard-write-*", NoReplace: true,
		}); err != nil {
			return err
		}
		fmt.Fprintf(runtime.config.Stderr, "  [ ok ] created the post-quantum age identity %s and its signed statement\n", runtime.agePQIdentity)
		return nil
	})
}

func (runtime *Runtime) signPQStatement(ctx context.Context, payload []byte) ([]byte, error) {
	temporary, err := os.MkdirTemp("", ".subyard-pq-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temporary)
	path := filepath.Join(temporary, pqStatementName)
	if err := atomicWrite(path, payload, 0o600); err != nil {
		return nil, err
	}
	if _, err := runtime.run(ctx, runtime.sshKeygen,
		[]string{"-Y", "sign", "-q", "-f", runtime.signingKey, "-n", credential.PQStatementNamespace, path}, nil, nil); err != nil {
		return nil, fmt.Errorf("sign own post-quantum statement: %w", err)
	}
	return os.ReadFile(path + ".sig")
}

// pqCapable reports whether an actor can receive post-quantum records: a
// PQ-only identity or a stored statement bound to its keys.
func (runtime *Runtime) pqCapable(actor string, keys actorKeys) (bool, error) {
	if credential.IsPQRecipient(keys.AgeRecipient) {
		return true, nil
	}
	recipient, err := runtime.pqRecipient(actor, keys)
	return recipient != "", err
}

// pqWriteReady reports whether a new value may start a post-quantum history:
// this host's own PQ identity is usable and no involved actor has a
// statement conflict; for the shared ledger every trusted peer must also be
// PQ-capable, since every peer verifies the whole shared history.
func (runtime *Runtime) pqWriteReady(ctx context.Context, scope ledgerScope, recipients []string) (bool, error) {
	identity, err := runtime.Identity()
	if err != nil {
		return false, err
	}
	own := actorKeys{AgeRecipient: identity.AgeRecipient, SigningPublic: identity.SigningPublic, live: true}
	ready, err := runtime.pqCapable(identity.ActorID, own)
	if err != nil || !ready {
		return false, err
	}
	problems, err := runtime.InspectPQIdentity(ctx)
	if err != nil || len(problems) != 0 {
		return false, err
	}
	conflicts, err := runtime.pqConflicts()
	if err != nil {
		return false, err
	}
	involved := append([]string{identity.ActorID}, recipients...)
	if scope == sharedLedger {
		peers, err := runtime.peers()
		if err != nil {
			return false, err
		}
		for _, peer := range peers {
			if !peer.Trusted {
				continue
			}
			involved = append(involved, peer.ActorID)
			capable, err := runtime.pqCapable(peer.ActorID, actorKeys{AgeRecipient: peer.AgeRecipient, SigningPublic: peer.SigningPublic, live: true})
			if err != nil || !capable {
				return false, err
			}
		}
	}
	for _, actor := range conflicts {
		if slices.Contains(involved, actor) {
			return false, nil
		}
	}
	return true, nil
}

// pqPeerStates maps each trusted peer to whether it is PQ-capable, for status.
func (runtime *Runtime) pqPeerStates(peers []domain.CredentialPeer) (map[string]bool, error) {
	states := make(map[string]bool, len(peers))
	var failures []error
	for _, peer := range peers {
		capable, err := runtime.pqCapable(peer.ActorID, actorKeys{AgeRecipient: peer.AgeRecipient, SigningPublic: peer.SigningPublic, live: true})
		failures = append(failures, err)
		states[peer.Name] = capable
	}
	return states, domain.CollectRefusals(failures...)
}
