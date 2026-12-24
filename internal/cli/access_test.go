package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/adapters/transport"
	appoperation "github.com/Subyard/Subyard/internal/application/operation"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardaccess"
)

type accessFixture struct {
	*cliFixture
	guest *testkit.DeveloperGuest
	incus *testkit.Incus
	path  string
	// keys are bare public keys; owner is this host's own.
	keys  []string
	owner string
}

func newAccessFixture(t *testing.T, kind domain.YardKind) accessFixture {
	t.Helper()
	fixture := accessFixture{cliFixture: newFixture(t, withCheckoutConfig()), guest: testkit.NewDeveloperGuest(t)}
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards/default/config.env"), "YARD_KIND="+string(kind)+"\n", 0o600)
	fixture.incus = &testkit.Incus{Reconcile: ports.ReconcileState{
		InstanceFound: true, HostBridgeConfig: map[string]string{"ipv4.address": "10.20.30.1/24"},
		Instance: ports.InstanceInfo{Name: "yard", Project: "subyard", Type: kind, Status: "Running"},
	}}
	fixture.path = filepath.Join(fixture.guest.Home, ".ssh", "authorized_keys")
	directory := filepath.Join(fixture.DataHome, "ssh")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	generate := func(path string) string {
		if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, output)
		}
		public, err := os.ReadFile(path + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(public))
	}
	fixture.owner = generate(filepath.Join(directory, "id_ed25519"))
	keys := testkit.TempDir(t)
	for _, name := range []string{"a", "b"} {
		fixture.keys = append(fixture.keys, generate(filepath.Join(keys, name)))
	}
	return fixture
}

func (fixture accessFixture) session(t *testing.T) *rpcHandler {
	t.Helper()
	program := fixture.New(Options{Incus: fixture.incus, Executor: fixture.guest})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	handler := &rpcHandler{cli: program, loaded: loaded}
	t.Cleanup(handler.closePlans)
	return handler
}

func planAccess(handler *rpcHandler, operation string, arguments ...string) (appoperation.ExactPlan, error) {
	params, _ := json.Marshal(map[string]any{"command": "access", "arguments": arguments, "exact": true, "stepSchema": 1})
	value, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: operation, Params: params}, nil)
	if err != nil {
		return appoperation.ExactPlan{}, err
	}
	return value.(appoperation.ExactPlan), nil
}

func executeAccess(handler *rpcHandler, operation, digest string) error {
	params, _ := json.Marshal(map[string]any{"confirmed": true, "digest": digest})
	_, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationExecute, OperationID: operation, Params: params},
		func(string, any) (uint64, error) { return 1, nil })
	return err
}

func accessFingerprint(t *testing.T, public string) string {
	t.Helper()
	key, err := yardaccess.ParseKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return key.Fingerprint
}

