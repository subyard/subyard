package operation

// PreparationError is a failure while preparing an operation; Phase names the
// stage that failed, which decides how the boundary renders it.
type PreparationError struct {
	Phase string
	Err   error
}

func (failure *PreparationError) Error() string { return failure.Err.Error() }

func (failure *PreparationError) Unwrap() error { return failure.Err }

// CommitError is a failure to commit the result of an executed operation.
type CommitError struct{ Err error }

func (failure *CommitError) Error() string { return failure.Err.Error() }

func (failure *CommitError) Unwrap() error { return failure.Err }
