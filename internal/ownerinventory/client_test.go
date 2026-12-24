package ownerinventory

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

type errorTransport struct{ err error }

func init() {
	rpc.StrictErrorCodes = true
}

func (transport errorTransport) Call(context.Context, string, []byte) ([]byte, error) {
	return nil, transport.err
}

type responseTransport struct {
	payload []byte
	calls   int
}

func (transport *responseTransport) Call(context.Context, string, []byte) ([]byte, error) {
	transport.calls++
	return transport.payload, nil
}

func framedResponses(t *testing.T, capabilities []string, result any) []byte {
	t.Helper()
	var output bytes.Buffer
	codec := rpc.NewCodec(bytes.NewReader(nil), &output)
	if err := codec.Write(rpc.Response{
		Version: rpc.ProtocolVersion, Type: "response", ID: "negotiate",
		Result: map[string]any{"capabilities": capabilities},
	}); err != nil {
		t.Fatal(err)
	}
	if err := codec.Write(rpc.Response{
		Version: rpc.ProtocolVersion, Type: "response", ID: "inventory", Result: result,
	}); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func TestClientValidatesCapabilityAndExpectedHostID(t *testing.T) {
	inventory := fixtureInventory("owner-a", time.Now())
	transport := &responseTransport{payload: framedResponses(t, []string{Capability}, inventory)}
	result, err := (Client{Transport: transport}).Fetch(context.Background(), "owner-a")
	if err != nil || result.HostID != "owner-a" || transport.calls != 1 {
		t.Fatalf("valid fetch failed: result=%#v err=%v calls=%d", result, err, transport.calls)
	}
	if _, err := (Client{Transport: transport}).Fetch(context.Background(), "owner-b"); err == nil || !strings.Contains(err.Error(), "HostID mismatch") {
		t.Fatalf("HostID mismatch was accepted: %v", err)
	}
}

func TestClientRequiresVerifiedConnectionTrustForRenameCandidate(t *testing.T) {
	inventory := fixtureInventory("owner-b", time.Now())
	transport := &responseTransport{payload: framedResponses(t, []string{Capability}, inventory)}
	trust := testSSHHostTrust(t, "owner.example")
	connection := Connection{
		HostID: "owner-a", Destination: "dev@owner.example", Trust: &trust,
	}
	if _, err := (Client{Transport: transport}).FetchForConnection(context.Background(), connection); err == nil || !strings.Contains(err.Error(), "verified SSH host trust") {
		t.Fatalf("unverified transport produced a rename candidate: %v", err)
	}
	result, err := (Client{
		Transport: transport, verifiedFingerprint: trust.Fingerprint,
	}).FetchForConnection(context.Background(), connection)
	if err != nil {
		t.Fatal(err)
	}
	if result.Inventory.HostID != "owner-b" || result.Rename == nil ||
		result.Rename.ExpectedHostID != "owner-a" || result.Rename.ObservedHostID != "owner-b" ||
		result.Rename.Destination != "dev@owner.example" ||
		result.Rename.TrustFingerprint != trust.Fingerprint {
		t.Fatalf("unexpected trusted fetch result: %#v", result)
	}
}

func TestRefreshConnectionAdoptsTrustedOwnerRename(t *testing.T) {
	root := testkit.TempDir(t)
	store := Connections{Root: root}
	trust := testSSHHostTrust(t, "owner.example")
	connection := Connection{HostID: "owner-a", Destination: "dev@owner.example", Trust: &trust}
	if err := store.Write(connection); err != nil {
		t.Fatal(err)
	}
	inventory := fixtureInventory("owner-b", time.Now())
	transport := &responseTransport{payload: framedResponses(t, []string{Capability}, inventory)}
	result, err := RefreshConnectionWithAliases(
		context.Background(), Client{
			Transport: transport, verifiedFingerprint: trust.Fingerprint,
		}, store, connection, time.Unix(789, 0).UTC(), nil, nil)
	if err != nil || result.HostID != "owner-b" {
		t.Fatalf("refresh = %#v err=%v", result, err)
	}
	records, err := store.List()
	if err != nil || len(records) != 1 || records[0].HostID != "owner-b" {
		t.Fatalf("refresh did not adopt rename: %#v err=%v", records, err)
	}
}

func TestClientRejectsMissingCapabilityAndMalformedInventory(t *testing.T) {
	inventory := fixtureInventory("owner-a", time.Now())
	missing := &responseTransport{payload: framedResponses(t, []string{"yard-status"}, inventory)}
	if _, err := (Client{Transport: missing}).Fetch(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "update Subyard") {
		t.Fatalf("missing capability was accepted: %v", err)
	}
	malformed := map[string]any{}
	encoded, err := json.Marshal(inventory)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &malformed); err != nil {
		t.Fatal(err)
	}
	malformed["hostId"] = "../escape"
	bad := &responseTransport{payload: framedResponses(t, []string{Capability}, malformed)}
	if _, err := (Client{Transport: bad}).Fetch(context.Background(), ""); err == nil {
		t.Fatal("malformed owner inventory was accepted")
	}
}

