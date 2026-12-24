package cli

import (
	"flag"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

// The golden Run matrix characterizes CLI.Run per command variant: exit code,
// stdout and stderr bytes, prompts, effects through the fakes (adapter
// requests, external tools, fake Incus calls and nested commands, each in
// call order, then files created, changed or removed below the fixture) and
// audit records. Each prompt and adapter request carries a mark of how many
// effects every other recorder held at that moment, which pins their
// interleaving, such as the release gate verdict against the audit. A refactor that keeps behavior leaves every golden file
// unchanged; an intended change rewrites them with
//
//	go test ./internal/cli -run TestGolden -update
//
// and the diff of testdata/ shows the behavior change for review.
var updateGolden = flag.Bool("update", false, "rewrite the golden files in testdata/run and testdata/rpc")

// goldenRunShapes lists one command variant per line: an optional [world],
// then the arguments. Groups follow the first command token. Lines marked
// C2-QUIRK pin flag parsing that disagrees between the option parser and
// later raw-argument checks; a separate bug task fixes them, and that fix
// rewrites their goldens.
const goldenRunShapes = `
# global
-
--help
-l
frobnicate
-Y
@ghost status
-Y default version
--yes version
check
check --json
check --bogus
security --help
security
[incus] security
network --help
network status
network status --json
network link a b
network bogus
[incus] network status
init --help
init
init --yes
init --configs
init --reset
init --profile ghost
init --continue-legacy
init --adopt
init --bogus
[incus] init --yes
[incus] init --configs --yes
start --help
start
[incus] start --yes
[incus-stopped] start --yes
status
status --all
status --refresh
status --bogus
-Y default status
[incus] status
[incus] -Y default status
space
space --refresh
[incus] space --refresh
cleanup --help
cleanup --bogus
cleanup
cleanup --soft
cleanup --hard
cleanup --soft --hard
[incus] cleanup --soft --yes
logs --help
logs --audit
logs --updates
logs --rpc
logs -n 5
[incus] logs -n 5
usage --help
usage
[incus] usage
keys --help
keys list
keys status
keys bogus
keys sync --bogus
keys add
access --help
access list
access add --key broken --label two_words!
access revoke
ssh-agent --help
ssh-agent status
ssh-agent status --json
ssh-agent lock
ssh-agent unlock
shell --help
shell
shell --root
[incus] shell
provision --help
provision -l
provision ghost
provision github
provision
[incus] provision --yes
service --help
service register svc
service bogus
test-vms --help
test-vms status
test-vms status --json
test-vms logs
test-vms refresh
stop --help
stop
stop --force
[incus] stop
[incus] stop --yes
[incus] stop --force --yes
[incus-stopped] stop --yes
teardown --help
teardown
teardown --keep-data
teardown --reset-config
teardown --full
teardown --keep-data --full
[existing-audit] teardown --full
[existing-audit] teardown --keep-data --full
[incus] teardown --yes
sync --help
sync --bogus
sync
[incus] sync --yes
bind --help
bind /nonexistent
clone --help
clone
clone https://example.invalid/repo.git
list
list --live
code --help
code ghost
codex --help
codex export --check
codex open
codex export --config --check
codex export --config
codex export --config /one --config /two
codex export open
codex bogus
codex
[incus] codex export --check
export --help
export ghost
remove --help
remove ghost
remove --soft ghost
up --help
up ghost
down ghost
info ghost
yards
yards --json
yards --verbose
[incus] yards
rename --help
rename newname --check
rename
host --help
host list
host add
host bogus
remote --help
remote list
remote add rem dev@example.invalid
remote remove ghost
update --help
update --check
update --check --json
update --version 9.9.9 --check
update --version --check
update --version 9.9.9
update --rollback
update --offline
update --force
update
migrate --help
migrate --bogus
migrate --check
migrate --check --json
migrate
version
version --help
version --bogus
integration --help
integration status
integration status --json
integration enable codex
integration disable codex
[incus] integration enable codex --yes
profile --help
profile list
profile list --json
profile status ghost
profile enable ghost
profile disable ghost
profile setup ghost
config --help
config fields
config show
config paths
config validate
config status
config set GIT_USER_NAME Fixture
config set --scope host GIT_USER_NAME Fixture
config set --scope yard --local SSH_PORT 2224
config set --scope yard --local SSH_PORT 2224 --yes
config set --scope yard --git SSH_PORT 2224
config unset GIT_USER_NAME
config unset --scope host GIT_USER_NAME
config import
config edit
config apply --check
config apply
config sync --check
config repair-alias
config reduce-selection
config repair-registration
config bogus
help
rpc
svc
_info
_authorize
_state
_project-state
_migrate paths
_migrate check
_release-transition
_vm-start-policy
_keys-exchange
_keys-auto-sync
_keys-init
# The release gate with the named yard pending: it admits only that yard's
# repair commands, while the default yard stays open.
[yard-pending] -Y named shell
[yard-pending] -Y default shell
[yard-pending] -Y named ssh-agent status
[yard-pending] -Y named ssh-agent lock
[yard-pending] -Y named cleanup --soft --yes
[yard-pending] -Y named cleanup --hard --yes
[yard-pending] -Y named init --yes
[yard-pending] -Y named init --reset --yes
[yard-pending] -Y named teardown --yes
[yard-pending] -Y default provision --yes
[yard-pending] -Y named config set --scope yard --local SSH_PORT 2230 --yes
[yard-pending] -Y named config set --scope yard SSH_PORT 2230 --yes
[yard-pending] -Y named update --check
[yard-pending] -Y named update --yes
[yard-pending] -Y named provision --yes
[yard-pending] -Y named stop
[yard-pending] -Y default stop --yes
`

type runShape struct {
	world string
	args  []string
}

// group names the golden file of a shape: its command, after global options.
func (shape runShape) group() string {
	for index := 0; index < len(shape.args); index++ {
		switch argument := shape.args[index]; {
		case argument == "-Y" || argument == "--yard":
			index++
		case strings.HasPrefix(argument, "@") || argument == "--yes" || argument == "-y":
		case strings.HasPrefix(argument, "-"):
			return "global"
		default:
			return argument
		}
	}
	return "global"
}

func (shape runShape) header() string {
	header := "=== "
	if shape.world != "" {
		header += "[" + shape.world + "] "
	}
	return header + strings.Join(shape.args, " ")
}

func parseRunShapes(t *testing.T) []runShape {
	t.Helper()
	var shapes []runShape
	seen := map[string]bool{}
	for _, line := range strings.Split(goldenRunShapes, "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		shape := runShape{}
		if strings.HasPrefix(fields[0], "[") {
			shape.world, fields = strings.Trim(fields[0], "[]"), fields[1:]
		}
		if len(fields) != 1 || fields[0] != "-" {
			shape.args = fields
		}
		if seen[shape.header()] {
			t.Fatalf("duplicate golden shape %q", line)
		}
		seen[shape.header()] = true
		shapes = append(shapes, shape)
	}
	return shapes
}

func TestGoldenRunMatrix(t *testing.T) {
	skipOnIncusHost(t)
	groups := map[string][]runShape{}
	var order []string
	for _, shape := range parseRunShapes(t) {
		if _, ok := groups[shape.group()]; !ok {
			order = append(order, shape.group())
		}
		groups[shape.group()] = append(groups[shape.group()], shape)
	}
	for _, group := range order {
		t.Run(group, func(t *testing.T) {
			var got []string
			for _, shape := range groups[group] {
				got = append(got, shape.header()+"\n"+runGoldenShape(t, shape))
			}
			compareGolden(t, filepath.Join("testdata", "run", group+".golden"), got)
		})
	}
}

// skipOnIncusHost skips on a host with the Incus administrator group: the
// lifecycle network check reads the host lock it guards, which the goldens
// record as absent.
func skipOnIncusHost(t *testing.T) {
	t.Helper()
	if _, err := user.LookupGroup("incus-admin"); err == nil {
		t.Skip("the golden world assumes a host without the incus-admin group")
	}
}

// compareGolden compares sections, each starting with its "=== " header line,
// with the golden file, or rewrites it under -update.
func compareGolden(t *testing.T, path string, sections []string) {
	t.Helper()
	got := strings.Join(sections, "\n")
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		testkit.WriteFile(t, path, []byte(got), 0o644)
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v; rewrite the goldens with -update", err)
	}
	if string(raw) == got {
		return
	}
	want := map[string]string{}
	for _, section := range strings.Split("\n"+string(raw), "\n=== ")[1:] {
		header, _, _ := strings.Cut(section, "\n")
		want[header] = "=== " + section
	}
	for _, section := range sections {
		header, _, _ := strings.Cut(strings.TrimPrefix(section, "=== "), "\n")
		if previous, ok := want[header]; !ok {
			t.Errorf("%s: new shape %q has no golden", path, header)
		} else if strings.TrimSuffix(previous, "\n") != strings.TrimSuffix(section, "\n") {
			t.Errorf("%s: shape %q differs:\n--- want\n%s\n--- got\n%s", path, header, previous, section)
		}
		delete(want, header)
	}
	for header := range want {
		t.Errorf("%s: golden shape %q is no longer run", path, header)
	}
	if !t.Failed() {
		t.Errorf("%s: section separators differ; rewrite the goldens with -update", path)
	}
}
