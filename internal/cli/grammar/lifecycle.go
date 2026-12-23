package grammar

import (
	"errors"
	"fmt"
)

// ParsePower reads the arguments of yard start and yard stop. force bypasses
// the session guard of a stop.
func ParsePower(command string, arguments []string) (force bool, err error) {
	for _, argument := range arguments {
		switch argument {
		case "-y", "--yes":
		case "--force":
			if command != "stop" {
				return false, errors.New("--force is only valid with stop")
			}
			force = true
		case "-h", "--help":
			return false, errors.New("help is not an executable lifecycle operation")
		default:
			return false, fmt.Errorf("unknown option %q", argument)
		}
	}
	return force, nil
}