func TestClientRejectsTimeoutAndOversizedResponse(t *testing.T) {
	if _, err := (Client{Transport: errorTransport{err: context.DeadlineExceeded}}).
		Fetch(context.Background(), "owner-a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("transport timeout was not preserved: %v", err)
	}
	header := make([]byte, 4)
	binary.BigEndian.PutUint32(header, rpc.MaxFrameSize+1)
	if _, err := (Client{Transport: &responseTransport{payload: header}}).
		Fetch(context.Background(), "owner-a"); err == nil ||
		!strings.Contains(err.Error(), "outside the allowed range") {
		t.Fatalf("oversized RPC response was accepted: %v", err)
	}
}

// statusTransport models negotiated old/new owners without opening the response schema.
type statusTransport struct {
	t                *testing.T
	capabilities     []string
	failure          error
	applicationError bool
	methods          []string
}

func (transport *statusTransport) Call(_ context.Context, _ string, payload []byte) ([]byte, error) {
	codec := rpc.NewCodec(bytes.NewReader(payload), nil)
	if _, err := codec.ReadRequest(); err != nil {
		transport.t.Fatal(err)
	}
	call, err := codec.ReadRequest()
	if err != nil {
		transport.t.Fatal(err)
	}
	transport.methods = append(transport.methods, call.Method)
	if transport.failure != nil {
		return nil, transport.failure
	}
	var output bytes.Buffer
	writer := rpc.NewCodec(nil, &output)
	if err := writer.Write(rpc.Response{Version: rpc.ProtocolVersion, Type: "response", ID: "negotiate", Result: map[string]any{"capabilities": transport.capabilities}}); err != nil {
		transport.t.Fatal(err)
	}
	response := rpc.Response{Version: rpc.ProtocolVersion, Type: "response", ID: "status", Result: domain.YardStatus{State: "RUNNING"}}
	if transport.applicationError {
		response.Result = nil
		response.Error = &rpc.Error{Code: "status_failed", Message: "synthetic owner failure"}
	}
	if err := writer.Write(response); err != nil {
		transport.t.Fatal(err)
	}
	return output.Bytes(), nil
}
func TestYardStatusCapabilitySkew(t *testing.T) {
	for _, test := range []struct {
		name             string
		capabilities     []string
		failure          error
		applicationError bool
		methods          string
		wantError        bool
	}{
		{"new owner", []string{"yard-status", ProfileDashboardStatusCapability}, nil, false, "yard.status.profile-dashboards", false},
		{"old owner", []string{"yard-status"}, nil, false, "yard.status.profile-dashboards,yard.status", false},
		{"unsupported owner", nil, nil, false, "yard.status.profile-dashboards,yard.status", true},
		{"transport failure", nil, errors.New("synthetic transport failure"), false, "yard.status.profile-dashboards", true},
		{"application failure", []string{ProfileDashboardStatusCapability}, nil, true, "yard.status.profile-dashboards", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := &statusTransport{t: t, capabilities: test.capabilities, failure: test.failure, applicationError: test.applicationError}
			status, err := (Client{Transport: transport}).YardStatus(context.Background())
			if (err != nil) != test.wantError || strings.Join(transport.methods, ",") != test.methods {
				t.Fatalf("status=%+v err=%v methods=%v", status, err, transport.methods)
			}
			if !test.wantError && status.State != "RUNNING" {
				t.Fatal("status response was lost")
			}
		})
	}
}

