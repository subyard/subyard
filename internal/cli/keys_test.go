package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/command"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

const cliCredentialPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA fixture"

type credentialInputProbe struct {
	reader io.Reader
	reads  int
}

func (probe *credentialInputProbe) Read(buffer []byte) (int, error) {
	probe.reads++
	return probe.reader.Read(buffer)
}

func TestKeysTypedConfirmationProtectsPayloadAndUsesResolvedDefaults(t *testing.T) {
	const credentialID = "cred-0123456789abcdef0123456789abcdef"

	t.Run("add decline uses default yes without reading protected stdin", func(t *testing.T) {
		input := &credentialInputProbe{reader: strings.NewReader("protected-value")}
		prompt := &testkit.Prompt{Answers: []bool{false}}
		program, loaded, definition, keysRoot := credentialCLIFixture(t, input, prompt, true)

		if code := admitPreparedFixture(program).runKeys(context.Background(), loaded, definition, []string{"add", "fixture"}); code != 1 {
			t.Fatalf("declined add code=%d", code)
		}
		if input.reads != 0 {
			t.Fatalf("protected stdin was read %d time(s) before consent", input.reads)
		}
		if len(prompt.Requests) != 1 || prompt.Requests[0].Summary != "Add encrypted credential" ||
			prompt.Requests[0].Default != domain.ConfirmationDefaultYes {
			t.Fatalf("add prompt=%#v", prompt.Requests)
		}
		assertNoCredentialRecords(t, keysRoot)
	})

	t.Run("non-terminal input cannot double as consent or protected payload", func(t *testing.T) {
		input := &credentialInputProbe{reader: strings.NewReader("y\nprotected-value")}
		program, loaded, definition, keysRoot := credentialCLIFixture(t, input, nil, true)

		if code := admitPreparedFixture(program).runKeys(context.Background(), loaded, definition, []string{"add", "fixture"}); code != 1 {
			t.Fatalf("non-terminal add code=%d", code)
		}
		if input.reads != 0 {
			t.Fatalf("non-terminal protected stdin was consumed %d time(s)", input.reads)
		}
		assertNoCredentialRecords(t, keysRoot)
	})

	t.Run("yes cannot bypass rotate preflight or open its source", func(t *testing.T) {
		source := filepath.Join(testkit.TempDir(t), "replacement")
		prompt := &testkit.Prompt{}
		program, loaded, definition, _ := credentialCLIFixture(
			t, strings.NewReader("unused"), prompt, true,
		)

		if code := admitPreparedFixture(program).runKeys(context.Background(), loaded, definition, []string{
			"rotate", credentialID, "--file", source, "--yes",
		}); code != 1 {
			t.Fatalf("invalid rotate code=%d", code)
		}
		if len(prompt.Requests) != 0 {
			t.Fatalf("invalid rotate prompted: %#v", prompt.Requests)
		}
		stderr := program.options.Stderr.(*bytes.Buffer).String()
		if !strings.Contains(stderr, "credential") || strings.Contains(stderr, source) {
			t.Fatalf("rotate opened protected source before head preflight: %q", stderr)
		}
	})

	for _, test := range []struct {
		name           string
		command        string
		wantSummary    string
		wantDefault    domain.ConfirmationDefault
		initialState   string
		wantPrompt     bool
		wantReturnCode int
	}{
		{
			name: "revoke is recreatable default yes", command: "revoke",
			wantSummary: "Revoke encrypted credential", wantDefault: domain.ConfirmationDefaultYes,
			initialState: "active", wantPrompt: true, wantReturnCode: 1,
		},
		{
			name: "tombstone is irreversible default no", command: "delete",
			wantSummary: "Permanently delete encrypted credential", wantDefault: domain.ConfirmationDefaultNo,
			initialState: "active", wantPrompt: true, wantReturnCode: 1,
		},
		{
			name: "repeated tombstone is no-op", command: "delete",
			initialState: "tombstone", wantPrompt: false, wantReturnCode: 0,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			prompt := &testkit.Prompt{}
			if test.wantPrompt {
				prompt.Answers = []bool{false}
			}
			program, loaded, definition, keysRoot := credentialCLIFixture(
				t, strings.NewReader("unused"), prompt, true,
			)
			recordPath := writeCLICredentialRecord(t, keysRoot, test.initialState)
			before, err := os.ReadFile(recordPath)
			if err != nil {
				t.Fatal(err)
			}

			code := admitPreparedFixture(program).runKeys(context.Background(), loaded, definition, []string{test.command, credentialID})
			if code != test.wantReturnCode {
				t.Fatalf("%s code=%d", test.command, code)
			}
			after, err := os.ReadFile(recordPath)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("%s changed existing ledger record: err=%v", test.command, err)
			}
			assertCredentialRecordCount(t, keysRoot, 1)
			if !test.wantPrompt {
				if len(prompt.Requests) != 0 {
					t.Fatalf("no-op prompted: %#v", prompt.Requests)
				}
				return
			}
			if len(prompt.Requests) != 1 || prompt.Requests[0].Summary != test.wantSummary ||
				prompt.Requests[0].Default != test.wantDefault {
				t.Fatalf("%s prompt=%#v", test.command, prompt.Requests)
			}
			// One step describes the whole action, but the operator sees everything it does.
			if lines := prompt.Requests[0].Consequences; len(lines) != 2 ||
				!strings.HasSuffix(lines[1], "revision and remove its materialized consumer") {
				t.Fatalf("%s prompt consequences=%q", test.command, lines)
			}
		})
	}
}

