package domain

import "time"

// SpaceMeasurement is the measured size of a yard.
type SpaceMeasurement struct {
	Figure     string
	MeasuredAt time.Time
}