func TestReleaseReadinessCapabilitySkew(t *testing.T) {
	for _, test := range []struct {
		name         string
		capabilities []string
		payload      json.RawMessage
		wantStatus   string
		wantError    bool
	}{
		{"new ready owner", []string{ReleaseReadinessCapability}, json.RawMessage(`{"status":"ready"}`), "ready", false},
		{"ready owner with warnings", []string{ReleaseReadinessCapability}, json.RawMessage(`{"status":"ready","warnings":["yard sample needs maintenance"]}`), "ready", false},
		{"new recovering owner", []string{ReleaseReadinessCapability}, json.RawMessage(`{"status":"recovering","next":"yard update"}`), "recovering", false},
		{"old owner", []string{Capability}, json.RawMessage(`{"status":"ready"}`), "", false},
		{"invalid response", []string{ReleaseReadinessCapability}, json.RawMessage(`[]`), "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			codec := rpc.NewCodec(nil, &output)
			if err := codec.Write(rpc.Response{Version: rpc.ProtocolVersion, Type: "response", ID: "negotiate",
				Result: map[string]any{"capabilities": test.capabilities}}); err != nil {
				t.Fatal(err)
			}
			if err := codec.Write(rpc.Response{Version: rpc.ProtocolVersion, Type: "response", ID: "release-readiness", Result: test.payload}); err != nil {
				t.Fatal(err)
			}
			readiness, err := (Client{Transport: &responseTransport{payload: output.Bytes()}}).ReleaseReadiness(context.Background())
			if (err != nil) != test.wantError {
				t.Fatalf("readiness=%+v err=%v", readiness, err)
			}
			if test.name == "ready owner with warnings" && (readiness == nil || len(readiness.Warnings) != 1 || readiness.Warnings[0] != "yard sample needs maintenance") {
				t.Fatalf("owner readiness lost warnings: %+v", readiness)
			}
			if test.wantStatus == "" {
				if readiness != nil {
					t.Fatalf("unverified owner returned readiness: %+v", readiness)
				}
			} else if readiness == nil || readiness.Status != test.wantStatus {
				t.Fatalf("readiness=%+v want status=%s", readiness, test.wantStatus)
			}
		})
	}
}

type sessionTransport struct {
	capabilities []string
	dispatched   int
}

func (transport *sessionTransport) Call(ctx context.Context, _ string, request []byte) ([]byte, error) {
	var output bytes.Buffer
	err := (rpc.Session{Capabilities: transport.capabilities, DrainOnEOF: true, Handler: rpc.HandlerFunc(func(_ context.Context, call rpc.Call, _ rpc.Emit) (any, error) {
		transport.dispatched++
		return domain.YardStatus{State: "RUNNING"}, nil
	})}).Serve(ctx, bytes.NewReader(request), &output)
	return output.Bytes(), err
}

func TestPipelinedNegotiationUsesServerCapabilityGate(t *testing.T) {
	for _, supported := range []bool{false, true} {
		transport := &sessionTransport{}
		if supported {
			transport.capabilities = []string{rpc.CapabilityYardStatus}
		}
		client := Client{Transport: transport}
		result, err := client.call(context.Background(), "status", rpc.MethodYardStatus, rpc.CapabilityYardStatus)
		if supported {
			if err != nil || transport.dispatched != 1 || !bytes.Contains(result, []byte("RUNNING")) {
				t.Fatalf("pipelined call: result=%s err=%v dispatch=%d", result, err, transport.dispatched)
			}
		} else if !errors.Is(err, errCapabilityUnsupported) || transport.dispatched != 0 {
			t.Fatalf("unsupported pipelined call: err=%v dispatch=%d", err, transport.dispatched)
		}
	}
}

func TestClientKeepsYardIDsAndReadinessOnlyFromAnOwnerThatDeclaresThem(t *testing.T) {
	inventory := fixtureInventory("owner-a", time.Now())
	inventory.Yards[0].ID = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	observed := time.Now().UTC()
	inventory.Yards[0].Readiness = &domain.OwnerYardReadiness{Freshness: domain.ReadinessCurrent, ObservedAt: &observed,
		Findings: 2, Digest: strings.Repeat("ab", 32)}
	for _, test := range []struct {
		capabilities []string
		id           string
		readiness    bool
	}{
		{[]string{Capability}, "", false},
		{[]string{Capability, rpc.CapabilityYardIdentityV1}, inventory.Yards[0].ID, false},
		{[]string{Capability, rpc.CapabilityYardReadinessV1}, "", true},
	} {
		transport := &responseTransport{payload: framedResponses(t, test.capabilities, inventory)}
		result, err := (Client{Transport: transport}).Fetch(context.Background(), "owner-a")
		if err != nil || result.Yards[0].ID != test.id || (result.Yards[0].Readiness != nil) != test.readiness {
			t.Fatalf("capabilities %v: yard %+v, want ID %q readiness %v: %v", test.capabilities, result.Yards[0], test.id, test.readiness, err)
		}
	}
	// A malformed member is dropped; the inventory stays.
	inventory.Yards[0].Readiness.Digest = "short"
	transport := &responseTransport{payload: framedResponses(t, []string{Capability, rpc.CapabilityYardReadinessV1}, inventory)}
	if result, err := (Client{Transport: transport}).Fetch(context.Background(), "owner-a"); err != nil || result.Yards[0].Readiness != nil {
		t.Fatalf("malformed readiness: %+v %v", result.Yards, err)
	}
	// Recovery journals keep no readiness; the snapshot itself keeps it.
	if journaled := (Snapshot{Inventory: inventory}).journaled(); journaled.Inventory.Yards[0].Readiness != nil || inventory.Yards[0].Readiness == nil {
		t.Fatal("a journaled snapshot kept readiness, or clearing it changed the source")
	}
}