func TestKeysReadOperationSkipsConfirmation(t *testing.T) {
	prompt := &testkit.Prompt{}
	var output bytes.Buffer
	program, loaded, definition, _ := credentialCLIFixture(t, strings.NewReader(""), prompt, false)
	program.options.Stdout = &output

	if code := admitPreparedFixture(program).runKeys(context.Background(), loaded, definition, []string{"status"}); code != 0 {
		t.Fatalf("status code=%d output=%q", code, output.String())
	}
	if len(prompt.Requests) != 0 || !strings.Contains(output.String(), "not initialized") {
		t.Fatalf("status prompt=%#v output=%q", prompt.Requests, output.String())
	}
}

func TestYardStatusShowsPostQuantumRotationHint(t *testing.T) {
	pqRecipient := testkit.SyntheticPQRecipient("status")
	for _, test := range []struct {
		name          string
		hostRecipient string
		peerRecipient string
		headRecipient string
		wantHint      bool
		wantUnknown   bool
	}{
		{"classic shared head", pqRecipient, pqRecipient, "age1fixture", true, false},
		{"classic peer", pqRecipient, "age1fixture", "age1fixture", false, false},
		{"pending local identity", "age1fixture", pqRecipient, "age1fixture", false, false},
		{"post-quantum shared head", pqRecipient, pqRecipient, pqRecipient, false, false},
		{"malformed shared ledger", pqRecipient, pqRecipient, "age1fixture", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			keysRoot := filepath.Join(testkit.TempDir(t), "keys")
			fixture := newFixture(t, withEnv("SUBYARD_KEYS_ROOT="+keysRoot, cliCredentialGit(t)))
			installCLICredentialStoreWithRecipient(t, keysRoot, test.hostRecipient)
			record := writeCLICredentialRecordWithRecipient(t, keysRoot, "active", test.headRecipient)
			if test.wantUnknown {
				testkit.WriteFile(t, record, []byte("{"), 0o600)
			}
			peer, err := json.Marshal(domain.CredentialPeer{
				SchemaVersion: 1, Name: "peer", ActorID: "actor-b", AgeRecipient: test.peerRecipient,
				SigningPublic: cliCredentialPublicKey, Transport: "inbound", ManualOnly: true, Trusted: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			peersRoot := filepath.Join(keysRoot, "peers")
			if err := os.Mkdir(peersRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			testkit.WriteFile(t, filepath.Join(peersRoot, "peer.json"), peer, 0o600)

			for _, arguments := range [][]string{{"status"}, {"-Y", "default", "status"}} {
				var stdout, stderr bytes.Buffer
				incus := lifecycleIncus()
				program := fixture.New(Options{Arguments: arguments, Incus: incus, Executor: incus,
					StatusFacts: statusFactsStub{}, Stdout: &stdout, Stderr: &stderr})
				if code := program.Run(context.Background()); code != 0 || stderr.Len() != 0 {
					t.Fatalf("%v exit=%d, stdout=%q, stderr=%q", arguments, code, stdout.String(), stderr.String())
				}
				output := stdout.String()
				count := strings.Count(output, "yard -Y default keys rotate")
				unknown := strings.Contains(output, "rotation readiness unknown (run: yard -Y default keys status)")
				if (count == 1) != test.wantHint || count > 1 || unknown != test.wantUnknown ||
					(test.wantHint && !strings.Contains(output, "pq-classic credentials=1 ")) {
					t.Fatalf("%v want hint=%t unknown=%t, got %q", arguments, test.wantHint, test.wantUnknown, output)
				}
			}
		})
	}
}

func TestYardStatusRotationCommandsSelectTheCredentialYard(t *testing.T) {
	for _, test := range []struct {
		name          string
		arguments     []string
		inheritedYard string
		ledgerYard    string
		malformed     bool
		wantCommand   string
	}{
		{"summary finds named ledger", []string{"status"}, "", "demo", false, "yard -Y demo keys rotate <id>"},
		{"named rotation", []string{"-Y", "demo", "status"}, "", "demo", false, "yard -Y demo keys rotate <id>"},
		{"named unreadable ledger", []string{"-Y", "demo", "status"}, "", "demo", true, "yard -Y demo keys status"},
		{"default rotation overrides inherited yard", []string{"-Y", "default", "status"}, "demo", "default", false, "yard -Y default keys rotate <id>"},
		{"default unreadable ledger overrides inherited yard", []string{"-Y", "default", "status"}, "demo", "default", true, "yard -Y default keys status"},
		{"remote alias summary rotation", []string{"-Y", "peer", "status", "--all"}, "", "default", false, "yard -Y default keys rotate <id>"},
		{"remote alias summary unreadable ledger", []string{"-Y", "peer", "status", "--all"}, "", "default", true, "yard -Y default keys status"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newFixture(t, withCheckoutConfig(), withEnv("SUBYARD_YARD="+test.inheritedYard, cliCredentialGit(t)))
			ledgers := testkit.TempDir(t)
			for _, name := range []string{"default", "demo"} {
				fixture.Write(filepath.Join(fixture.ConfigHome, "yards", name, "config.env"),
					"SUBYARD_KEYS_ROOT="+filepath.Join(ledgers, name)+"\n")
			}
			fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "peer", "config.env"),
				"ACCESS_KIND=remote\nOWNER_ENDPOINT=peer.example\nSUBYARD_KEYS_ROOT="+filepath.Join(ledgers, "peer")+"\n")
			keysRoot := filepath.Join(ledgers, test.ledgerYard)
			installCLICredentialStoreWithRecipient(t, keysRoot, testkit.SyntheticPQRecipient("status"))
			record := writeCLICredentialRecord(t, keysRoot, "active")
			if test.malformed {
				testkit.WriteFile(t, record, []byte("{"), 0o600)
			}
			incus := lifecycleIncus()
			demo := lifecycleIncus().Instances["subyard/yard"]
			demo.Name, demo.Project = "yard-demo", "subyard-demo"
			demo.Config["user.subyard.name"] = "demo"
			incus.Instances["subyard-demo/yard-demo"] = demo
			var stdout, stderr bytes.Buffer
			program := fixture.New(Options{Arguments: test.arguments, Incus: incus, Executor: incus, RemoteControl: &remoteControlStub{},
				StatusFacts: statusFactsStub{}, Stdout: &stdout, Stderr: &stderr})
			if code := program.Run(context.Background()); code != 0 || stderr.Len() != 0 {
				t.Fatalf("status exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
			}
			output := stdout.String()
			if !strings.Contains(output, test.wantCommand) {
				t.Fatalf("want command %q, got %q", test.wantCommand, output)
			}
		})
	}
}

