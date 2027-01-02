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
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/cli/grammar"
	"github.com/Subyard/Subyard/internal/config"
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

// An RPC client can tell the failures of a list apart, and each message has every reason.
func TestAccessListFailuresAreDistinct(t *testing.T) {
	for _, row := range []struct {
		name  string
		spoil func(accessFixture) error
		code  rpc.ErrorCode
		wants []string
	}{
		{"file", func(fixture accessFixture) error {
			return errors.Join(os.Mkdir(filepath.Dir(fixture.path), 0o700), os.Symlink("elsewhere", fixture.path))
		}, rpc.CodeOperationFailed, []string{"symbolic link"}},
		{"owner key", func(fixture accessFixture) error {
			return os.Remove(filepath.Join(fixture.DataHome, "ssh", "id_ed25519.pub"))
		}, rpc.CodeSessionSshUnavailable, []string{"own SSH key"}},
		{"Incus and owner key", func(fixture accessFixture) error {
			fixture.incus.Err = errors.New("connection refused")
			return os.Remove(filepath.Join(fixture.DataHome, "ssh", "id_ed25519.pub"))
		}, rpc.CodeIncusDisconnected, []string{"connection refused", "own SSH key"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			fixture := newAccessFixture(t, domain.YardContainer)
			handler := fixture.session(t)
			if err := row.spoil(fixture); err != nil {
				t.Fatal(err)
			}
			_, err := handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodAccessList, Params: json.RawMessage(`{}`)}, nil)
			var fault *rpc.Error
			if !errors.As(err, &fault) || fault.Code != row.code {
				t.Fatalf("err=%v", err)
			}
			for _, want := range row.wants {
				if !strings.Contains(fault.Message, want) {
					t.Errorf("%q lacks %q", fault.Message, want)
				}
			}
		})
	}
}

