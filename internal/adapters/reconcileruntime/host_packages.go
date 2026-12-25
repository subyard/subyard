package reconcileruntime

import (
	"os"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/operatoraccess"
)

// MissingHostToolError reports a host that lacks jq, which installed scripts
// and profile handlers need. Only an Incus stage that installs it may continue.
type MissingHostToolError struct {
	Packages []string
	// Command installs them. Only work on a yard names init: an update can start from
	// an older release, whose init does not, and nobody sets up a yard to remove it.
	Command string
	// Yard is the configured yard whose finding this is, if any.
	Yard string
}

func (err *MissingHostToolError) Error() string {
	message, next := err.ActivationDiagnostic()
	return message + "; " + next
}

func (err *MissingHostToolError) ActivationDiagnostic() (string, string) {
	message := "not installed on this host: " + strings.Join(err.Packages, ", ")
	if err.Yard != "" {
		message = "yard " + err.Yard + ": " + message
	}
	return message, "run " + err.Command + ", then repeat the command"
}

// MissingJQ reports a host without jq to a command that needs it, or as the
// finding of a configured local yard.
func MissingJQ(path, yard string) error {
	if _, found := hostruntime.FindTool("jq", path); !found {
		return &MissingHostToolError{[]string{"jq"}, "sudo apt-get install jq", yard}
	}
	return nil
}

// MissingJQBeforeInit reports a host without jq to a command that needs the yard's
// init first, which installs it.
func MissingJQBeforeInit(path, yard string) error {
	missing := hostruntime.MissingPackages(path)
	if !slices.Contains(missing, "jq") {
		return nil
	}
	return &MissingHostToolError{missing, "yard -Y " + yard + " init", ""}
}

func (runtime Runtime) searchPath() string {
	if path := runtime.environmentValue("PATH"); path != "" {
		return path
	}
	return os.Getenv("PATH")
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
