package domain

// UsageError identifies invalid arguments at a command boundary.
type UsageError struct {
	Cause error
}

func (err UsageError) Error() string { return err.Cause.Error() }
func (err UsageError) Unwrap() error { return err.Cause }
