package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
// whose Incus holds another installation's projects. Planning may not have
// socket access yet: a failed read there names no owner, and the Incus stage
// and the strict repeat after it decide. strict fails closed on a read error.
func (cli *CLI) checkSingleInstallation(ctx context.Context, loaded config.Loaded, strict bool) error {
	if loaded.Context.AccessKind == domain.AccessRemote {
		return nil
	}
	native, _ := cli.statusPorts()
	self := ports.InstallationOwner{UID: strconv.Itoa(os.Getuid()), DataHome: loaded.Context.Paths.DataHome, ConfigHome: loaded.Context.Paths.ConfigHome}
	return singleInstallationRefusal(ctx, native, self, strict)
}

func singleInstallationRefusal(ctx context.Context, native any, self ports.InstallationOwner, strict bool) error {
	reader, ok := native.(ports.InstallationProjectReader)
	if !ok || ports.LocalInstallationAbsent(native) {
		return nil
	}
	projects, err := reader.InstallationProjects(ctx)
	if err != nil {
		if strict {
			return fmt.Errorf("check for another Subyard installation on this host: %w", err)
		}
		return nil
	}
	return application.SingleInstallationRefusal(self, projects, canonicalInstallationRoot, installationUserName)
}

// canonicalInstallationRoot resolves a root as realpath -m does: the longest
// existing prefix through its symlinks, then the missing tail. Shell stages
// see resolved roots while markers record the cleaned configured value, so
// both sides compare resolved. An unresolvable prefix keeps the cleaned path.
func canonicalInstallationRoot(path string) string {
	path = filepath.Clean(path)
	prefix, tail := path, ""
	for {
		resolved, err := filepath.EvalSymlinks(prefix)
		if err == nil {
			return filepath.Join(resolved, tail)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return path
		}
		parent := filepath.Dir(prefix)
		if parent == prefix {
			return path
		}
		tail = filepath.Join(filepath.Base(prefix), tail)
		prefix = parent
	}
}

func installationUserName(uid string) string {
	account, err := user.LookupId(uid)
	if err != nil {
		return ""
	}
	return account.Username
}

// RunSingleInstallationCheck answers installers before any repository
// exists: DATA_HOME CONFIG_HOME are the roots being installed and OPERATOR_UID
// defaults to the caller (root passes the operator's). It prints the
// capability first, so an installer can tell an older engine apart; an Incus
// that cannot be read passes, and init repeats the check strictly.
func RunSingleInstallationCheck(ctx context.Context, arguments []string, stdout, stderr io.Writer) int {
	if _, err := fmt.Fprintln(stdout, singleInstallationCapability); err != nil {
		return 2
	}
	if len(arguments) != 2 && len(arguments) != 3 {
		fmt.Fprintf(stderr, "usage: %s DATA_HOME CONFIG_HOME [OPERATOR_UID]\n", SingleInstallationVerb)
		return 2
	}
	for _, path := range arguments[:2] {
		if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
			fmt.Fprintf(stderr, "%s: installation roots must be absolute non-root paths\n", SingleInstallationVerb)
			return 2
		}
	}
	self := ports.InstallationOwner{UID: strconv.Itoa(os.Getuid()), DataHome: arguments[0], ConfigHome: arguments[1]}
	if len(arguments) == 3 {
		if _, err := strconv.ParseUint(arguments[2], 10, 32); err != nil {
			fmt.Fprintf(stderr, "%s: invalid operator UID\n", SingleInstallationVerb)
			return 2
		}
		self.UID = arguments[2]
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	native := incusclient.New(os.Getenv("SUBYARD_INCUS_SOCKET"), "projects")
	if err := singleInstallationRefusal(ctx, native, self, false); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	return 0
}
