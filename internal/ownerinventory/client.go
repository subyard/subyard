package ownerinventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
)

const Capability = rpc.CapabilityOwnerInventoryV1

const ReleaseReadinessCapability = rpc.CapabilityReleaseReadinessV1

// ProfileDashboardStatusCapability preserves the legacy closed status response while
// allowing controllers to render profile dashboard routes through VM guest SSH.
const ProfileDashboardStatusCapability = rpc.CapabilityYardStatusProfileDashboardsV1

var errCapabilityUnsupported = errors.New("owner RPC capability unsupported")

var ErrIntegrity = errors.New("owner inventory integrity violation")

type Client struct {
	Transport ports.RemoteTransport
	Target    string

	verifiedFingerprint string
}

type FetchResult struct {
	Inventory domain.OwnerInventory
	Rename    *IdentityProof
}

func (client Client) Fetch(ctx context.Context, expectedHostID string) (domain.OwnerInventory, error) {
	inventory, err := client.fetch(ctx)
	if err != nil {
		return domain.OwnerInventory{}, err
	}
	if expectedHostID != "" && inventory.HostID != expectedHostID {
		return inventory, fmt.Errorf(
			"%w: owner HostID mismatch: connection is %q, response is %q", ErrIntegrity,
			expectedHostID, inventory.HostID,
		)
	}
	return inventory, nil
}

func (client Client) FetchForConnection(ctx context.Context, connection Connection) (FetchResult, error) {
	if err := connection.Validate(); err != nil {
		return FetchResult{}, err
	}
	trust, err := connection.RequireTrust()
	if err != nil || client.verifiedFingerprint == "" ||
		client.verifiedFingerprint != trust.Fingerprint {
		return FetchResult{}, fmt.Errorf(
			"%w: owner refresh lacks verified SSH host trust", ErrIntegrity,
		)
	}
	inventory, err := client.fetch(ctx)
	if err != nil {
		return FetchResult{}, err
	}
	result := FetchResult{Inventory: inventory}
	if inventory.HostID == connection.HostID {
		return result, nil
	}
	result.Rename = &IdentityProof{
		ExpectedHostID: connection.HostID, ObservedHostID: inventory.HostID,
		Destination: connection.Destination, TrustFingerprint: trust.Fingerprint,
	}
	return result, nil
}

func RefreshConnection(
	ctx context.Context, client Client, store Connections, connection Connection, fetchedAt time.Time,
) (domain.OwnerInventory, error) {
	return RefreshConnectionWithAliases(ctx, client, store, connection, fetchedAt, nil, nil)
}

// RefreshConnectionWithAliases also follows owner-side yard renames, including
// the controller alias registrations that address a renamed yard. A failed
// adoption fails the refresh, so the previous snapshot stays and the next
// refresh repeats it; warn receives each conflict the name won.
func RefreshConnectionWithAliases(
	ctx context.Context, client Client, store Connections, connection Connection, fetchedAt time.Time,
	aliases AliasRegistrations, warn func(string),
) (domain.OwnerInventory, error) {
	fetched, err := client.FetchForConnection(ctx, connection)
	if err != nil {
		return domain.OwnerInventory{}, err
	}
	snapshot := Snapshot{FetchedAt: fetchedAt.UTC(), Inventory: fetched.Inventory}
	if fetched.Rename != nil {
		if err := store.AdoptHostID(*fetched.Rename, snapshot); err != nil {
			return domain.OwnerInventory{}, fmt.Errorf("adopt owner HostID rename: %w", err)
		}
		connection.HostID = fetched.Inventory.HostID
	}
	conflicts, err := store.AdoptYardRenames(connection, snapshot, aliases)
	if warn != nil {
		for _, conflict := range conflicts {
			warn(conflict)
		}
	}
	if err != nil {
		return domain.OwnerInventory{}, fmt.Errorf("adopt owner yard rename: %w", err)
	}
	return fetched.Inventory, nil
}

func (client Client) fetch(ctx context.Context) (domain.OwnerInventory, error) {
	raw, capabilities, err := client.callNegotiated(ctx, "inventory", rpc.MethodOwnerInventory, Capability)
	if err != nil {
		return domain.OwnerInventory{}, err
	}
	var inventory domain.OwnerInventory
	if err := json.Unmarshal(raw, &inventory); err != nil {
		return inventory, fmt.Errorf("%w: invalid inventory JSON", ErrIntegrity)
	}
	// A yard ID counts only from an owner that negotiates yard-identity-v1;
	// a controller follows no rename by an ID the owner does not declare.
	if !slices.Contains(capabilities, rpc.CapabilityYardIdentityV1) {
		for index := range inventory.Yards {
			inventory.Yards[index].ID = ""
		}
	}
	// A readiness member counts only under yard-readiness-v1; a malformed one
	// is dropped and leaves the rest of the inventory.
	readiness := slices.Contains(capabilities, rpc.CapabilityYardReadinessV1)
	for index, yard := range inventory.Yards {
		if yard.Readiness != nil && (!readiness || yard.Readiness.Validate() != nil) {
			inventory.Yards[index].Readiness = nil
		}
	}
	if err := inventory.Validate(); err != nil {
		return inventory, fmt.Errorf("%w: %v", ErrIntegrity, err)
	}
	return inventory, nil
}

