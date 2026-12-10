package testvmsruntime

import "strings"

const (
	builderImageLookupMiss = "Failed getting remote image info: Failed getting image: The requested image couldn't be found"
	builderOutputWithheld  = "native output withheld"
)

// Builder command output can contain credentials in arbitrary formats. Only
// emit known constant diagnostics and operation names across the broker boundary.
func safeBuilderCommand(evidence CommandEvidence) CommandEvidence {
	switch evidence.Command {
	case "incus config", "incus delete", "incus exec", "incus image", "incus info", "incus init", "incus list", "incus operation", "incus profile", "incus project", "incus publish", "incus query", "incus start", "incus stop":
	default:
		evidence.Command = "incus"
	}
	message := strings.TrimPrefix(strings.TrimPrefix(evidence.Error, "Error: "), "Failed instance creation: ")
	if message == builderImageLookupMiss {
		evidence.Error = builderImageLookupMiss
	} else {
		evidence.Error = builderOutputWithheld
	}
	return evidence
}

type builderCommandFailure struct {
	evidence CommandEvidence
	cause    error
}

func (failure *builderCommandFailure) Error() string {
	return failure.evidence.Command + ": " + failure.evidence.Error
}

func (failure *builderCommandFailure) Unwrap() error { return failure.cause }
