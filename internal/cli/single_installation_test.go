package cli

import (
	"bytes"
	"context"
	"errors"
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
