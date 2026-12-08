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
	return runtime.ensurePQIdentityLocked(ctx, runtime.withLock)
}

// AddPQIdentity creates the pending PQ identity during yard update. It waits
// for the ledger lock at most SUBYARD_KEYS_PEER_LOCK_SECONDS, so a stalled
// sync cannot hang the update.
func (runtime *Runtime) AddPQIdentity(ctx context.Context) error {
	if err := runtime.assertBoundary(); err != nil {
		return err
	}
	if err := runtime.requireTools(); err != nil {
		return err
	}
	return runtime.ensurePQIdentityLocked(ctx, func(ctx context.Context, run func() error) error {
		return runtime.withBoundedLock(ctx, ledgerBusy, run)
	})
}

// PQIdentityCreatable reports a pending PQ identity that ensurePQIdentity can
// still create: no age-pq.txt yet, or a private regular file that holds a
// post-quantum key. A key file it would refuse is left to yard init, whose
// refusal names the problem; readiness keeps reporting the pending identity.
func (runtime *Runtime) PQIdentityCreatable(ctx context.Context) (bool, error) {
	pending, err := runtime.PQIdentityPending()
	if err != nil || !pending {
		return false, err
	}
	info, err := os.Lstat(runtime.agePQIdentity)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return false, nil
	}
	derived, err := runtime.run(ctx, runtime.ageKeygen, []string{"-y", runtime.agePQIdentity}, nil, nil)
	if err != nil {
		return false, nil
	}
	return credential.ValidatePQRecipient(strings.TrimSpace(string(derived))) == nil, nil
}

func (runtime *Runtime) ensurePQIdentityLocked(ctx context.Context, lock func(context.Context, func() error) error) error {
	return lock(ctx, func() error {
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
		info, err := os.Lstat(runtime.agePQIdentity)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("post-quantum age identity must be a regular file, not a symlink or special file: %s", runtime.agePQIdentity)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return fmt.Errorf("post-quantum age identity must not be accessible by group or others: %s (mode %04o)",
				runtime.agePQIdentity, info.Mode().Perm())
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
// PQ-capable, since every peer verifies the whole shared history. conflicts
// names the involved actors whose statement conflict alone keeps it classic.
func (runtime *Runtime) pqWriteReady(ctx context.Context, scope ledgerScope, recipients []string) (ready bool, conflicts []string, err error) {
	identity, err := runtime.Identity()
	if err != nil {
		return false, nil, err
	}
	own := actorKeys{AgeRecipient: identity.AgeRecipient, SigningPublic: identity.SigningPublic, live: true}
	if capable, err := runtime.pqCapable(identity.ActorID, own); err != nil || !capable {
		return false, nil, err
	}
	problems, err := runtime.InspectPQIdentity(ctx)
	if err != nil || len(problems) != 0 {
		return false, nil, err
	}
	involved := append([]string{identity.ActorID}, recipients...)
	if scope == sharedLedger {
		peers, err := runtime.peers()
		if err != nil {
			return false, nil, err
		}
		for _, peer := range peers {
			if !peer.Trusted {
				continue
			}
			involved = append(involved, peer.ActorID)
			capable, err := runtime.pqCapable(peer.ActorID, actorKeys{AgeRecipient: peer.AgeRecipient, SigningPublic: peer.SigningPublic, live: true})
			if err != nil || !capable {
				return false, nil, err
			}
		}
	}
	stored, err := runtime.pqConflicts()
	if err != nil {
		return false, nil, err
	}
	for _, actor := range stored {
		if slices.Contains(involved, actor) {
			conflicts = append(conflicts, actor)
		}
	}
	return len(conflicts) == 0, conflicts, nil
}

// pqPeerStates maps each trusted peer to whether it is PQ-capable, for status.
func (runtime *Runtime) pqPeerStates(peers []domain.CredentialPeer) (map[string]string, error) {
	states := make(map[string]string, len(peers))
	var failures []error
	for _, peer := range peers {
		capable, err := runtime.pqCapable(peer.ActorID, actorKeys{AgeRecipient: peer.AgeRecipient, SigningPublic: peer.SigningPublic, live: true})
		failures = append(failures, err)
		switch {
		case err != nil:
			states[peer.Name] = "unknown"
		case capable:
			states[peer.Name] = "yes"
		default:
			states[peer.Name] = "no"
		}
	}
	return states, domain.CollectRefusals(failures...)
}
