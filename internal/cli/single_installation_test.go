package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
)

// installationProjectsIncus lists installation projects once access exists.
type installationProjectsIncus struct {
	*grantedIncus
	projects []ports.InstallationProject
	readErr  error
}

func (native *installationProjectsIncus) InstallationProjects(context.Context) ([]ports.InstallationProject, error) {
	if !native.granted {
		return nil, fmt.Errorf("read installation projects: %w: %w", domain.ErrIncusAccessDenied, os.ErrPermission)
	}
	return native.projects, native.readErr
}

var foreignInstallation = ports.InstallationProject{Project: "subyard-default", Owner: ports.InstallationOwner{
	UID: "4242", DataHome: "/home/other/.subyard", ConfigHome: "/home/other/.config/subyard",
}}

// runSingleInstallationInit runs init against installation projects that the
// caller derives from the fixture environment. Without access, the Incus
// stage grants it.
func runSingleInstallationInit(t *testing.T, granted bool, readErr error, projects func(environment []string) []ports.InstallationProject) (int, string, *grantingInitPlatform, *installationProjectsIncus) {
	t.Helper()
	cliFixture, root, environment, _ := newMigrateCLIFixture(t, false)
	native := &installationProjectsIncus{grantedIncus: &grantedIncus{Incus: &testkit.Incus{}, granted: granted},
		projects: projects(environment), readErr: readErr}
	platform := &grantingInitPlatform{initPlatformFixture: newInitPlatformFixture(), native: native.grantedIncus}
	platform.converged[ports.ReconcileStageIncus] = granted
	var output bytes.Buffer
	program := cliFixture.New(Options{RepositoryRoot: root, Program: "yard", Arguments: []string{"init", "--yes"}, Environment: environment,
		Stdout: &output, Stderr: &output, InitPlatform: platform, Incus: native, Executor: native})
	return program.Run(context.Background()), output.String(), platform, native
}

func onlyForeignInstallation([]string) []ports.InstallationProject {
	return []ports.InstallationProject{foreignInstallation}
}

// A second installation's first init is refused before any stage and names
// the installation that already uses this host's Incus.
func TestFirstInitRefusesAnotherInstallationOnTheHost(t *testing.T) {
	code, output, platform, _ := runSingleInstallationInit(t, true, nil, onlyForeignInstallation)
	if code == 0 || !strings.Contains(output, "another Subyard installation uses this host's Incus: uid 4242, data home /home/other/.subyard, config home /home/other/.config/subyard; projects subyard-default") ||
		!strings.Contains(output, "SUBYARD_HOME=/home/other/.subyard SUBYARD_CONFIG_HOME=/home/other/.config/subyard yard teardown --full") ||
		!strings.Contains(output, "incus project delete subyard-default") {
		t.Fatalf("init = %d, want a refusal naming the other installation:\n%s", code, output)
	}
	if len(platform.applied) != 0 {
		t.Fatalf("init applied %v before refusing", platform.applied)
	}
}

// The repeat after the Incus stage is the backstop for an operator who could
// not read Incus while planning; tests/install-incus-data-home.sh covers the
// stage's own refusal before its first host change.
func TestColdFirstInitRefusesAnotherInstallationAfterAccessGrant(t *testing.T) {
	code, output, platform, native := runSingleInstallationInit(t, false, nil, onlyForeignInstallation)
	if code == 0 || !native.granted || !strings.Contains(output, "another Subyard installation uses this host's Incus") {
		t.Fatalf("init = %d granted=%t, want a refusal after the access grant:\n%s", code, native.granted, output)
	}
	if !slices.Equal(platform.applied, []ports.ReconcileStageID{ports.ReconcileStageIncus}) {
		t.Fatalf("init applied %v, want only the Incus stage", platform.applied)
	}
}

