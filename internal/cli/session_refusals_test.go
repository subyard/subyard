package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/sshagentruntime"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/testkit"
)

// These tables pin the complete diagnostic and the exit status of the query,
// session and power commands as the operator reads them.

func sessionIncus(status string) *testkit.Incus {
	incus := lifecycleIncus()
	instance := incus.Instances["subyard/yard"]
	instance.Status = status
	incus.Instances["subyard/yard"] = instance
	return incus
}

func sessionFixture(t *testing.T, options ...fixtureOption) *cliFixture {
	t.Helper()
	fixture := newFixture(t, append([]fixtureOption{withCheckoutConfig(), withYards("named"), withEnv("SUBYARD_HOST_ID=local-owner")}, options...)...)
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "named", "config.env"), "SSH_PORT=2223\n")
	return fixture
}

func registerRemoteYard(fixture *cliFixture) {
	fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "remote", "config.env"), "ACCESS_KIND=remote\nOWNER_ENDPOINT=owner-alias\nOWNER_YARD_NAME=default\nSSH_HOST=yard-remote\n")
}

func TestQueryRefusals(t *testing.T) {
	fixture := sessionFixture(t)
	expectRefusals(t, fixture, Options{Incus: sessionIncus("Running")}, []refusal{
		{args: "-Y a/b/c status", want: `status: invalid yard selector "a/b/c"; use <HostID>/<yard>`},
		{args: "-Y ghost-owner/default status", want: `status: yard "ghost-owner/default" was not found in owner inventory`},
		{args: "-Y local-owner/ghost status", want: `status: yard "local-owner/ghost" was not found in owner inventory`},
		{args: "-Y ghost status", want: "yard ghost, config inspection: unknown yard", usage: true},
		{args: "-Y default status --bogus", want: `unknown option "--bogus"`, usage: true},
		{args: "yards --bogus", want: "yards accepts only --verbose or --json", usage: true},
		{args: "yards --verbose --json", want: "yards --verbose and --json are mutually exclusive", usage: true},
		{args: "space --bogus", want: `unknown option "--bogus"`, usage: true},
		{args: "-Y ghost space", want: "yard ghost, config inspection: unknown yard", usage: true},
		{args: "security --bogus", want: `unknown option "--bogus"`, usage: true},
		{args: "security --require-live", want: "security: inspect live Incus policy: synthetic Incus failure", prepare: func(options *Options) { options.Incus = &testkit.Incus{Err: errors.New("synthetic Incus failure")} }},
		{args: "security --quiet --require-live", want: "security: inspect live Incus policy: synthetic Incus failure", prepare: func(options *Options) { options.Incus = &testkit.Incus{Err: errors.New("synthetic Incus failure")} }},
		{args: "check --bogus", want: `unknown check option "--bogus"`, usage: true},
		{args: "-Y named check", want: "check inspects the whole installation; -Y NAME applies only to check --host", usage: true},
		{args: "check --host --bogus", want: `unknown option "--bogus"`, usage: true},
		{name: "incus", args: "-Y default status", want: "status: synthetic Incus failure", prepare: func(options *Options) { options.Incus = &testkit.Incus{Err: errors.New("synthetic Incus failure")} }},
		{name: "broken cache", args: "-Y ghost-owner/default status", want: `status: yard "ghost-owner/default" was not found in owner inventory`, prepare: func(*Options) {
			fixture.Write(filepath.Join(fixture.DataHome, "owner-inventory", "connections", "ghost-owner.json"), "{broken\n", 0o600)
		}},
		{name: "broken connections", args: "status", want: `Warning: owner inventory refresh: decode owner connection "ghost-owner.json": invalid character 'b' looking for beginning of object key string`},
		{name: "broken connections", args: "yards", want: `Warning: unknown owner inventory is unavailable: decode owner connection "ghost-owner.json": invalid character 'b' looking for beginning of object key string`},
	})
	if err := os.Remove(filepath.Join(fixture.DataHome, "owner-inventory", "connections", "ghost-owner.json")); err != nil {
		t.Fatal(err)
	}
	expectRefusals(t, fixture, Options{Incus: sessionIncus("Running")}, []refusal{
		{name: "project state", args: "-Y default status", want: "status: state path is not a real directory", prepare: func(*Options) {
			fixture.Write(filepath.Join(fixture.ConfigHome, "projects"), "not a directory\n", 0o600)
		}},
	})
	if err := os.Remove(filepath.Join(fixture.ConfigHome, "projects")); err != nil {
		t.Fatal(err)
	}
	expectRefusals(t, fixture, Options{Incus: sessionIncus("Running")}, []refusal{
		{name: "host ID", args: "status", want: "Warning: owner inventory refresh: owner host ID: invalid owner host ID (expected a safe native identifier)", prepare: func(*Options) {
			fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "not valid\n", 0o600)
		}},
		{name: "host ID", args: "-Y local-owner/default status", want: `status: yard "local-owner/default" was not found in owner inventory`},
		{name: "host ID", args: "yards", want: "Warning: unknown owner inventory is unavailable: owner host ID: invalid owner host ID (expected a safe native identifier)"},
		{name: "yard config", args: "check --host", want: `discover local yards: load power context "named": $CONFIG/yards/named/config.env:1: SSH_PORT (scalar settings): invalid port value; must be in range 1..65535`, prepare: func(*Options) {
			fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "local-owner\n", 0o600)
			fixture.Write(filepath.Join(fixture.ConfigHome, "yards", "named", "config.env"), "SSH_PORT=none\n")
		}},
		{name: "yard config", args: "space", want: `space: load yard "named": yards/named/config.env:1: SSH_PORT (local scalar settings): invalid port value; must be in range 1..65535`},
		{name: "yard config", args: "security", want: "  [fail] yard network policy check is incomplete: yard named could not be checked: yards/named/config.env:1: SSH_PORT (local scalar settings): invalid port value; must be in range 1..65535 (next: correct the named configuration source, then run config validate)\n  [warn] live Incus project \"subyard\" not found; the yard contract was checked statically only; the host network policy was checked\nyard: security: security contract failed: 1 failure(s), 1 warning(s)"},
	})
}

