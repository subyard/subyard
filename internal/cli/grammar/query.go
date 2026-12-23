package grammar

import (
	"errors"
	"fmt"
)

// Status is a parsed yard status invocation.
type Status struct {
	// All asks for the owner-inventory summary.
	All     bool
	Refresh bool
	Help    bool
}

// ParseStatus reads a yard status invocation.
func ParseStatus(arguments []string) (Status, error) {
	var status Status
	for _, argument := range arguments {
		switch argument {
		case "--all":
			status.All = true
		case "--refresh":
			status.Refresh = true
		case "-h", "--help":
			status.Help = true
			return status, nil
		case "--yes":
		default:
			return Status{}, fmt.Errorf("unknown option %q", argument)
		}
	}
	return status, nil
}

// Yards is a parsed yard yards invocation.
type Yards struct{ Verbose, JSON, Help bool }

// ParseYards reads a yard yards invocation.
func ParseYards(arguments []string) (Yards, error) {
	var yards Yards
	for _, argument := range arguments {
		switch argument {
		case "-y", "--yes":
		case "-v", "--verbose":
			yards.Verbose = true
		case "--json":
			yards.JSON = true
		case "-h", "--help":
			yards.Help = true
			return yards, nil
		default:
			return Yards{}, errors.New("yards accepts only --verbose or --json")
		}
	}
	if yards.Verbose && yards.JSON {
		return Yards{}, errors.New("yards --verbose and --json are mutually exclusive")
	}
	return yards, nil
}

// ParseSpace reads a yard space invocation.
func ParseSpace(arguments []string) (refresh, help bool, err error) {
	for _, argument := range arguments {
		switch argument {
		case "--refresh":
			refresh = true
		case "-h", "--help":
			return refresh, true, nil
		case "--yes":
		default:
			return false, false, fmt.Errorf("unknown option %q", argument)
		}
	}
	return refresh, false, nil
}

// Security is a parsed yard security invocation.
type Security struct{ Quiet, RequireLive, Help bool }

// ParseSecurity reads a yard security invocation.
func ParseSecurity(arguments []string) (Security, error) {
	var security Security
	for _, argument := range arguments {
		switch argument {
		case "-y", "--yes":
		case "--quiet":
			security.Quiet = true
		case "--require-live":
			security.RequireLive = true
		case "-h", "--help":
			security.Help = true
			return security, nil
		default:
			return Security{}, fmt.Errorf("unknown option %q", argument)
		}
	}
	return security, nil
}

// ParseInstallationCheck reads a yard check invocation.
func ParseInstallationCheck(arguments []string) (structured, help bool, err error) {
	for _, argument := range arguments {
		switch argument {
		case "--json":
			structured = true
		case "-y", "--yes":
		case "-h", "--help":
			return structured, true, nil
		default:
			return false, false, fmt.Errorf("unknown check option %q", argument)
		}
	}
	return structured, false, nil
}

// ParseHostCheck reads a yard check --host invocation.
func ParseHostCheck(arguments []string) (help bool, err error) {
	for _, argument := range arguments {
		switch argument {
		case "-y", "--yes", "--host":
		case "-h", "--help":
			return true, nil
		default:
			return false, fmt.Errorf("unknown option %q", argument)
		}
	}
	return false, nil
}
