package grammar

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
)

// ParseLogs reads a yard journal query into its journalctl command.
func ParseLogs(arguments []string) (journal []string, help bool, err error) {
	follow := false
	lines := 200
	unit := ""
	for index := 0; index < len(arguments); index++ {
		switch argument := arguments[index]; argument {
		case "-f":
			follow = true
		case "-n":
			index++
			if index >= len(arguments) {
				return nil, false, errors.New("-n needs a positive number")
			}
			value, err := strconv.Atoi(arguments[index])
			if err != nil || value < 1 {
				return nil, false, errors.New("-n needs a positive number")
			}
			lines = value
		case "-y", "--yes":
		case "-h", "--help":
			return nil, true, nil
		default:
			if strings.HasPrefix(argument, "-") {
				return nil, false, fmt.Errorf("unknown option %q", argument)
			}
			if unit != "" {
				return nil, false, errors.New("logs accepts at most one unit")
			}
			unit = argument
		}
	}
	result := []string{"journalctl", "-n", strconv.Itoa(lines)}
	if unit != "" {
		result = append(result, "-u", unit)
	}
	if follow {
		result = append(result, "-f")
	} else {
		result = append(result, "--no-pager")
	}
	return result, false, nil
}

// ParseUsage reads the arguments passed on to ccusage.
func ParseUsage(arguments []string) (filtered []string, help bool) {
	filtered = make([]string, 0, len(arguments))
	for _, argument := range arguments {
		switch argument {
		case "-y", "--yes":
		case "-h", "--help":
			return nil, true
		default:
			filtered = append(filtered, argument)
		}
	}
	return filtered, false
}

// Shell is a parsed yard shell invocation.
type Shell struct {
	Root     bool
	Selector string
	// Command is the guest command after the separator.
	Command []string
	Help    bool
}

// ParseShell reads a yard shell invocation.
func ParseShell(arguments []string) (Shell, error) {
	var shell Shell
	for index, argument := range arguments {
		switch argument {
		case "-y", "--yes":
		case "-h", "--help":
			return Shell{Help: true}, nil
		case "--root":
			shell.Root = true
		case "--":
			shell.Command = append([]string(nil), arguments[index+1:]...)
			return shell, nil
		default:
			if strings.HasPrefix(argument, "-") {
				return Shell{}, fmt.Errorf("unknown option %q", argument)
			}
			if shell.Selector != "" {
				return Shell{}, errors.New("only one project may be selected; put commands after '--'")
			}
			shell.Selector = argument
		}
	}
	return shell, nil
}

// SSHAgent is a parsed yard ssh-agent invocation.
type SSHAgent struct {
	Verb, Key       string
	TTL             time.Duration
	JSON, Help, Yes bool
}

// ParseSSHAgent reads a yard ssh-agent invocation.
func ParseSSHAgent(arguments []string) (SSHAgent, error) {
	var result SSHAgent
	for i := 0; i < len(arguments); i++ {
		argument := arguments[i]
		switch argument {
		case "--yes", "-y":
			result.Yes = true
		case "--help", "-h":
			result.Help = true
		case "--json":
			result.JSON = true
		case "--key", "--ttl":
			if i+1 >= len(arguments) {
				return result, fmt.Errorf("%s requires a value", argument)
			}
			i++
			value := arguments[i]
			if argument == "--key" {
				if result.Key != "" || value == "" || strings.HasPrefix(value, "-") {
					return result, errors.New("--key requires one file path")
				}
				result.Key = value
			} else {
				ttl, err := parseSSHAgentTTL(value)
				if err != nil || ttl < time.Second || ttl%time.Second != 0 || ttl > domain.SSHAgentMaxTTL || result.TTL != 0 {
					return result, errors.New("--ttl requires one whole-second duration between 1s and 2147483647s, for example 2h, 14d or 365d")
				}
				result.TTL = ttl
			}
		default:
			if result.Verb != "" || strings.HasPrefix(argument, "-") {
				return result, errors.New("unexpected ssh-agent argument")
			}
			result.Verb = argument
		}
	}
	if result.Help || result.Verb == "" {
		result.Help = true
		return result, nil
	}
	switch result.Verb {
	case "unlock":
		if result.Key == "" || result.TTL == 0 || result.JSON {
			return result, errors.New("unlock requires --key PATH --ttl DURATION")
		}
	case "status", "lock":
		if result.Key != "" || result.TTL != 0 || result.Verb == "lock" && result.JSON {
			return result, errors.New("unexpected option for ssh-agent " + result.Verb)
		}
	default:
		return result, errors.New("ssh-agent expects unlock, status or lock")
	}
	return result, nil
}

func parseSSHAgentTTL(value string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(value, "d"); ok {
		count, err := strconv.ParseInt(days, 10, 64)
		if err != nil || count < 1 || count > int64(domain.SSHAgentMaxTTL/(24*time.Hour)) {
			return 0, errors.New("invalid SSH agent day count")
		}
		return time.Duration(count) * 24 * time.Hour, nil
	}
	return time.ParseDuration(value)
}