// The owner check precedes the argument error, and arguments that init cannot
// read get none of a cold host's leniency.
func TestInitPlanChecksTheOwnerBeforeItsArguments(t *testing.T) {
	for _, test := range []struct {
		granted bool
		want    string
	}{{false, domain.ErrIncusAccessDenied.Error()}, {true, `unknown option "--bogus"`}} {
		cliFixture, root, environment, _ := newMigrateCLIFixture(t, false)
		native := &installationProjectsIncus{grantedIncus: &grantedIncus{Incus: &testkit.Incus{}, granted: test.granted}}
		program := cliFixture.New(Options{RepositoryRoot: root, Program: "yard", Environment: environment,
			InitPlatform: newInitPlatformFixture(), Incus: native, Executor: native})
		loaded, err := program.loadContext("default")
		if err != nil {
			t.Fatal(err)
		}
		handler := &rpcHandler{cli: program, loaded: loaded}
		defer handler.closePlans()
		_, err = handler.Handle(context.Background(), rpc.Call{Method: rpc.MethodOperationPlan, OperationID: "bogus", Params: json.RawMessage(`{"command":"init","arguments":["--bogus"]}`)}, nil)
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("granted=%t: init plan = %v, want %q", test.granted, err, test.want)
		}
	}
}

// Once the Incus stage granted access, an unreadable project list fails closed.
func TestInitFailsClosedWhenTheInstallationCheckCannotReadAfterAccessGrant(t *testing.T) {
	code, output, platform, _ := runSingleInstallationInit(t, false, errors.New("projects unavailable"), onlyForeignInstallation)
	if code == 0 || !strings.Contains(output, "check for another Subyard installation on this host: projects unavailable") {
		t.Fatalf("init = %d, want a closed failure:\n%s", code, output)
	}
	if !slices.Equal(platform.applied, []ports.ReconcileStageID{ports.ReconcileStageIncus}) {
		t.Fatalf("init applied %v, want only the Incus stage", platform.applied)
	}
}

// An installation that already owns a project is not new: its init passes
// even where another installation's projects exist.
func TestInitOfAnExistingInstallationIgnoresOtherInstallations(t *testing.T) {
	code, output, _, _ := runSingleInstallationInit(t, true, nil, func(environment []string) []ports.InstallationProject {
		return []ports.InstallationProject{foreignInstallation, {Project: "subyard-own", Owner: ports.InstallationOwner{
			UID: strconv.Itoa(os.Getuid()), DataHome: environmentValue(environment, "SUBYARD_HOME") + "/", ConfigHome: environmentValue(environment, "SUBYARD_CONFIG_HOME"),
		}}}
	})
	if code != 0 || strings.Contains(output, "another Subyard installation") {
		t.Fatalf("init = %d, want the existing installation to pass:\n%s", code, output)
	}
}

type installationProjectsReader []ports.InstallationProject

func (projects installationProjectsReader) InstallationProjects(context.Context) ([]ports.InstallationProject, error) {
	return projects, nil
}

// Shell stages pass symlink-resolved roots while markers record the configured
// path; either side may name the ancestor link and the data home may not exist.
func TestSingleInstallationComparesRootsThroughSymlinkedAncestors(t *testing.T) {
	root := testkit.TempDir(t)
	real := filepath.Join(root, "var-home", "dev")
	if err := os.MkdirAll(filepath.Join(real, ".config", "subyard"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "var-home"), filepath.Join(root, "home")); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(root, "home", "dev")
	owner := func(home string) ports.InstallationOwner {
		return ports.InstallationOwner{UID: "1000", DataHome: filepath.Join(home, ".subyard"), ConfigHome: filepath.Join(home, ".config", "subyard")}
	}
	foreign := ports.InstallationProject{Project: "subyard-ann", Owner: ports.InstallationOwner{UID: "1001", DataHome: "/home/ann/.subyard"}}
	for _, test := range []struct{ name, recorded, self string }{
		{"marker through the link", linked, real},
		{"stage through the link", real, linked},
	} {
		t.Run(test.name, func(t *testing.T) {
			projects := installationProjectsReader{foreign, {Project: "subyard-default", Owner: owner(test.recorded)}}
			if err := singleInstallationRefusal(context.Background(), projects, owner(test.self), true); err != nil {
				t.Fatalf("own installation refused: %v", err)
			}
		})
	}
	err := singleInstallationRefusal(context.Background(), installationProjectsReader{foreign}, owner(linked), true)
	if err == nil || !strings.Contains(err.Error(), "SUBYARD_HOME=/home/ann/.subyard yard teardown --full") {
		t.Fatalf("refusal = %v, want the recorded root in its remedy", err)
	}
}