func TestRemoteStatusRefusals(t *testing.T) {
	for _, state := range []struct{ name, selector, want string }{
		{"registered", "owner-a/default", "remote status: owner returned no RPC response"},
		{"legacy route", "remote", "remote status: owner returned no RPC response"},
	} {
		t.Run(state.name, func(t *testing.T) {
			fixture := sessionFixture(t, withCommands("ssh"))
			inventory := inventoryResult("owner-a", "default", "").Inventory
			bin, trust := hostAddSSHFixture(t, inventory)
			if err := (ownerinventory.Connections{Root: filepath.Join(fixture.DataHome, "owner-inventory")}).Register(
				ownerinventory.Connection{HostID: "owner-a", Destination: "owner-alias", Trust: &trust}, ownerinventory.Snapshot{FetchedAt: time.Now(), Inventory: inventory}); err != nil {
				t.Fatal(err)
			}
			registerRemoteYard(fixture)
			testkit.WriteFile(t, filepath.Join(bin, "response"), nil, 0o600)
			refusal{args: "-Y " + state.selector + " status", want: state.want}.expect(t, fixture, Options{Incus: sessionIncus("Running")})
		})
	}
}

func TestRemoteYardQueryRefusals(t *testing.T) {
	fixture := sessionFixture(t)
	registerRemoteYard(fixture)
	expectRefusals(t, fixture, Options{Incus: sessionIncus("Running")}, []refusal{
		{args: "-Y remote space", want: "space: remote yards are not supported"},
		{args: "-Y remote ssh-agent status", want: "ssh-agent must run on the yard's owner host, where the key and terminal are available"},
	})
}

