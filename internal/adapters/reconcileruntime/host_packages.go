package reconcileruntime

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/operatoraccess"
)

// MissingHostToolError reports a host that lacks jq, which installed scripts
// and profile handlers need. Only an Incus stage that installs it may continue.
type MissingHostToolError struct{}

func (*MissingHostToolError) Error() string {
	return "the package jq is not installed on this host; install it with: sudo apt-get install jq"
}

func (*MissingHostToolError) ActivationDiagnostic() (string, string) {
	return "the package jq is not installed on this host", "run sudo apt-get install jq, then repeat the command"
}

// BringUpRefusal reports a host without jq to a resource bring-up. The handler
// needs jq for its plan, before the init of that bring-up could install it.
func BringUpRefusal(path, yard string) error {
	missing := hostruntime.MissingPackages(path)
	if !slices.Contains(missing, "jq") {
		return nil
	}
	return fmt.Errorf("not installed on this host: %s; run yard -Y %s init, which installs them, then repeat this command",
		strings.Join(missing, ", "), yard)
}

func (runtime Runtime) searchPath() string {
	if path := runtime.environmentValue("PATH"); path != "" {
		return path
	}
	return os.Getenv("PATH")
}

func (runtime Runtime) requireJQ() error {
	if _, found := hostruntime.FindTool("jq", runtime.searchPath()); !found {
		return &MissingHostToolError{}
	}
	return nil
}

// MissingHostPackages returns the packages besides Incus that this yard needs
// on the host and that the Incus stage installs.
func (runtime Runtime) MissingHostPackages() ([]string, error) {
	path := runtime.searchPath()
	missing := hostruntime.MissingPackages(path)
	if os.Getuid() != 0 {
		probe := runtime.ACLToolsAvailable
		if probe == nil {
			probe = operatoraccess.NativeACLToolsAvailable
		}
		available, err := probe()
		if err != nil {
			return nil, err
		}
		if !available {
			missing = append(missing, "acl")
		}
	}
	if runtime.Yard.YardKind == domain.YardVM {
		if _, found := hostruntime.FindTool("qemu-system-x86_64", path); !found {
			missing = append(missing, "qemu-system-x86")
		}
		if _, found := hostruntime.FindConntrack(path, "/usr/sbin", "/sbin"); !found {
			missing = append(missing, "conntrack")
		}
	}
	return missing, nil
}

// IncusStagePackages returns every package that the pending Incus stage installs.
func (runtime Runtime) IncusStagePackages() ([]string, error) {
	missing, err := runtime.MissingHostPackages()
	if err != nil {
		return nil, err
	}
	if _, found := hostruntime.FindTool("incus", runtime.searchPath()); !found {
		missing = append([]string{"incus"}, missing...)
	}
	return missing, nil
}
