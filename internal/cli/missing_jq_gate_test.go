package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// On a set-up host without jq the gate reads the answer that this release's own
// owner gives. A missing package is no state of the release: init must get
// through and install it. Whoever removes a yard is not told to set it up.
func TestReleaseGateAdmitsCommandsOnAHostWithoutJQ(t *testing.T) {
	scenario := newYardFailureScenario(t, true, true, "default")
	fixture := scenario.fixture
	root := fixture.cli.options.RepositoryRoot
	testkit.WriteFile(t, scenario.runtime.state("default"), []byte(strings.Repeat("b", 64)), 0o600)
	handler := filepath.Join(root, "config/profiles/sample/runtime.sh")
	body := strings.TrimPrefix(string(mustReadConfigFixture(t, handler)), "#!/bin/sh\n")
	testkit.WriteFile(t, handler, []byte("#!/bin/sh\njq -n 1 >/dev/null || exit\n"+body), 0o700)

	answer := filepath.Join(root, "owner-answer.json")
	sealCurrentEngine(t, fixture.configApplyRepairFixture, `#!/bin/sh
if [ "$1" = --version ]; then echo 'yard-engine 1.2.3'; exit; fi
[ "$1" = _release-transition ] && exec cat '`+answer+"'\nexit 64\n")
	request, _ := repairRequest(t, fixture)
	scenario.request.ArtifactDigest = request.ArtifactDigest

	options := fixture.cli.options
	options.Environment = append(options.Environment, "PATH="+pathWithoutJQ(t))
	scenario.fixture.cli.options = options
	response, err := json.Marshal(scenario.invoke(t, releasetransition.ProcessInspect, nil))
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, answer, response, 0o600)

	options.InitPlatform = newInitPlatformFixture()
	run := func(arguments ...string) string {
		var output bytes.Buffer
		options.Arguments, options.Stdout, options.Stderr = append([]string{"-Y", "default"}, arguments...), &output, &output
		mustNew(t, options).Run(context.Background())
		return output.String()
	}
	for _, arguments := range [][]string{{"init", "--yes"}, {"stop"}, {"teardown"}} {
		output := run(arguments...)
		if strings.Contains(output, mutationGateRefusalPrefix) {
			t.Errorf("yard %s stopped at the release gate: %s\nowner: %s", arguments[0], output, response)
		}
		refused := strings.Contains(output, "not installed on this host: jq; run sudo apt-get install jq, then repeat the command")
		if refused != (arguments[0] == "teardown") {
			t.Errorf("yard %s refused for jq = %t: %s", arguments[0], refused, output)
		}
	}
}

// A handler that fails without jq is refused with the command that installs it;
// one that needs no jq works, and its own usage error stays its own.
func TestResourcePlanOnAHostWithoutJQ(t *testing.T) {
	fixture, _ := newResourceExactFixture(t)
	nativeInstallationFixture(t, fixture.Environment)
	program := fixture.New(Options{Environment: append(fixture.Environment, "PATH="+pathWithoutJQ(t))})
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	definition, _ := program.resources.Lookup("demo")
	for body, want := range map[string]string{
		"jq -n 1":                "not installed on this host: jq; run sudo apt-get install jq, then repeat the command",
		"echo '{}'":              "",
		"echo usage >&2; exit 2": "usage",
	} {
		testkit.WriteFile(t, definition.HandlerPath(), []byte("#!/bin/sh\n"+body+"\n"), 0o700)
		_, err := program.prepareResource(context.Background(), loaded, definition, []string{"view"})
		if (err == nil) != (want == "") || err != nil && (!strings.Contains(err.Error(), want) || want == "usage" && strings.Contains(err.Error(), "jq")) {
			t.Errorf("handler %q: %v", body, err)
		}
	}
}

// pathWithoutJQ is the PATH of this host without jq.
func pathWithoutJQ(t *testing.T) string {
	t.Helper()
	bin := testkit.TempDir(t)
	for _, directory := range filepath.SplitList(os.Getenv("PATH")) {
		entries, _ := os.ReadDir(directory)
		for _, entry := range entries {
			if entry.Name() != "jq" {
				_ = os.Symlink(filepath.Join(directory, entry.Name()), filepath.Join(bin, entry.Name()))
			}
		}
	}
	return bin
}