func TestYardStatusSummaryRotationHintsIgnoreSelector(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withEnv("SUBYARD_HOST_ID=owner-a", cliCredentialGit(t)))
	ledgers := testkit.TempDir(t)
	defaultKeys := filepath.Join(ledgers, "default")
	demoKeys := filepath.Join(ledgers, "demo")
	remoteKeys := filepath.Join(ledgers, "peer")
	for _, root := range []string{defaultKeys, demoKeys, remoteKeys} {
		installCLICredentialStoreWithRecipient(t, root, testkit.SyntheticPQRecipient("summary"))
		writeCLICredentialRecord(t, root, "active")
	}
	aliasKeys := filepath.Join(ledgers, "alias")
	if err := os.Symlink(defaultKeys, aliasKeys); err != nil {
		t.Fatal(err)
	}
	for yard, root := range map[string]string{"default": defaultKeys, "demo": demoKeys, "another": aliasKeys} {
		fixture.Write(filepath.Join(fixture.ConfigHome, "yards", yard, "config.env"), "SUBYARD_KEYS_ROOT="+root+"\n")
	}
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "peer", "config.env"),
		"ACCESS_KIND=remote\nOWNER_ENDPOINT=peer.example\nSUBYARD_KEYS_ROOT="+remoteKeys+"\n")

	var summary string
	for _, arguments := range [][]string{
		{"status", "--all"},
		{"-Y", "demo", "status", "--all"},
		{"-Y", "owner-a/demo", "status", "--all"},
	} {
		var stdout, stderr bytes.Buffer
		program := fixture.New(Options{Arguments: arguments, Incus: lifecycleIncus(), RemoteControl: &remoteControlStub{},
			Stdout: &stdout, Stderr: &stderr})
		if code := program.Run(context.Background()); code != 0 || stderr.Len() != 0 {
			t.Fatalf("%v exit=%d, stdout=%q, stderr=%q", arguments, code, stdout.String(), stderr.String())
		}
		output := stdout.String()
		if summary == "" {
			first := strings.Index(output, "yard -Y default keys rotate <id>")
			second := strings.Index(output, "yard -Y demo keys rotate <id>")
			if first < 0 || second <= first || strings.Count(output, "pq-classic credentials=1 ") != 2 {
				t.Fatalf("want one hint per ledger in yard order, got %q", output)
			}
			summary = output
		} else if output != summary {
			t.Fatalf("%v output=%q, want bare summary %q", arguments, output, summary)
		}
	}
}

