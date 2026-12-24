package credentialruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/transport"
	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/shellquote"
)

// pinnedRoute records that the peer actorId was trusted as a connected host:
// every call to it accepts only the server key pinned for the host registered
// at destination. The record lives beside the peer files because releases
// before it reject an unknown field there; they ignore this directory.
type pinnedRoute struct {
	SchemaVersion int    `json:"schemaVersion"`
	ActorID       string `json:"actorId"`
	Destination   string `json:"destination"`
}

func (runtime *Runtime) pinnedRoutePath(actor string) string {
	return filepath.Join(runtime.config.Root, "routes", actor+".json")
}

func (runtime *Runtime) hasPinnedRoute(peer domain.CredentialPeer) (bool, error) {
	var route pinnedRoute
	path := runtime.pinnedRoutePath(peer.ActorID)
	if err := readProtectedJSON(path, &route); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("pinned route record %s: %w", path, err)
	}
	if route.SchemaVersion != credentialSchema || route.ActorID != peer.ActorID {
		return false, fmt.Errorf("pinned route record %s is invalid", path)
	}
	if route.Destination != peer.Dest {
		return false, fmt.Errorf("trust of credential peer %q at %s was interrupted; run yard keys trust for that host again", peer.Name, route.Destination)
	}
	return true, nil
}

// storeTrustedPeer enrolls the peer reached at target. The pinned route is
// recorded before the peer file and dropped after it, so an interruption never
// leaves a peer trusted as a connected host on a route without the pin: a
// record that names another destination than the peer refuses every call.
func (runtime *Runtime) storeTrustedPeer(target Target, identity Identity, manual bool) (domain.CredentialPeer, error) {
	if target.Pinned {
		payload, err := json.Marshal(pinnedRoute{SchemaVersion: credentialSchema, ActorID: identity.ActorID, Destination: target.Destination})
		if err != nil {
			return domain.CredentialPeer{}, err
		}
		if err := atomicWrite(runtime.pinnedRoutePath(identity.ActorID), append(payload, '\n'), 0o600); err != nil {
			return domain.CredentialPeer{}, err
		}
	}
	peer, err := runtime.storePeer(target.Name, identity, target.Transport, target.Destination, target.OwnerYardName, manual)
	if err == nil && !target.Pinned {
		err = runtime.dropPinnedRoute(identity.ActorID)
	}
	return peer, err
}

func (runtime *Runtime) dropPinnedRoute(actor string) error {
	if err := os.Remove(runtime.pinnedRoutePath(actor)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// peerTarget is the route to an enrolled peer.
func (runtime *Runtime) peerTarget(peer domain.CredentialPeer) (Target, error) {
	target := Target{Name: peer.Name, Transport: peer.Transport, Destination: peer.Dest, OwnerYardName: peer.OwnerYardName}
	if peer.Transport != "ssh" {
		return target, nil
	}
	pinned, err := runtime.hasPinnedRoute(peer)
	if err != nil {
		return Target{}, err
	}
	if !pinned {
		// The record goes only after its peer: without the peer, its absence
		// does not mean that the route was never pinned.
		if err := runtime.peerUnchanged(peer); err != nil {
			return Target{}, err
		}
	}
	target.Pinned = pinned
	return target, nil
}

// trustRoute describes the route a trust plan enrolls and the enrollment it
// replaces, and refuses a name that another host's keys already have.
func trustRoute(target Target, identity Identity, peers []domain.CredentialPeer) ([]string, error) {
	var lines []string
	if target.Pinned {
		lines = append(lines, fmt.Sprintf("reach host %s at %s only over its pinned SSH key %s", target.HostID, target.Destination, target.Fingerprint))
	}
	for _, peer := range peers {
		if peer.Name == target.Name && peer.ActorID != identity.ActorID {
			return nil, fmt.Errorf("credential peer %q is enrolled with the keys of actor %s, not %s; run yard keys untrust @%s first",
				peer.Name, peer.ActorID, identity.ActorID, peer.Name)
		}
		if peer.ActorID == identity.ActorID && (peer.Name != target.Name || peer.Dest != target.Destination) {
			lines = append(lines, fmt.Sprintf("replace the enrollment of the same actor as credential peer %q", peer.Name))
		}
	}
	return lines, nil
}

// sshOptions are the options of every SSH connection to target; release
// removes the files they name.
func (runtime *Runtime) sshOptions(ctx context.Context, target Target) ([]string, func(), error) {
	options, release := []string(nil), func() {}
	if target.Pinned {
		if runtime.config.PinnedSSH == nil {
			return nil, nil, errors.New("pinned SSH routes are unavailable")
		}
		var err error
		if options, release, err = runtime.config.PinnedSSH(ctx, target.Destination); err != nil {
			return nil, nil, err
		}
	}
	return append(options, "-o", "BatchMode=yes", "-o", "ConnectTimeout="+strconv.Itoa(runtime.sshTimeout)), release, nil
}

// gitSSHEnvironment makes git reach target as every other call does.
func gitSSHEnvironment(target Target, options []string) map[string]string {
	environment := map[string]string{"GIT_SSH_COMMAND": shellquote.Command(append([]string{"ssh"}, options...))}
	if target.Pinned {
		// url.*.insteadOf in the operator's Git configuration may name another destination.
		environment["GIT_CONFIG_GLOBAL"] = "/dev/null"
		environment["GIT_CONFIG_NOSYSTEM"] = "1"
	}
	return environment
}

// sshFailure is the error of a peer call over ssh. It names a failed
// connection, which the last sync reports as unreachable. Over a pinned route
// it repeats no text of ssh or the host, only the answers this ledger acts on.
func sshFailure(target Target, arguments []string, err error) error {
	var tool *toolError
	if !errors.As(err, &tool) {
		return err
	}
	unreachable := tool.exitCode == 255
	switch {
	case !target.Pinned && unreachable:
		return fmt.Errorf("%s: %w", credential.SyncErrorUnreachable, err)
	case !target.Pinned:
		return err
	case transport.HostKeyChanged(tool.message):
		return fmt.Errorf("the SSH server key at %s is not the pinned one; check the host, then run yard host repair", target.Destination)
	case unreachable:
		return fmt.Errorf("%s: no answer from %s over its pinned SSH key", credential.SyncErrorUnreachable, target.Destination)
	}
	answers := []string{ledgerBusy, unverifiedHistory}
	if len(arguments) > 1 {
		answers = append(answers, fmt.Sprintf("unknown keys exchange action %q", arguments[1]))
	}
	for _, answer := range answers {
		if strings.Contains(tool.message, answer) {
			return fmt.Errorf("the host at %s answered: %s", target.Destination, answer)
		}
	}
	return fmt.Errorf("the host at %s refused %s; run yard keys status there", target.Destination, strings.Join(arguments[:min(2, len(arguments))], " "))
}