func TestSessionRefusals(t *testing.T) {
	fixture := sessionFixture(t, withCommands("incus"))
	client := scriptedIncus(t, fixture)
	running := "yard-two,STOPPED\nyard,RUNNING\n"
	probed := func(client incusClient) func(*Options) {
		return func(options *Options) {
			client.prepare(options)
			options.Environment = append(append([]string(nil), fixture.Environment...), "SUBYARD_USAGE_REPAIR_HINT=synthetic repair")
		}
	}
	expectRefusals(t, fixture, Options{Incus: sessionIncus("Running")}, []refusal{
		{args: "logs -n", want: "logs: -n needs a positive number", usage: true},
		{args: "logs -n 0", want: "logs: -n needs a positive number", usage: true},
		{args: "logs --bogus", want: `logs: unknown option "--bogus"`, usage: true},
		{args: "logs one two", want: "logs: logs accepts at most one unit", usage: true},
		{name: "stopped", args: "logs", want: "logs: yard is not running", prepare: func(options *Options) { options.Incus = sessionIncus("Stopped") }},
		{name: "absent", args: "logs", want: `logs: instance "yard" is unavailable: instance not found`, prepare: func(options *Options) { options.Incus = &testkit.Incus{} }},
		{name: "child", args: "logs", want: "journal failed", code: 41, prepare: client("", "", "echo journal failed >&2; exit 41").prepare},
		{args: "shell --bogus", want: `prepare shell: unknown option "--bogus"`, usage: true},
		{args: "shell one two", want: "prepare shell: only one project may be selected", usage: true},
		{args: "shell ghost", want: `prepare shell: project "ghost" was not found`},
		{name: "prefix match only", args: "shell", want: "shell: yard is not running - start it: yard start", prepare: client("yard-two,RUNNING\n", "", "").prepare},
		{name: "prefix match only", args: "-Y named shell", want: "shell: yard is not running - start it: yard -Y named start", prepare: client("yard,RUNNING\n", "", "").prepare},
		{name: "child", args: "shell -- false", want: "child said no", code: 42, prepare: client(running, "", "echo child said no >&2; exit 42").prepare},
		{name: "stopped", args: "usage", want: "usage: yard is not running", prepare: client("yard,STOPPED\n", "", "").prepare},
		{name: "no ccusage", args: "usage", want: "usage: /usr/local/bin/ccusage is missing or not executable; repair with: yard init", prepare: client(running, "exit 1", "").prepare},
		{name: "no ccusage", args: "-Y named usage", want: "usage: /usr/local/bin/ccusage is missing or not executable; repair with: yard -Y named init", prepare: client("yard-named,RUNNING\n", "exit 1", "").prepare},
		{name: "hint", args: "usage", want: "usage: /usr/local/bin/ccusage is missing or not executable; repair with: synthetic repair", prepare: probed(client(running, "exit 1", ""))},
		{name: "child", args: "usage daily", want: "usage failed", code: 43, prepare: client(running, "", "echo usage failed >&2; exit 43").prepare},
	})
	// A child ended by a signal has no exit status of its own.
	options := Options{Incus: sessionIncus("Running")}
	client(running, "", "kill -9 $$").prepare(&options)
	if run := fixture.Run(options, "shell", "--", "true"); run.Code != -1 || run.Stdout+run.Stderr != "" {
		t.Fatalf("signalled child = %+v", run)
	}
}

type incusClient struct{ prepare func(*Options) }

// scriptedIncus answers the incus client's list, ccusage probe and other exec
// calls as the row asks.
func scriptedIncus(t *testing.T, fixture *cliFixture) func(list, probe, session string) incusClient {
	t.Helper()
	path := filepath.Join(fixture.Bin, "incus-replies")
	fixture.Exec().On(testkit.Match{Tool: "incus"}, testkit.Reply{Script: ". " + shellquote.Word(path) + "\n"})
	return func(list, probe, session string) incusClient {
		return incusClient{prepare: func(*Options) {
			testkit.WriteFile(t, path, []byte("case \"$*\" in\nlist*) printf %s "+shellquote.Word(list)+" ;;\n*'sh -eu -c'*) "+
				cmp.Or(probe, ":")+" ;;\n*) "+cmp.Or(session, ":")+" ;;\nesac\n"), 0o600)
		}}
	}
}

func TestSessionsWithoutIncusClient(t *testing.T) {
	fixture := sessionFixture(t)
	empty := testkit.TempDir(t)
	t.Setenv("PATH", empty)
	expectRefusals(t, fixture, Options{Incus: sessionIncus("Running")}, []refusal{
		{args: "logs", want: `run incus: exec: "incus": executable file not found in $PATH`},
		{args: "shell", want: "shell: yard is not running - start it: yard start"},
		{args: "usage", want: "usage: yard is not running"},
	})
}

