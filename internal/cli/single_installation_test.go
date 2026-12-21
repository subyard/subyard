package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/testkit"
)

// installationProjectsIncus lists installation projects once access exists.
type installationProjectsIncus struct {
	*grantedIncus
	projects []ports.InstallationProject
}

func (native *installationProjectsIncus) InstallationProjects(context.Context) ([]ports.InstallationProject, error) {
	if !native.granted {
		return nil, fmt.Errorf("read installation projects: %w: %w", domain.ErrIncusAccessDenied, os.ErrPermission)
	}
	return native.projects, nil
}

var foreignInstallation = ports.InstallationProject{Project: "subyard-default", Owner: ports.InstallationOwner{
	UID: "4242", DataHome: "/home/other/.subyard", ConfigHome: "/home/other/.config/subyard",
}}

func runSingleInstallationInit(t *testing.T, native *installationProjectsIncus, platform *grantingInitPlatform) (int, string) {
	t.Helper()
	cliFixture, root, environment, _ := newMigrateCLIFixture(t, false)
	platform.native = native.grantedIncus
	var output bytes.Buffer
	program := cliFixture.New(Options{RepositoryRoot: root, Program: "yard", Arguments: []string{"init", "--yes"}, Environment: environment,
		Stdout: &output, Stderr: &output, InitPlatform: platform, Incus: native, Executor: native})
	return program.Run(context.Background()), output.String()
}

// A second installation's first init is refused before any stage and names
// the installation that already uses this host's Incus.
func TestFirstInitRefusesAnotherInstallationOnTheHost(t *testing.T) {
	native := &installationProjectsIncus{grantedIncus: &grantedIncus{Incus: &testkit.Incus{}, granted: true},
		projects: []ports.InstallationProject{foreignInstallation}}
	platform := &grantingInitPlatform{initPlatformFixture: newInitPlatformFixture()}
	code, output := runSingleInstallationInit(t, native, platform)
	if code == 0 || !strings.Contains(output, "another Subyard installation uses this host's Incus: uid 4242, data home /home/other/.subyard, config home /home/other/.config/subyard; projects subyard-default") ||
		!strings.Contains(output, "yard teardown --full") {
		t.Fatalf("init = %d, want a refusal naming the other installation:\n%s", code, output)
	}
	if len(platform.applied) != 0 {
		t.Fatalf("init applied %v before refusing", platform.applied)
	}
}

// A user without Incus access is refused after the Incus stage grants it and
// before any other stage or yard write.
func TestColdFirstInitRefusesAnotherInstallationAfterAccessGrant(t *testing.T) {
	native := &installationProjectsIncus{grantedIncus: &grantedIncus{Incus: &testkit.Incus{}},
		projects: []ports.InstallationProject{foreignInstallation}}
	platform := &grantingInitPlatform{initPlatformFixture: newInitPlatformFixture()}
	platform.converged[ports.ReconcileStageIncus] = false
	code, output := runSingleInstallationInit(t, native, platform)
	if code == 0 || !native.granted || !strings.Contains(output, "another Subyard installation uses this host's Incus") {
		t.Fatalf("init = %d granted=%t, want a refusal after the access grant:\n%s", code, native.granted, output)
	}
	if !slices.Equal(platform.applied, []ports.ReconcileStageID{ports.ReconcileStageIncus}) {
		t.Fatalf("init applied %v, want only the Incus stage", platform.applied)
	}
}

// An installation that already owns a project is not new: its init passes
// even where another installation's projects exist.
func TestInitOfAnExistingInstallationIgnoresOtherInstallations(t *testing.T) {
	native := &installationProjectsIncus{grantedIncus: &grantedIncus{Incus: &testkit.Incus{}, granted: true}}
	platform := &grantingInitPlatform{initPlatformFixture: newInitPlatformFixture()}
	cliFixture, root, environment, _ := newMigrateCLIFixture(t, false)
	platform.native = native.grantedIncus
	native.projects = []ports.InstallationProject{foreignInstallation, {Project: "subyard-own", Owner: ports.InstallationOwner{
		UID: strconv.Itoa(os.Getuid()), DataHome: environmentValue(environment, "SUBYARD_HOME") + "/", ConfigHome: environmentValue(environment, "SUBYARD_CONFIG_HOME"),
	}}}
	var output bytes.Buffer
	program := cliFixture.New(Options{RepositoryRoot: root, Program: "yard", Arguments: []string{"init", "--yes"}, Environment: environment,
		Stdout: &output, Stderr: &output, InitPlatform: platform, Incus: native, Executor: native})
	if code := program.Run(context.Background()); code != 0 || strings.Contains(output.String(), "another Subyard installation") {
		t.Fatalf("init = %d, want the existing installation to pass:\n%s", code, output.String())
	}
}
