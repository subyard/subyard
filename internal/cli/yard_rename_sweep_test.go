package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/credentialruntime"
	"github.com/Subyard/Subyard/internal/application/profiles"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resourceendpoint"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/testkit/interrupt"
	"github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
	"github.com/Subyard/Subyard/internal/yardrename"
)

const renameCredentialID = "cred-0123456789abcdef0123456789abcdef"

// renameServices is a profile service runtime that records the yard each
// profile service runs under; "" is removed.
type renameServices struct {
	yard     string
	services map[string]string
}

func (runtime renameServices) ProfileServiceConverged(context.Context, string) (bool, error) {
	return true, nil
}

func (runtime renameServices) ApplyProfileService(_ context.Context, name string, artifacts []ports.TeardownArtifact) error {
	if artifacts != nil {
		if runtime.services[name] == runtime.yard {
			runtime.services[name] = ""
		}
		return nil
	}
	runtime.services[name] = runtime.yard
	return nil
}

// renameSweep is a stopped isolated yard with every store and owner a
// rename moves: its network policy and ACL label, saved resource endpoints,
// an exclusive credential, a profile owner service, an SSH client snippet and
// its Include, and Incus markers.
type renameSweep struct {
	fixture   *cliFixture
	incus     *renameIncus
	network   *yardnetworktest.Host
	services  map[string]string
	keysRoot  string
	sops      string
	git       string
	sshKeygen string
	id        string
	options   Options
}

func newRenameSweep(t *testing.T) *renameSweep {
	t.Helper()
	fixture, incus, _ := yardRenameFixture(t)
	// A fixed ID keeps every sweep run comparable.
	const id = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b"
	_, snapshot, err := config.ReadYardIdentity(fixture.ConfigHome, "vpn")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.WriteYardIdentity(fixture.ConfigHome, "vpn", id, snapshot); err != nil {
		t.Fatal(err)
	}
	incus.Instances["subyard-vpn/yard-vpn"].Config[domain.YardIDKey] = id
	info := incus.Instances["subyard-vpn/yard-vpn"]
	info.Status = "Stopped"
	incus.Instances["subyard-vpn/yard-vpn"] = info
	network, _ := renameNetworkHost(t, "vpn", "Stopped")
	s := &renameSweep{fixture: fixture, incus: incus, network: network, services: map[string]string{"github": "vpn"},
		keysRoot: filepath.Join(fixture.ConfigHome, "keys"), id: id}

	fixture.Write(filepath.Join(fixture.DataHome, "github-broker", "vpn.json"), "{}\n")
	fixture.Write(filepath.Join(fixture.DataHome, "space-vpn.cache"), "1\n")
	endpoints := filepath.Join(fixture.DataHome, "resource-endpoints")
	if err := os.MkdirAll(endpoints, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(endpoints, "state.json"),
		[]byte(`{"schema":1,"allocations":[{"yard":"vpn","resource":"sample-runtime.sample-runtime","host":"owner.example.ts.net","port":6768}]}`+"\n"), 0o600)
	operator := fixture.Home
	for _, directory := range []string{filepath.Join(operator, ".ssh"), filepath.Join(s.keysRoot, "shared", "records", renameCredentialID)} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	testkit.WriteFile(t, filepath.Join(operator, ".ssh", "subyard-vpn.config"), []byte("Host yard-vpn\n    Port 2224\n"), 0o600)
	testkit.WriteFile(t, filepath.Join(operator, ".ssh", "config"), []byte("Include subyard-vpn.config\nHost other\n"), 0o600)

	installCLICredentialStore(t, s.keysRoot)
	s.writeCredential(t)
	tools := filepath.Join(testkit.TempDir(t), "sops")
	testkit.WriteFile(t, tools, []byte(`#!/usr/bin/env python3
import base64,json,sys
args=sys.argv[1:]
with open(args[-1]) as f: doc=json.load(f)
if args[0]=='encrypt':
    doc['payload']='ENC['+base64.b64encode(doc['payload'].encode()).decode()+']'
    doc['sops']={'age':[{'recipient':r,'enc':'fixture'} for r in args[args.index('--age')+1].split(',')],'mac':'fixture'}
else:
    doc['payload']=base64.b64decode(doc['payload'][4:-1]).decode()
    del doc['sops']
print(json.dumps(doc))
`), 0o700)
	s.sops = tools
	s.git = testkit.CredentialLedgerGit(t, filepath.Join(filepath.Dir(tools), "git-bin"))
	// Signing writes a fixed signature that verification accepts.
	s.sshKeygen = filepath.Join(filepath.Dir(tools), "ssh-keygen")
	testkit.WriteFile(t, s.sshKeygen, []byte("#!/bin/sh\n[ \"$2\" = sign ] || exit 0\nfor last; do :; done\nprintf 'fixture\\n' > \"$last.sig\"\n"), 0o700)
	s.options = Options{Incus: incus, Executor: incus, NetworkPolicy: &yardnetwork.Service{Host: network, Lock: testNetworkPolicyLock{}},
		Environment: append(slices.Clone(fixture.Environment), "SUBYARD_SOPS_BIN="+tools, "SUBYARD_GIT_BIN="+s.git, "SUBYARD_SSH_KEYGEN_BIN="+s.sshKeygen, "SUBYARD_AGE_KEYGEN_BIN=/bin/true"),
		ProfileRuntime: func(loaded config.Loaded) profiles.Runtime {
			return renameServices{yard: loaded.Context.YardName, services: s.services}
		}}
	return s
}