func (client Client) YardStatus(ctx context.Context) (domain.YardStatus, error) {
	raw, err := client.call(ctx, "status", rpc.MethodYardStatusProfileDashboards, ProfileDashboardStatusCapability)
	if errors.Is(err, errCapabilityUnsupported) {
		raw, err = client.call(ctx, "status", rpc.MethodYardStatus, rpc.CapabilityYardStatus)
	}
	if err != nil {
		return domain.YardStatus{}, err
	}
	var status domain.YardStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return status, errors.New("owner returned invalid yard status JSON")
	}
	return status, nil
}

func (client Client) ReleaseReadiness(ctx context.Context) (*domain.ReleaseReadiness, error) {
	raw, err := client.call(ctx, "release-readiness", rpc.MethodReleaseReadiness, ReleaseReadinessCapability)
	if errors.Is(err, errCapabilityUnsupported) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var readiness domain.ReleaseReadiness
	if err := json.Unmarshal(raw, &readiness); err != nil {
		return nil, errors.New("owner returned invalid release readiness JSON")
	}
	return &readiness, nil
}

func (client Client) call(ctx context.Context, id, method, capability string) (json.RawMessage, error) {
	raw, _, err := client.callNegotiated(ctx, id, method, capability)
	return raw, err
}

// callNegotiated also returns the capabilities the owner negotiated.
func (client Client) callNegotiated(ctx context.Context, id, method, capability string) (json.RawMessage, []string, error) {
	if client.Transport == nil {
		return nil, nil, errors.New("owner RPC transport is required")
	}
	deadline, hasDeadline := ctx.Deadline()
	var request bytes.Buffer
	codec := rpc.NewCodec(bytes.NewReader(nil), &request)
	if err := codec.Write(rpc.Request{
		Version: rpc.ProtocolVersion, Type: "request", ID: "negotiate", Method: rpc.MethodRpcNegotiate,
	}); err != nil {
		return nil, nil, err
	}
	call := rpc.Request{
		Version: rpc.ProtocolVersion, Type: "request", ID: id, Method: method,
		Params: json.RawMessage(`{}`),
	}
	if hasDeadline {
		call.Deadline = &deadline
	}
	if err := codec.Write(call); err != nil {
		return nil, nil, err
	}
	response, err := client.Transport.Call(ctx, client.Target, request.Bytes())
	if err != nil {
		return nil, nil, err
	}
	return decodeResponse(response, id, capability)
}

func decodeResponse(payload []byte, responseID, capability string) (json.RawMessage, []string, error) {
	codec := rpc.NewCodec(bytes.NewReader(payload), io.Discard)
	var negotiated bool
	var capabilities []string
	for {
		response, err := codec.ReadResponse()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("decode owner RPC: %w", err)
		}
		if response.Error != nil {
			return nil, nil, response.Error
		}
		switch response.ID {
		case "negotiate":
			payload, err := json.Marshal(response.Result)
			if err != nil {
				return nil, nil, err
			}
			var result struct {
				Capabilities []string `json:"capabilities"`
			}
			if err := json.Unmarshal(payload, &result); err != nil {
				return nil, nil, errors.New("owner returned invalid negotiation result")
			}
			if !slices.Contains(result.Capabilities, capability) {
				return nil, nil, fmt.Errorf(
					"%w: owner does not support %s; update Subyard on the owner host", errCapabilityUnsupported, capability,
				)
			}
			negotiated, capabilities = true, result.Capabilities
		case responseID:
			if !negotiated {
				return nil, nil, errors.New("owner response arrived before negotiation")
			}
			encoded, err := json.Marshal(response.Result)
			if err != nil {
				return nil, nil, err
			}
			if len(encoded) > rpc.MaxFrameSize {
				return nil, nil, errors.New("owner response exceeds the RPC response limit")
			}
			return encoded, capabilities, nil
		}
	}
	return nil, nil, errors.New("owner returned no RPC response")
}

type FetchFunc func(context.Context, string) (domain.OwnerInventory, error)

type Clock interface {
	Now() time.Time
}