// A client plans, sees what it confirms, lists and takes access back, on both yard kinds.
func TestAccessOverRPC(t *testing.T) {
	for kind, source := range map[domain.YardKind]string{domain.YardContainer: "127.0.0.1,::1", domain.YardVM: "10.20.30.1"} {
		t.Run(string(kind), func(t *testing.T) {
			fixture := newAccessFixture(t, kind)
			if err := os.Mkdir(filepath.Dir(fixture.path), 0o700); err != nil {
				t.Fatal(err)
			}
			foreign := fixture.owner + "\n" + fixture.keys[1] + "\n"
			testkit.WriteFile(t, fixture.path, []byte(foreign), 0o600)
			handler, fingerprint := fixture.session(t), accessFingerprint(t, fixture.keys[0])

			exact, err := planAccess(handler, "add", "add", "--key", fixture.keys[0], "--label", "laptop")
			if err != nil {
				t.Fatal(err)
			}
			shown := strings.Join(exact.Plan.Consequences, "\n") + exact.Plan.Steps[0].Desired
			for _, fact := range []string{"ssh-ed25519", fingerprint, `"laptop"`, "source " + source, "agent forwarding"} {
				if strings.Count(shown, fact) < 2 {
					t.Errorf("the plan does not show %q: %s", fact, shown)
				}
			}
			if exact.Plan.Confirmation == domain.ConfirmationNever {
				t.Error("access is given without confirmation")
			}
			digests := []string{exact.Digest}
			for index, arguments := range [][]string{{fixture.keys[0], "laptop2"}, {fixture.keys[1], "laptop"}} {
				other, err := planAccess(handler, "other"+arguments[1]+string(rune('a'+index)), "add", "--key", arguments[0], "--label", arguments[1])
				if err != nil || slices.Contains(digests, other.Digest) {
					t.Errorf("%v: digest does not bind the arguments: %v", arguments, err)
				}
				digests = append(digests, other.Digest)
			}
			if err := executeAccess(handler, "add", digests[1]); err == nil {
				t.Fatal("the digest of another plan was accepted")
			}
			if contents, _ := os.ReadFile(fixture.path); string(contents) != foreign {
				t.Fatalf("a refused execution wrote %q", contents)
			}
			if exact, err = planAccess(handler, "again", "add", "--key", fixture.keys[0], "--label", "laptop"); err != nil {
				t.Fatal(err)
			}
			if err := executeAccess(handler, "again", exact.Digest); err != nil {
				t.Fatal(err)
			}
			bare := strings.Join(strings.Fields(fixture.keys[0])[:2], " ")
			line := `from="` + source + `",no-agent-forwarding ` + bare + " subyard-access:laptop\n"
			if contents, _ := os.ReadFile(fixture.path); string(contents) != foreign+line {
				t.Fatalf("contents=%q", contents)
			}
			value, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodAccessList, Params: json.RawMessage(`{}`)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			list := value.(accessList)
			want := yardaccess.Entry{Fingerprint: fingerprint, Type: "ssh-ed25519", Label: "laptop", Source: source, Status: "active"}
			if list.Source != source || list.OtherKeys != 1 || !slices.Equal(list.Computers, []yardaccess.Entry{want}) {
				t.Fatalf("list=%+v", list)
			}
			repeated, err := planAccess(handler, "repeat", "add", "--key", fixture.keys[0], "--label", "laptop")
			if err != nil || repeated.Plan.Assessment.Changed || repeated.Plan.Steps[0].Decision != domain.StepSkip {
				t.Fatalf("repeat=%+v %v", repeated.Plan, err)
			}
			revoke, err := planAccess(handler, "revoke", "revoke", fingerprint)
			if err != nil || !strings.Contains(strings.Join(revoke.Plan.Consequences, "\n"), "already open stay") {
				t.Fatalf("revoke=%+v %v", revoke.Plan, err)
			}
			if err := executeAccess(handler, "revoke", revoke.Digest); err != nil {
				t.Fatal(err)
			}
			if contents, _ := os.ReadFile(fixture.path); string(contents) != foreign {
				t.Fatalf("contents=%q", contents)
			}
			// A line added by hand for the same key keeps the computer in: the plan must say so.
			testkit.WriteFile(t, fixture.path, []byte(foreign+line+fixture.keys[0]+"\n"), 0o600)
			revoke, err = planAccess(handler, "kept", "revoke", fingerprint)
			if err != nil || !strings.Contains(strings.Join(revoke.Plan.Consequences, "\n"), "KEEPS access") {
				t.Fatalf("revoke=%+v %v", revoke.Plan, err)
			}
		})
	}
}