// A session command hands its child the operator's streams, the working
// directory and the cancellation of the command.
func TestSessionChildStreamsAndCancellation(t *testing.T) {
	fixture := sessionFixture(t, withCommands("incus"))
	client := scriptedIncus(t, fixture)
	client("yard,RUNNING\n", "", `read -r line; printf '%s|%s\n' "$line" "$PWD"; echo problem >&2; exit 9`).prepare(nil)
	work := testkit.TempDir(t)
	run := fixture.Run(Options{Incus: sessionIncus("Running"), Stdin: strings.NewReader("typed\n"), WorkingDir: work}, "shell", "--", "cat")
	if run.Code != 9 || run.Stdout != "typed|"+work+"\n" || run.Stderr != "problem\n" {
		t.Fatalf("child run = %+v", run)
	}
	client("yard,RUNNING\n", "", `printf 'started\n'; while :; do read -r line || :; done`).prepare(nil)
	for _, arguments := range [][]string{{"logs", "-f"}, {"shell"}} {
		ctx, cancel := context.WithCancel(context.Background())
		started := &cancelOnWrite{cancel: cancel}
		var stderr bytes.Buffer
		program := fixture.New(Options{Arguments: arguments, Incus: sessionIncus("Running"), Stdout: started, Stderr: &stderr})
		code := program.Run(ctx)
		cancel()
		if code != -1 || started.output.String() != "started\n" || stderr.Len() != 0 {
			t.Fatalf("%q cancelled: code=%d stdout=%q stderr=%q", arguments, code, started.output.String(), stderr.String())
		}
	}
}

// cancelOnWrite cancels the command at its first output.
type cancelOnWrite struct {
	output bytes.Buffer
	cancel func()
}

func (writer *cancelOnWrite) Write(data []byte) (int, error) {
	defer writer.cancel()
	return writer.output.Write(data)
}

// observedIncus reports what the operator had already read when the yard was
// asked for an answer.
type observedIncus struct {
	*testkit.Incus
	output *bytes.Buffer
	seen   []string
}

func (incus *observedIncus) Exec(ctx context.Context, project, name string, request ports.InstanceExecRequest) (ports.InstanceExecResult, error) {
	incus.seen = append(incus.seen, incus.output.String())
	return incus.Incus.Exec(ctx, project, name, request)
}

func TestSpacePrintsEachYardAsItIsMeasured(t *testing.T) {
	fixture := sessionFixture(t)
	if err := os.MkdirAll(fixture.DataHome, 0o700); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	incus := &observedIncus{Incus: sessionIncus("Running"), output: &output}
	incus.Instances["subyard-named/yard-named"] = ports.InstanceInfo{Status: "Running"}
	program := fixture.New(Options{Arguments: []string{"space", "--refresh"}, Incus: incus, Executor: incus, Stdout: &output, Stderr: &output})
	code := program.Run(context.Background())
	header := "YARD             STATE            USED MEASURED\n"
	first := header + "yard: space: default: refresh: measure in-yard space: testkit Incus exec steps exhausted\n" +
		"default          RUNNING             — never\n"
	want := first + "yard: space: named: refresh: measure in-yard space: testkit Incus exec steps exhausted\n" +
		"named            RUNNING             — never\n"
	if code != 1 || output.String() != want || len(incus.seen) != 2 || incus.seen[0] != header || incus.seen[1] != first {
		t.Fatalf("code=%d output=%q seen=%q", code, output.String(), incus.seen)
	}
}

