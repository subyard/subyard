package settings

import (
	"errors"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// NamedRefusal labels a setting-name refusal with the requested name when
// it has the shape of a setting name; it is an argument, never a value.
type NamedRefusal struct {
	Name  string
	Cause error
}

func (err NamedRefusal) Error() string { return err.Name + ": " + err.Cause.Error() }

func (err NamedRefusal) Unwrap() error { return err.Cause }

// PublicConfigLabel names the requested setting only when it has the shape of a
// setting name; config.Diagnose renders the cause and its next steps beneath it.
func (err NamedRefusal) PublicConfigLabel() string {
	if _, ok := domain.ConfigSettingName(err.Name); ok {
		return err.Name
	}
	return ""
}

type ProspectiveError struct {
	Home  string
	Cause error
}

func (err ProspectiveError) Error() string {
	return "prospective configuration: " + config.Diagnose(err.Home, err.Cause).Message("an affected configuration input is invalid or unavailable")
}

func (err ProspectiveError) Unwrap() error { return err.Cause }

var ErrUsage = errors.New("invalid config invocation")

// PublicRefusal is a fixed config refusal naming only validated settings.
type PublicRefusal string

func (refusal PublicRefusal) Error() string { return string(refusal) }

func (refusal PublicRefusal) PublicConfigDiagnostic() string { return string(refusal) }

// UsageError marks an invalid invocation and keeps its cause typed for rendering.
type UsageError struct{ Cause error }

func (err UsageError) Error() string { return ErrUsage.Error() + ": " + err.Cause.Error() }

func (err UsageError) Unwrap() error { return err.Cause }

func (UsageError) Is(target error) bool { return target == ErrUsage }

func Usage(cause error) error { return UsageError{cause} }

func usageText(text string) error { return UsageError{PublicRefusal(text)} }

// AuthoringFailure routes a configuration validation refusal through
// config.Diagnose. Other preparation failures keep their own fixed diagnostics.
type AuthoringFailure struct {
	Home  string
	Cause error
}

func (err AuthoringFailure) Error() string { return err.Cause.Error() }

func (err AuthoringFailure) Unwrap() error { return err.Cause }
