package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/incusclient"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// SingleInstallationVerb is the installer's pre-consent check of the verified engine.
const SingleInstallationVerb = "_single-installation"

const singleInstallationCapability = "single-installation-v1"

// checkSingleInstallation refuses the first init of an installation on a host
// whose Incus holds another installation's projects. A read that fails cannot
// name an owner; init reports its own Incus access refusal, and a cold first
// init repeats this check after its Incus stage grants access.
func (cli *CLI) checkSingleInstallation(ctx context.Context, loaded config.Loaded) error {
	if loaded.Context.AccessKind == domain.AccessRemote {
		return nil
	}
	native, _ := cli.statusPorts()
	return singleInstallationRefusal(ctx, native, loaded.Context.Paths.DataHome, loaded.Context.Paths.ConfigHome)
}

func singleInstallationRefusal(ctx context.Context, native any, dataHome, configHome string) error {
	reader, ok := native.(ports.InstallationProjectReader)
	if !ok || ports.LocalInstallationAbsent(native) {
		return nil
	}
	projects, err := reader.InstallationProjects(ctx)
	if err != nil {
		return nil
	}
	self := ports.InstallationOwner{UID: strconv.Itoa(os.Getuid()), DataHome: dataHome, ConfigHome: configHome}
	return application.SingleInstallationRefusal(self, projects, installationUserName)
}

func installationUserName(uid string) string {
	account, err := user.LookupId(uid)
	if err != nil {
		return ""
	}
	return account.Username
}

// RunSingleInstallationCheck answers the installer before any repository
// exists: DATA_HOME CONFIG_HOME are the roots it is about to install. It
// prints the capability first, so an installer can tell an older engine apart;
// an Incus that cannot be read passes.
func RunSingleInstallationCheck(ctx context.Context, arguments []string, stdout, stderr io.Writer) int {
	if _, err := fmt.Fprintln(stdout, singleInstallationCapability); err != nil {
		return 2
	}
	if len(arguments) != 2 {
		fmt.Fprintf(stderr, "usage: %s DATA_HOME CONFIG_HOME\n", SingleInstallationVerb)
		return 2
	}
	for _, path := range arguments {
		if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
			fmt.Fprintf(stderr, "%s: installation roots must be absolute non-root paths\n", SingleInstallationVerb)
			return 2
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	native := incusclient.New(os.Getenv("SUBYARD_INCUS_SOCKET"), "projects")
	if err := singleInstallationRefusal(ctx, native, arguments[0], arguments[1]); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	return 0
}