func TestYardStatusSummaryShowsRotationHintWithRegistrationError(t *testing.T) {
	keysRoot := filepath.Join(testkit.TempDir(t), "keys")
	fixture := newFixture(t, withEnv("SUBYARD_KEYS_ROOT="+keysRoot, cliCredentialGit(t)))
	installCLICredentialStoreWithRecipient(t, keysRoot, testkit.SyntheticPQRecipient("summary"))
	writeCLICredentialRecord(t, keysRoot, "active")
	flat, nested := "yards/broken.env", "yards/broken/config.env"
	fixture.Write(filepath.Join(fixture.ConfigHome, flat), "")
	fixture.Write(filepath.Join(fixture.ConfigHome, nested), "")

	var stdout, stderr bytes.Buffer
	program := fixture.New(Options{Arguments: []string{"status", "--all"}, Incus: lifecycleIncus(),
		RemoteControl: &remoteControlStub{}, Stdout: &stdout, Stderr: &stderr})
	code := program.Run(context.Background())
	if code != 1 || !strings.Contains(stderr.String(), "Warning: owner inventory refresh:") ||
		!strings.Contains(stderr.String(), flat) || !strings.Contains(stderr.String(), nested) ||
		!strings.Contains(stdout.String(), "yard -Y default keys rotate <id>") {
		t.Fatalf("want registration error and rotation hint, got exit=%d, stdout=%q, stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestRPCKeysPrepareBuildsOwnerPlanWithoutReadingProtectedInput(t *testing.T) {
	input := &credentialInputProbe{reader: strings.NewReader("protected-value")}
	program, loaded, _, _ := credentialCLIFixture(t, input, &testkit.Prompt{}, true)
	handler := &rpcHandler{cli: program, loaded: loaded, plans: make(map[string]*preparedCommand)}
	params, err := json.Marshal(map[string]any{"arguments": []string{"add", "fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := handler.Handle(context.Background(), rpc.Call{
		Method: "keys.prepare", OperationID: "remote-credential-operation", Params: params,
	}, nil)
	plan, ok := result.(domain.OperationPlan)
	if err != nil || !ok || plan.OperationID != "remote-credential-operation" ||
		plan.Command != "keys add" || plan.Assessment == nil || plan.Assessment.Action != "keys.add" ||
		plan.Target != domain.TargetLocalOwner || plan.ConfirmationRequest == nil {
		t.Fatalf("owner keys plan=%#v ok=%t err=%v", result, ok, err)
	}
	if input.reads != 0 {
		t.Fatalf("owner preparation read protected stdin %d time(s)", input.reads)
	}
}

func TestRemoteKeysProtectedInputRequiresOwnerLocalTransport(t *testing.T) {
	for _, arguments := range [][]string{{"add", "fixture"}, {"--yes", "add", "fixture"}, {"import", "owner-file"}, {"rotate", "credential"}, {"resolve", "credential", "--rotate"}} {
		t.Run(strings.Join(arguments, " "), func(t *testing.T) {
			input := &credentialInputProbe{reader: strings.NewReader("protected-value")}
			prompt := &testkit.Prompt{Answers: []bool{true}}
			program, loaded, definition, _ := credentialCLIFixture(t, input, prompt, true)
			loaded.Context.AccessKind = domain.AccessRemote
			loaded.Context.OwnerEndpoint = "unreachable.invalid"
			if code := program.runRemoteKeys(context.Background(), loaded, definition, arguments); code != 1 {
				t.Fatalf("protected remote code=%d", code)
			}
			if input.reads != 0 || len(prompt.Requests) != 0 {
				t.Fatal("protected remote action consumed payload or prompted")
			}
		})
	}
}

func TestCredentialPreparedActionsReachCoreRegistry(t *testing.T) {
	program, _, _, _ := credentialCLIFixture(t, strings.NewReader(""), &testkit.Prompt{}, false)
	for _, action := range []domain.ActionID{
		"keys.help", "keys.list", "keys.status", "keys.history", "keys.check-exclusive",
		"keys.import-dry-run", "keys.auto-sync-status", "keys.exchange.identity",
		"keys.exchange.bare-path", "keys.exchange.yard-id", "keys.add", "keys.import", "keys.rotate", "keys.rollback",
		"keys.resolve-choose", "keys.resolve-rotate", "keys.materialize", "keys.sync",
		"keys.auto-sync-pause", "keys.auto-sync-resume", "keys.trust", "keys.untrust",
		"keys.revoke", "keys.delete-tombstone", "keys.exchange.trust-import",
		"keys.exchange.untrust-import", "keys.exchange.refresh", "keys.auto-worker", "keys.init-store",
		"keys.exchange.pq-statements", "keys.exchange.pq-statements-import", "keys.exchange.trust-import-pq",
		"keys.exchange.retired-actors",
	} {
		changed := !strings.Contains(string(action), ".help") &&
			!strings.Contains(string(action), ".list") &&
			!strings.Contains(string(action), ".status") &&
			!strings.Contains(string(action), ".history") &&
			action != "keys.check-exclusive" && action != "keys.import-dry-run" &&
			action != "keys.exchange.identity" && action != "keys.exchange.bare-path" && action != "keys.exchange.yard-id" &&
			action != "keys.exchange.pq-statements" && action != "keys.exchange.retired-actors"
		delta := domain.ActionDelta{Changed: changed}
		if changed {
			delta.Consequences = []string{"apply credential action"}
		}
		if _, err := program.coreActions.Assess(action, delta); err != nil {
			t.Fatalf("Prepared action %q cannot reach core registry: %v", action, err)
		}
	}
}

func credentialCLIFixture(
	t *testing.T,
	input io.Reader,
	prompt *testkit.Prompt,
	initialized bool,
) (*CLI, config.Loaded, command.Definition, string) {
	t.Helper()
	cliFixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	root := cliFixture.Root
	temp := testkit.TempDir(t)
	keysRoot := filepath.Join(temp, "keys")
	toolsRoot := filepath.Join(temp, "tools")
	testkit.NewExecFake(t, filepath.Join(toolsRoot, "bin"), "sops", "age-keygen")
	environment := []string{
		"HOME=" + filepath.Join(temp, "home"),
		"SUBYARD_HOME=" + filepath.Join(temp, "subyard-home"),
		"SUBYARD_NO_AUDIT=1",
		"SUBYARD_OPERATION_ID=credential-operation",
	}
	var stdout, stderr bytes.Buffer
	options := Options{
		RepositoryRoot: root, Program: "yard", Environment: environment,
		Stdin: input, Stdout: &stdout, Stderr: &stderr,
	}
	if prompt != nil {
		options.Prompt = prompt
	}
	program := cliFixture.New(options)
	definition, ok := program.manifest.Lookup("keys")
	if !ok {
		t.Fatal("keys command is missing from manifest")
	}
	hostBase := filepath.Join(temp, "yards")
	loaded := config.Loaded{
		Context: domain.Context{
			YardName: "default", AccessKind: domain.AccessLocal,
			Paths: domain.RuntimePaths{
				RepositoryRoot: root,
				OperatorHome:   filepath.Join(temp, "home"),
				ConfigHome:     filepath.Join(temp, "config"),
				DataHome:       filepath.Join(temp, "data"),
				HostBase:       hostBase,
			},
		},
		Environment: map[string]string{
			"SUBYARD_KEYS_ROOT":          keysRoot,
			"SUBYARD_KEYS_CONSUMER_ROOT": filepath.Join(temp, "consumers"),
			"SUBYARD_KEYS_TOOLS_DIR":     toolsRoot,
			"SUBYARD_GIT_BIN":            testkit.CredentialLedgerGit(t, filepath.Join(temp, "git")),
			"SUBYARD_SSH_KEYGEN_BIN":     "/bin/true",
		},
	}
	if initialized {
		installCLICredentialStore(t, keysRoot)
	}
	return program, loaded, definition, keysRoot
}

// cliCredentialGit is the SUBYARD_GIT_BIN assignment of a git that has
// committed every record a test writes.
func cliCredentialGit(t *testing.T) string {
	t.Helper()
	return "SUBYARD_GIT_BIN=" + testkit.CredentialLedgerGit(t, testkit.TempDir(t))
}

func installCLICredentialStore(t *testing.T, keysRoot string) {
	t.Helper()
	installCLICredentialStoreWithRecipient(t, keysRoot, "age1fixture")
}

func installCLICredentialStoreWithRecipient(t *testing.T, keysRoot, recipient string) {
	t.Helper()
	identity := map[string]any{
		"schemaVersion": 1,
		"actorId":       "actor-a",
		"identityScope": "host",
		"ageRecipient":  recipient,
		"signingPublic": cliCredentialPublicKey,
	}
	payload, err := json.Marshal(identity)
	if err != nil {
		t.Fatal(err)
	}
	writeConfigCommandFile(t, filepath.Join(keysRoot, "identity.json"), string(payload), 0o600)
	writeConfigCommandFile(t, filepath.Join(keysRoot, "identity", "age.txt"), "AGE-SECRET-KEY-fixture\n", 0o600)
	writeConfigCommandFile(t, filepath.Join(keysRoot, "identity", "signing_ed25519"), "private\n", 0o600)
	for _, directory := range []string{
		filepath.Join(keysRoot, "shared", ".git"),
		filepath.Join(keysRoot, "shared.git"),
		filepath.Join(keysRoot, "local", ".git"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func writeCLICredentialRecord(t *testing.T, keysRoot, state string) string {
	t.Helper()
	return writeCLICredentialRecordWithRecipient(t, keysRoot, state, "age1fixture")
}

func writeCLICredentialRecordWithRecipient(t *testing.T, keysRoot, state, recipient string) string {
	t.Helper()
	metadata := domain.CredentialMetadata{
		SchemaVersion: 1,
		CredentialID:  "cred-0123456789abcdef0123456789abcdef",
		RevisionID:    "actor-a-000000000001-aaaaaaaa",
		Label:         "fixture",
		Kind:          "token",
		Zone:          "qa",
		Scope:         "staging",
		Consumer:      "none",
		State:         state,
		RecipientActors: []string{
			"actor-a",
		},
		Syncable:     true,
		ActorID:      "actor-a",
		ActorCounter: 1,
		Timestamp:    time.Unix(100, 0).UTC(),
	}
	envelope := struct {
		domain.CredentialMetadata
		Payload string          `json:"payload"`
		SOPS    json.RawMessage `json:"sops,omitempty"`
	}{
		CredentialMetadata: metadata,
		Payload:            "encrypted-fixture",
		SOPS:               json.RawMessage(`{"age":[{"recipient":` + strconv.Quote(recipient) + `}]}`),
	}
	payload, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(keysRoot, "shared", "records", metadata.CredentialID, metadata.RevisionID+".json")
	writeConfigCommandFile(t, path, string(payload), 0o600)
	return path
}

func assertNoCredentialRecords(t *testing.T, keysRoot string) {
	t.Helper()
	assertCredentialRecordCount(t, keysRoot, 0)
}

func assertCredentialRecordCount(t *testing.T, keysRoot string, want int) {
	t.Helper()
	count := 0
	for _, ledger := range []string{"shared", "local"} {
		recordsRoot := filepath.Join(keysRoot, ledger, "records")
		_ = filepath.WalkDir(recordsRoot, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
				count++
			}
			return nil
		})
	}
	if count != want {
		t.Fatalf("credential record count=%d, want %d", count, want)
	}
}

// The yards registered on this host and their settings tell whether the
// assignee of a credential uses the same consumer root.
func TestConsumerRootYard(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	program := fixture.New(Options{RepositoryRoot: fixture.Root, Program: "yard", Environment: fixture.Environment,
		Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard})
	loaded, err := program.loadInventoryLoaded("default", config.Loaded{})
	if err != nil {
		t.Fatal(err)
	}
	home := loaded.Context.Paths.ConfigHome
	if err := os.MkdirAll(filepath.Join(home, "generated"), 0o700); err != nil {
		t.Fatal(err)
	}
	own := testkit.TempDir(t)
	writeConfigCommandFile(t, filepath.Join(home, "yards", "work", "config.env"), "SSH_PORT=2231\n")
	writeConfigCommandFile(t, config.YardIdentityPath(home, "work"), `{"schema":1,"id":"`+yardIDOne+`"}`+"\n")
	writeConfigCommandFile(t, filepath.Join(home, "yards", "own", "config.env"), "SSH_PORT=2232\nSUBYARD_KEYS_CONSUMER_ROOT="+own+"\n")
	check := func(yard, holder string, unknown bool) {
		t.Helper()
		if got, err := program.consumerRootYard(yard, filepath.Join(home, "generated"), loaded); got != holder || (err != nil) != unknown {
			t.Fatalf("yard %s = %q, %v; want %q, unknown = %t", yard, got, err, holder, unknown)
		}
	}
	check("default", "default", false)
	check("work", "work", false)
	check(yardIDOne, "work", false)
	check("own", "", false)
	check("gone", "", false)

	// An ID that cannot be read may be the one asked for. It changes nothing for a yard that is found.
	writeConfigCommandFile(t, config.YardIdentityPath(home, "default"), "{not json\n")
	check(yardIDOne, "work", false)
	check("own", "", false)
	check("0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5c", "", true)
	// The assignee's own settings cannot be read.
	writeConfigCommandFile(t, filepath.Join(home, "yards", "work", "config.env"), "not a setting\n")
	check("work", "", true)
}
