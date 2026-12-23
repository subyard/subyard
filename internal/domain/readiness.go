package domain

import "errors"

// A failed check has reported its findings; the error only carries the verdict.
var (
	ErrSecurityContract = errors.New("security contract failed")
	ErrHostNotReady     = errors.New("host is not ready")
)
