package grammar

import (
	"errors"
	"strings"
)

// AccessUsage is the usage of the access command behind its name.
const AccessUsage = "add --key <public key> --label <name> | add --from-yard <yard> | list [--json] | revoke <fingerprint> | revoke --from-yard <yard>"

// Access is an access invocation.
type Access struct {
	Verb, Key, Label, Fingerprint string
	// FromYard is another yard of the owner host, in place of a key.
	FromYard string
	JSON     bool
}

// ParseAccess reads the form of an access invocation; prepare checks its values.
func ParseAccess(arguments []string) (Access, error) {
	var request Access
	usage := errors.New("usage: access " + AccessUsage)
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "--yes", "-y":
		case "--json":
			request.JSON = true
		case "--key", "--label", "--from-yard":
			index++
			value := &request.Key
			switch argument {
			case "--label":
				value = &request.Label
			case "--from-yard":
				value = &request.FromYard
			}
			if index == len(arguments) || arguments[index] == "" || *value != "" {
				return request, usage
			}
			*value = arguments[index]
		default:
			switch {
			case strings.HasPrefix(argument, "-"):
				return request, usage
			case request.Verb == "":
				request.Verb = argument
			case request.Verb == "revoke" && request.Fingerprint == "":
				request.Fingerprint = argument
			default:
				return request, usage
			}
		}
	}
	adds := request.Key != "" || request.Label != ""
	switch {
	case request.FromYard != "":
		if request.Verb != "add" && request.Verb != "revoke" || adds || request.Fingerprint != "" || request.JSON {
			return request, usage
		}
	case request.Verb == "add" && request.Key != "" && request.Label != "" && !request.JSON:
	case request.Verb == "list" && !adds:
	case request.Verb == "revoke" && request.Fingerprint != "" && !adds && !request.JSON:
	default:
		return request, usage
	}
	return request, nil
}