func TestPowerRefusals(t *testing.T) {
	fixture := newFixture(t)
	refused := &testkit.ScriptedAdapter{}
	options := Options{Incus: sessionIncus("Running"), NetworkPolicy: allowTestNetworkPolicy(), AdapterRunner: refused}
	changed := func(change func(*ports.InstanceInfo)) func(*Options) {
		return func(options *Options) {
			incus := sessionIncus("Running")
			options.Incus = incus
			changedAfterConsent(func() {
				instance := incus.Instances["subyard/yard"]
				config := map[string]string{}
				for key, value := range instance.Config {
					config[key] = value
				}
				instance.Config = config
				change(&instance)
				incus.Instances["subyard/yard"] = instance
			})(options)
		}
	}
	configured := func(status, key, value string) func(*Options) {
		return func(options *Options) {
			incus := sessionIncus(status)
			incus.Instances["subyard/yard"].Config[key] = value
			options.Incus = incus
		}
	}
	expectRefusals(t, fixture, options, []refusal{
		{args: "start --force", want: "prepare start: --force is only valid with stop", usage: true},
		{args: "start --bogus", want: `prepare start: unknown option "--bogus"`, usage: true},
		{args: "stop --bogus", want: `prepare stop: unknown option "--bogus"`, usage: true},
		{args: "stop now", want: `prepare stop: unknown option "now"`, usage: true},
		{name: "absent", args: "start", want: "prepare start: instance not found", prepare: func(options *Options) { options.Incus = &testkit.Incus{} }},
		{name: "absent", args: "stop", want: "prepare stop: instance not found", prepare: func(options *Options) { options.Incus = &testkit.Incus{} }},
		{name: "uninitialized", args: "start", want: "prepare start: yard default has not completed its first init; run yard -Y default init", prepare: configured("Stopped", "user.subyard.initialized", "false")},
		{name: "cpu weight", args: "start", want: "prepare start: native VM host CPU scheduling is unavailable", prepare: configured("Running", "user.subyard.vm_cpu_weight", "50")},
		{name: "no network policy", args: "start --yes", want: "start: Incus network policy adapter is unavailable", prepare: func(options *Options) { options.NetworkPolicy = nil }},
		{name: "declined", args: "stop", want: "operation declined", prepare: func(options *Options) { options.Prompt = &testkit.Prompt{Answers: []bool{false}} }},
		{name: "metadata after consent", args: "stop", want: "stop: operation plan is stale: lifecycle target metadata changed", prepare: changed(func(instance *ports.InstanceInfo) { instance.Config["user.subyard.bridge"] = "other" })},
		{name: "physical", args: "stop --yes", want: "stop: synthetic power failure", prepare: func(options *Options) {
			options.AdapterRunner = &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Err: errors.New("synthetic power failure"), Stderr: "adapter says why\n"}}}
		}},
		{name: "physical", args: "start --yes", want: "start: synthetic power failure", prepare: func(options *Options) {
			options.Incus = sessionIncus("Stopped")
			options.AdapterRunner = &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Err: errors.New("synthetic power failure"), Stderr: "adapter says why\n"}}}
		}},
		{name: "status", args: "stop --yes", want: "stop adapter returned failed ()", prepare: func(options *Options) {
			options.AdapterRunner = &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, Status: "failed"}}}}
		}},
	})
}

func TestSSHAgentRefusals(t *testing.T) {
	fixture := sessionFixture(t)
	expectRefusals(t, fixture, Options{Incus: sessionIncus("Running")}, []refusal{
		{args: "ssh-agent bogus", want: "ssh-agent: ssh-agent expects unlock, status or lock", usage: true},
		{args: "ssh-agent unlock --key", want: "ssh-agent: --key requires a value", usage: true},
		{args: "ssh-agent unlock --key -x --ttl 2h", want: "ssh-agent: --key requires one file path", usage: true},
		{args: "ssh-agent unlock --key key --ttl 0s", want: "ssh-agent: --ttl requires one whole-second duration between 1s and 2147483647s, for example 2h, 14d or 365d", usage: true},
		{args: "ssh-agent status lock", want: "ssh-agent: unexpected ssh-agent argument", usage: true},
		{args: "ssh-agent status --ttl 1h", want: "ssh-agent: unexpected option for ssh-agent status", usage: true},
		{args: "ssh-agent lock --json", want: "ssh-agent: unexpected option for ssh-agent lock", usage: true},
		{args: "ssh-agent unlock --key key --ttl 2h --yes", want: "ssh-agent unlock requires a terminal on the owner host for the key passphrase"},
	})
	directory := sshagentruntime.Directory(fixture.DataHome, "default")
	if err := os.MkdirAll(filepath.Dir(directory), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, directory, nil, 0o600)
	t.Cleanup(func() { _ = os.Remove(directory) })
	unsafe := "SSH agent runtime directory and parent must be owned by the operator with mode 0700"
	expectRefusals(t, fixture, Options{Incus: sessionIncus("Running")}, []refusal{
		{name: "broken grant", args: "ssh-agent status", want: "ssh-agent status: " + unsafe},
		{name: "broken grant", args: "ssh-agent lock", want: "ssh-agent lock: " + unsafe},
	})
}