func TestAccessRefusals(t *testing.T) {
	fixture := newAccessFixture(t, domain.YardVM)
	if err := os.Mkdir(filepath.Dir(fixture.path), 0o700); err != nil {
		t.Fatal(err)
	}
	contents := []byte(fixture.owner + "\n" + fixture.keys[1] + " by hand\n")
	testkit.WriteFile(t, fixture.path, contents, 0o600)
	handler := fixture.session(t)
	refuse := func(name string, arguments []string, wants ...string) {
		t.Helper()
		_, err := planAccess(handler, name, arguments...)
		if err == nil {
			t.Errorf("%s was planned", name)
			return
		}
		for _, want := range wants {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v lacks %q", name, err, want)
			}
		}
	}
	add := func(key, label string) []string { return []string{"add", "--key", key, "--label", label} }
	refuse("owner-add", add(fixture.owner, "x"), "this host itself uses")
	refuse("owner-revoke", []string{"revoke", accessFingerprint(t, fixture.owner)}, "this host itself uses")
	refuse("by-hand", []string{"revoke", accessFingerprint(t, fixture.keys[1])}, "no computer with this fingerprint")
	refuse("unknown", []string{"revoke", accessFingerprint(t, fixture.keys[0])}, "no computer with this fingerprint")
	refuse("list", []string{"list"}, "read-only")

	// Every independent reason arrives at once.
	fixture.incus.Reconcile.Instance.Status = "Stopped"
	fixture.incus.Reconcile.HostBridgeConfig = nil
	refuse("everything", add(`command="id" `+fixture.keys[0], "two words"), "bare OpenSSH public key", "the label must", "no IPv4 address", "not running")
	refuse("fingerprint", []string{"revoke", "SHA256:short"}, "give one fingerprint", "not running")
	_, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodAccessList, Params: json.RawMessage(`{}`)}, nil)
	var fault *rpc.Error
	if !errors.As(err, &fault) || fault.Code != rpc.CodeSessionYardUnavailable {
		t.Errorf("list of a stopped yard: %v", err)
	}
	if after, _ := os.ReadFile(fixture.path); !bytes.Equal(after, contents) {
		t.Errorf("a refusal changed the file: %q", after)
	}
}

// What was confirmed is what is written: a change of the source address or of
// this key's lines after the plan needs a new plan.
func TestAccessPlanGoesStale(t *testing.T) {
	fixture := newAccessFixture(t, domain.YardVM)
	handler := fixture.session(t)
	exact, err := planAccess(handler, "add", "add", "--key", fixture.keys[0], "--label", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	fixture.incus.Reconcile.HostBridgeConfig = map[string]string{"ipv4.address": "10.99.0.1/24"}
	var fault *rpc.Error
	if err := executeAccess(handler, "add", exact.Digest); !errors.As(err, &fault) || fault.Code != rpc.CodePlanStale {
		t.Errorf("err=%v", err)
	}
	if _, err := os.Stat(fixture.path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a stale plan wrote the file: %v", err)
	}
}

func TestNestedYardAdmitsOnlyItsOwner(t *testing.T) {
	fixture := newAccessFixture(t, domain.YardContainer)
	handler := fixture.session(t)
	handler.loaded.Context.NestedE2EVMs = true
	if _, err := planAccess(handler, "add", "add", "--key", fixture.keys[0], "--label", "laptop"); err == nil || !strings.Contains(err.Error(), "only its owner's key") {
		t.Errorf("err=%v", err)
	}
}

func TestAccessListOfARemoteOwner(t *testing.T) {
	fixture := newAccessFixture(t, domain.YardContainer)
	owner := fixture.session(t)
	exact, err := planAccess(owner, "add", "add", "--key", fixture.keys[0], "--label", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if err := executeAccess(owner, "add", exact.Digest); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	program := fixture.New(Options{Stdout: &output})
	prepared := &preparedCommand{CLI: program, Arguments: []string{"list"}}
	done, err := prepared.prepareRemoteAccess(context.Background(), exactOwnerSessionFixture(t, owner))
	if err != nil || !done {
		t.Fatalf("done=%v err=%v", done, err)
	}
	prepared.displayOnly()
	if !strings.Contains(output.String(), accessFingerprint(t, fixture.keys[0])) {
		t.Errorf("output=%s", &output)
	}
	// An owner of an older release is refused before it gets a command it does not know.
	old := transport.NewOwnerSession(rpc.NewCodec(strings.NewReader(""), &bytes.Buffer{}), func() error { return nil })
	for _, arguments := range [][]string{{"list"}, {"revoke", accessFingerprint(t, fixture.keys[0])}} {
		prepared.Arguments = arguments
		if _, err := prepared.prepareRemoteAccess(context.Background(), old); err == nil || !strings.Contains(err.Error(), "update Subyard there") {
			t.Errorf("%v: %v", arguments, err)
		}
	}
}
