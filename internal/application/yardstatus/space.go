package yardstatus

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

// SpaceCache keeps the last measured size of each yard.
type SpaceCache interface {
	ReadSpace(domain.Context) (domain.SpaceMeasurement, bool)
	// RefreshSpace measures a running yard again.
	RefreshSpace(context.Context, domain.Context) (domain.SpaceMeasurement, error)
}

// Space is the state of a yard and its last measured size; Used is empty for
// a yard never measured.
type Space struct {
	State      string
	Used       string
	MeasuredAt time.Time
	// A requested refresh failed on the state of the yard or on its measurement.
	StateErr, RefreshErr error
}

// ErrRemoteSpace refuses a yard whose size only its owner can measure.
var ErrRemoteSpace = errors.New("remote yards are not supported")

// SpaceYards are the yards to measure: the explicitly selected one, or every
// yard of this owner.
func SpaceYards(ctx context.Context, service owners.Service, loaded config.Loaded, selected bool) ([]domain.Context, error) {
	if !selected {
		return (owners.Source{Service: service, Loaded: loaded}).Yards(ctx)
	}
	if loaded.Context.AccessKind != domain.AccessLocal {
		return nil, ErrRemoteSpace
	}
	return []domain.Context{loaded.Context}, nil
}

// ReadSpace reads the size of one yard, measuring it first for refresh.
func ReadSpace(ctx context.Context, incus ports.Incus, cache SpaceCache, yard domain.Context, refresh bool) Space {
	var space Space
	var stateErr error
	space.State, stateErr = localYardState(ctx, incus, yard)
	if refresh {
		space.StateErr = stateErr
		if stateErr == nil && space.State == "RUNNING" {
			_, space.RefreshErr = cache.RefreshSpace(ctx, yard)
		}
	}
	if measurement, ok := cache.ReadSpace(yard); ok {
		space.Used, space.MeasuredAt = measurement.Figure, measurement.MeasuredAt
	}
	return space
}

func localYardState(
	ctx context.Context,
	incusPort ports.Incus,
	yard domain.Context,
) (string, error) {
	instance, err := incusPort.Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if errors.Is(err, ports.ErrInstanceNotFound) {
		return "NOT_CREATED", nil
	}
	if err != nil {
		return "UNKNOWN", err
	}
	if instance.Status == "" {
		return "UNKNOWN", errors.New("instance state is empty")
	}
	return strings.ToUpper(instance.Status), nil
}