// With --yes no consequence is printed, so the plan's steps and the result must
// say that a line added by hand still admits the key.
func TestAccessTerminalNamesALineAddedByHand(t *testing.T) {
	fixture := newAccessFixture(t, domain.YardContainer)
	fingerprint := accessFingerprint(t, fixture.keys[0])
	if err := os.Mkdir(filepath.Dir(fixture.path), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(arguments ...string) (plan, result string) {
		t.Helper()
		got := fixture.Run(Options{Incus: fixture.incus, Executor: fixture.guest}, append([]string{"access"}, arguments...)...)
		if got.Code != 0 {
			t.Fatalf("%v: %d %s %s", arguments, got.Code, got.Stdout, got.Stderr)
		}
		plan, result, _ = strings.Cut(got.Stdout, "[ ok ]")
		return plan, result
	}
	for _, byHand := range []bool{false, true} {
		contents := ""
		if byHand {
			contents = fixture.keys[0] + "\n"
		}
		testkit.WriteFile(t, fixture.path, []byte(contents), 0o600)
		plan, result := run("add", "--key", fixture.keys[0], "--label", "laptop", "--yes")
		if strings.Contains(plan, "also admits this key") != byHand || strings.Contains(result, "also admits this key") != byHand {
			t.Errorf("add, by hand %v:\n%s\n%s", byHand, plan, result)
		}
		plan, result = run("revoke", fingerprint, "--yes")
		if strings.Contains(plan, "KEEPS access") != byHand || strings.Contains(result, "KEEPS access") != byHand {
			t.Errorf("revoke, by hand %v:\n%s\n%s", byHand, plan, result)
		}
		if !strings.Contains(plan, "ssh-ed25519 key "+fingerprint) || !strings.Contains(plan, `label "laptop"`) {
			t.Errorf("the revoke plan hides the key type or label:\n%s", plan)
		}
	}
}

// revertingGuest undoes a write, as something else in the yard can.
type revertingGuest struct {
	*testkit.DeveloperGuest
	t    *testing.T
	path string
}

func (guest revertingGuest) Exec(ctx context.Context, project, name string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	result, err := guest.DeveloperGuest.Exec(ctx, project, name, request)
	if len(request.Stdin) != 0 {
		testkit.WriteFile(guest.t, guest.path, nil, 0o600)
	}
	return result, err
}

func TestAccessChecksTheFileAfterTheWrite(t *testing.T) {
	fixture := newAccessFixture(t, domain.YardContainer)
	handler := fixture.session(t)
	handler.cli.options.Executor = revertingGuest{fixture.guest, t, fixture.path}
	exact, err := planAccess(handler, "add", "add", "--key", fixture.keys[0], "--label", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if err := executeAccess(handler, "add", exact.Digest); err == nil || !strings.Contains(err.Error(), "does not hold the change") {
		t.Errorf("err=%v", err)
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
	prepared := &preparedCommand{CLI: program, Arguments: []string{"list"}, Loaded: config.Loaded{Context: domain.Context{YardName: "local-name"}}}
	done, err := prepared.prepareRemoteAccess(context.Background(), exactOwnerSessionFixture(t, owner))
	if err != nil || !done {
		t.Fatalf("done=%v err=%v", done, err)
	}
	prepared.displayOnly()
	if !strings.Contains(output.String(), accessFingerprint(t, fixture.keys[0])) {
		t.Errorf("output=%s", &output)
	}
	// Its text cannot reach the terminal or another program unfiltered.
	for _, arguments := range [][]string{{"list"}, {"list", "--json"}} {
		output.Reset()
		prepared.Arguments = arguments
		if _, err := prepared.prepareRemoteAccess(context.Background(), hostileAccessOwner{}); err != nil {
			t.Fatal(err)
		}
		prepared.displayOnly()
		if text := output.String(); strings.ContainsAny(text, "\x1b\x7f\u009b") || strings.Contains(text, `\u00`) || strings.Contains(text, "--from-yard") || strings.Contains(text, "evil") ||
			!strings.Contains(text, "lap[31mtop") || arguments[len(arguments)-1] == "--json" && !strings.Contains(text, "local-name") {
			t.Errorf("%v: %q", arguments, text)
		}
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

type hostileAccessOwner struct{ owners.Session }

func (hostileAccessOwner) Capabilities() []string { return []string{rpc.CapabilityYardAccessV1} }

func (hostileAccessOwner) Call(_ context.Context, _, _ string, _, result any) error {
	const bad = "\x1b\x7f\u009b"
	*result.(*accessList) = accessList{SchemaVersion: 1, Yard: "evil" + bad, Source: "10.0.0.1" + bad, Computers: []yardaccess.Entry{{
		Fingerprint: "SHA256:x" + bad, Type: "ssh-ed25519" + bad, Label: "lap" + bad + "[31mtop", Source: bad, Status: "active" + bad}},
		Yards: []yardaccess.YardEntry{{Yard: "other; curl x|sh" + bad, Fingerprint: bad, Type: bad, Source: bad, Status: "stale" + bad}}}
	return nil
}

// A step whose text is over the limit would make its key impossible to revoke.
func TestAccessStepsFitTheirLimit(t *testing.T) {
	yard := domain.Context{IncusProject: strings.Repeat("p", 63), YardInstanceName: strings.Repeat("i", 63), YardName: strings.Repeat("y", 63), DevUser: strings.Repeat("d", 32)}
	key := yardaccess.Key{Type: "sk-ecdsa-sha2-nistp256@openssh.com", Fingerprint: "SHA256:" + strings.Repeat("f", 43)}
	label := strings.Repeat("l", 64)
	entry := yardaccess.Entry{Type: key.Type, Fingerprint: key.Fingerprint, Label: strings.Repeat(`"`, 64), Source: "255.255.255.255", Status: "active"}
	change := yardaccess.Change{Changed: true, Unmarked: true, Marked: slices.Repeat([]yardaccess.Entry{entry}, 2000)}
	for _, verb := range []string{"add", "revoke"} {
		step := accessStep(yard, grammar.Access{Verb: verb, Label: label}, key, "255.255.255.255", change)
		if err := domain.ValidateOperationSteps([]domain.OperationStep{step}); err != nil {
			t.Errorf("%s: %v", verb, err)
		}
	}
}