// The unlock refusals behind the terminal check, in the order they are decided.
func TestSSHAgentUnlockRefusals(t *testing.T) {
	fixture := sessionFixture(t)
	key, canonical := filepath.Join(fixture.WorkingDir, "operator-key"), filepath.Join(fixture.DataHome, "ssh", "id_ed25519")
	keygen := func(path, passphrase string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", passphrase, "-f", path).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, output)
		}
	}
	running, stopped := sessionIncus("Running"), sessionIncus("Stopped")
	changing := sessionIncus("Running")
	for _, step := range []struct {
		name, want string
		incus      *testkit.Incus
		prompt     ports.Prompter
		prepare    func()
	}{
		{name: "absent key", want: "ssh-agent unlock: cannot read selected SSH key", incus: running},
		{name: "plain key", want: "ssh-agent unlock: selected SSH key must be an encrypted private key", incus: running, prepare: func() { testkit.WriteFile(t, key, []byte("plain"), 0o600) }},
		{name: "yard identity", want: "yard SSH transport requires reconciliation; run yard init first", incus: running, prepare: func() {
			if err := os.Remove(key); err != nil {
				t.Fatal(err)
			}
			keygen(key, "synthetic passphrase")
		}},
		{name: "stopped", want: "SSH access requires a running yard; run yard start first", incus: stopped, prepare: func() {
			keygen(canonical, "")
			fixture.Write(filepath.Join(fixture.Home, ".ssh", "subyard.config"), "Host yard\n    IdentityFile \""+canonical+"\"\n    IdentitiesOnly yes\n", 0o600)
		}},
		{name: "declined", want: "ssh-agent: operation declined", incus: running, prompt: &testkit.Prompt{Answers: []bool{false}}},
		{name: "yard changed", want: "ssh-agent unlock: operation plan is stale: SSH access yard state changed", incus: changing, prompt: changingPrompt{change: func() {
			instance := changing.Instances["subyard/yard"]
			instance.Status = "Stopped"
			changing.Instances["subyard/yard"] = instance
		}}},
		{name: "guest environment", want: "ssh-agent unlock: could not configure the yard SSH-agent environment", incus: running, prompt: &testkit.Prompt{Answers: []bool{true}}},
		{name: "key changed", want: "ssh-agent unlock: operation plan is stale: selected owner-local key identity changed", incus: running, prompt: changingPrompt{change: func() {
			testkit.WriteFile(t, key, []byte("other"), 0o600)
		}}},
	} {
		t.Run(step.name, func(t *testing.T) {
			if step.prepare != nil {
				step.prepare()
			}
			var stderr bytes.Buffer
			program := fixture.New(Options{Arguments: strings.Fields("ssh-agent unlock --key operator-key --ttl 2h"), Incus: step.incus, Executor: step.incus, Prompt: step.prompt, Stderr: &stderr})
			program.operatorTerminal = func() bool { return true }
			if code := program.Run(context.Background()); code != 1 || stderr.String() != "yard: "+step.want+"\n" {
				t.Fatalf("code=%d stderr=%q", code, stderr.String())
			}
		})
	}
}

// The operator reads a result line for each completed power change.
func TestPowerResultLines(t *testing.T) {
	fixture := newFixture(t)
	for _, test := range []struct{ name, status, desired, args, result string }{
		{"stop", "Running", "running", "stop --yes", "adapter note\n  [ ok ] yard stopped (desired=stopped)\n"},
		{"start", "Stopped", "stopped", "start --yes", "adapter note\n  [ ok ] yard started (desired=running)\n"},
		{"already stopped", "Stopped", "stopped", "stop --yes", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			incus := sessionIncus(test.status)
			incus.Instances["subyard/yard"].Config["user.subyard.desired_power"] = test.desired
			runner := &testkit.ScriptedAdapter{Steps: []testkit.AdapterStep{{Result: domain.AdapterResult{Schema: 1, Status: "ok"}, Stderr: "adapter note", Apply: func(request domain.AdapterRequest) {
				instance := incus.Instances["subyard/yard"]
				instance.Status = map[string]string{"start": "Running", "stop": "Stopped"}[request.Action]
				incus.Instances["subyard/yard"] = instance
			}}}}
			run := fixture.Run(Options{Incus: incus, Executor: incus, NetworkPolicy: allowTestNetworkPolicy(), AdapterRunner: runner}, strings.Fields(test.args)...)
			_, result, found := strings.Cut(run.Stdout+run.Stderr, "before desired power commit\n")
			if run.Code != 0 || !found || result != test.result {
				t.Fatalf("run = %+v", run)
			}
			if desired := incus.Instances["subyard/yard"].Config["user.subyard.desired_power"]; desired != map[bool]string{true: "running", false: "stopped"}[test.name == "start"] {
				t.Fatalf("desired power = %s", desired)
			}
		})
	}
}