// writeCredential writes this host's exclusive credential assigned to the
// yard by name.
func (s *renameSweep) writeCredential(t *testing.T) {
	t.Helper()
	metadata := domain.CredentialMetadata{SchemaVersion: 1, CredentialID: renameCredentialID, RevisionID: "actor-a-000000000001-aaaaaaaa",
		Label: "fixture", Kind: "token", Zone: "qa", Scope: "staging", Consumer: "none", State: "active",
		RecipientActors: []string{"actor-a"}, Syncable: true, ActorID: "actor-a", ActorCounter: 1, Timestamp: time.Unix(100, 0).UTC(),
		Exclusive: true, AuthorityHost: "actor-a", AssignedYard: "actor-a/vpn", AssignmentEpoch: 1}
	envelope := struct {
		domain.CredentialMetadata
		Payload string          `json:"payload"`
		SOPS    json.RawMessage `json:"sops,omitempty"`
	}{metadata, "ENC[" + base64.StdEncoding.EncodeToString([]byte(base64.StdEncoding.EncodeToString([]byte("TOKEN=fixture\n")))) + "]", json.RawMessage(`{"age":[{"recipient":"age1fixture"}]}`)}
	payload, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(s.keysRoot, "shared", "records", metadata.CredentialID, metadata.RevisionID+".json")
	testkit.WriteFile(t, record, payload, 0o600)
	testkit.WriteFile(t, record+".sig", []byte("fixture\n"), 0o600)
	if err := os.MkdirAll(filepath.Join(s.keysRoot, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(s.keysRoot, "state", "counter"), []byte("1\n"), 0o600)
}

func (s *renameSweep) run(t *testing.T, cut func(string) error) interrupt.Outcome {
	t.Helper()
	options := s.options
	options.yardRenameInterrupt = cut
	result := s.fixture.Run(options, "-Y", "vpn", "rename", "work", "--yes")
	return interrupt.Outcome{Code: result.Code, Output: result.Stdout + result.Stderr}
}

// assignment is the credential's single head assignment and epoch.
func (s *renameSweep) assignment(t *testing.T) string {
	t.Helper()
	runtime, err := credentialruntime.New(credentialruntime.Config{RepositoryRoot: s.fixture.Root, Root: s.keysRoot,
		ConsumerRoot: filepath.Join(s.fixture.ConfigHome, "generated"), ToolsDirectory: filepath.Join(s.fixture.Root, "tools"), HostBase: filepath.Join(s.fixture.Root, "yards"), Context: "work",
		Environment: []string{"SUBYARD_SOPS_BIN=" + s.sops, "SUBYARD_GIT_BIN=" + s.git, "SUBYARD_SSH_KEYGEN_BIN=" + s.sshKeygen, "SUBYARD_AGE_KEYGEN_BIN=/bin/true"}})
	if err != nil {
		t.Fatal(err)
	}
	assigned, err := runtime.AssignedToYard(context.Background(), s.id)
	if err != nil {
		t.Fatal(err)
	}
	named, err := runtime.AssignedToYard(context.Background(), "vpn")
	if err != nil {
		t.Fatal(err)
	}
	var result []string
	for _, entry := range append(assigned, named...) {
		result = append(result, entry.CredentialID+"@"+strconv.FormatInt(entry.Epoch, 10))
	}
	return strings.Join(result, ",")
}

type renameSweepSignature struct {
	Config, Data, SSH map[string]string
	Policy, ACLLabel  string
	NIC               map[string]string
	Marker            string
	Services          string
	Credentials       string
}

func (s *renameSweep) signature(t *testing.T) renameSweepSignature {
	t.Helper()
	observed := s.network.Snapshot.Yards[0]
	services, _ := json.Marshal(s.services)
	return renameSweepSignature{
		// The ledger's revision files carry fresh IDs; Credentials reads its meaning.
		Config: interrupt.Tree(t, s.fixture.ConfigHome, "keys", "*.lock", "audit*"),
		Data:   interrupt.Tree(t, s.fixture.DataHome, "*.lock", "audit*", "ssh-agent*"),
		SSH:    interrupt.Tree(t, filepath.Join(s.fixture.Home, ".ssh")),
		Policy: s.network.Stored.Content, ACLLabel: observed.ACL.Config["user.subyard.yard"],
		NIC:         maps.Clone(observed.ProfileDevices["eth0"]),
		Marker:      s.incus.Instances["subyard-vpn/yard-vpn"].Config["user.subyard.name"],
		Services:    string(services),
		Credentials: s.assignment(t),
	}
}

// A rename of a yard that has every store and owner converges from an
// interruption at every step: the rename run again recovers it and finishes.
// Before the commit point each store is already keyed by the yard ID, which
// the old name keeps reading after the rollback.
func TestYardRenameConvergesFromEveryInterruptionThroughTheCommand(t *testing.T) {
	interrupt.Sweep(t, interrupt.Case[*renameSweep]{
		Setup: newRenameSweep,
		Run: func(t *testing.T, s *renameSweep, in *interrupt.Injector) interrupt.Outcome {
			return s.run(t, in.Hook("rename"))
		},
		Resume:    func(t *testing.T, s *renameSweep) interrupt.Outcome { return s.run(t, nil) },
		Signature: func(t *testing.T, s *renameSweep) any { return s.signature(t) },
		Completed: func(t *testing.T, s *renameSweep, o interrupt.Outcome) {
			got := s.signature(t)
			stored, err := yardnetwork.Decode([]byte(got.Policy))
			if o.Code != 0 || err != nil || stored.Schema != yardnetwork.SchemaIDKeyed || got.ACLLabel != s.id ||
				got.NIC["security.acls"] == "" || got.Marker != "work" || s.services["github"] != "work" ||
				got.Credentials != renameCredentialID+"@2" {
				t.Fatalf("rename = %+v, %v\n%+v", o, err, got)
			}
			if _, port, found, err := resourceendpoint.ReadSaved(filepath.Join(s.fixture.DataHome, "resource-endpoints"), "work",
				func() (string, error) { return s.id, nil }, "sample-runtime.sample-runtime"); err != nil || !found || port != 6768 {
				t.Fatalf("renamed endpoint = %d %v, %v", port, found, err)
			}
			if _, err := os.Lstat(filepath.Join(s.fixture.Home, ".ssh", "subyard-work.config")); err != nil {
				t.Fatal(err)
			}
		},
		Interrupted: func(t *testing.T, s *renameSweep, p interrupt.Point, o interrupt.Outcome) {
			if o.Code == 0 || !strings.Contains(o.Output, interrupt.ErrInjected.Error()) {
				t.Fatalf("cut at %s = %+v", p, o)
			}
		},
		Resumed: func(t *testing.T, s *renameSweep, p interrupt.Point, o interrupt.Outcome) {
			if o.Code != 0 {
				t.Fatalf("retry after %s = %+v", p, o)
			}
		},
		Repeated: func(t *testing.T, s *renameSweep, p interrupt.Point, o interrupt.Outcome) {
			if o.Code == 0 || !strings.Contains(o.Output, `unknown yard "vpn"`) {
				t.Fatalf("repeated rename after %s = %+v", p, o)
			}
		},
		Require: []string{"network policy", "resource endpoints", "exclusive credentials", "commit", "markers", "profiles-apply", "removal"},
	})
}

// Every store a rename keys by ID meets one contract: Readiness reports a
// store that names the yard with its consequence and no refusal; KeyByID
// keys it, a repeated KeyByID changes nothing, and Readiness then reports
// nothing to key; the yard under its old name, as after a rollback, still
// reads what the store holds for it.
func TestYardRenameStoresConformToTheIDKeyedStoreContract(t *testing.T) {
	s := newRenameSweep(t)
	program := s.fixture.New(s.options)
	home, data, operatorHome, err := program.yardRenameRoots()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	reads := map[string]func() bool{
		"network policy": func() bool {
			service := program.yardRenameNetwork(domain.Context{YardName: "vpn", Paths: domain.RuntimePaths{ConfigHome: s.fixture.ConfigHome}})
			stored, err := service.Host.ReadPolicy(ctx)
			return err == nil && slices.Equal(stored.Policy.Peers("vpn"), []string{"peer"})
		},
		"resource endpoints": func() bool {
			_, port, found, err := resourceendpoint.ReadSaved(filepath.Join(data, "resource-endpoints"), "vpn",
				func() (string, error) { return s.id, nil }, "sample-runtime.sample-runtime")
			return err == nil && found && port == 6768
		},
		"exclusive credentials": func() bool { return s.assignment(t) == renameCredentialID+"@2" },
	}
	yard := yardrename.YardRef{Name: "vpn", ID: s.id}
	stores := program.yardRenames(home, data, operatorHome).Stores()
	if len(stores) != len(reads) {
		t.Fatalf("stores = %d, contract cases = %d", len(stores), len(reads))
	}
	for _, store := range stores {
		t.Run(store.Name, func(t *testing.T) {
			read, found := reads[store.Name]
			if !found {
				t.Fatal("store has no contract case")
			}
			readiness, err := store.Readiness(ctx, yard)
			if err != nil || !readiness.Keyed || readiness.Consequence == "" || len(readiness.Refusals) != 0 {
				t.Fatalf("readiness before = %+v, %v", readiness, err)
			}
			if err := store.KeyByID(ctx, yard); err != nil {
				t.Fatal(err)
			}
			keyed := s.signature(t)
			if err := store.KeyByID(ctx, yard); err != nil || !reflect.DeepEqual(s.signature(t), keyed) {
				t.Fatalf("a repeated KeyByID changed the store: %v", err)
			}
			if readiness, err := store.Readiness(ctx, yard); err != nil || readiness.Keyed || len(readiness.Refusals) != 0 {
				t.Fatalf("readiness after = %+v, %v", readiness, err)
			}
			if !read() {
				t.Fatal("the yard under its old name does not read the keyed store")
			}
		})
	}
}
