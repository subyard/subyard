package setup

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

type stageObservation struct {
	ports.ReconcileStageObservation
	err      error
	output   bytes.Buffer
	observed bool
}

type stageObserver struct {
	Platform
	diagnostics io.Writer
	stages      []application.ReconcileStage
	results     []stageObservation
}

func (observer *stageObserver) ObserveStage(ctx context.Context, id ports.ReconcileStageID) (ports.ReconcileStageObservation, error) {
	index := slices.IndexFunc(observer.stages, func(stage application.ReconcileStage) bool { return stage.ID == id })
	if index < 0 || !observer.results[index].observed {
		return observer.Platform.ObserveStage(ctx, id)
	}
	result := &observer.results[index]
	if observer.diagnostics != nil {
		if _, err := observer.diagnostics.Write(result.output.Bytes()); err != nil {
			return ports.ReconcileStageObservation{}, err
		}
	}
	result.output.Reset()
	return result.ReconcileStageObservation, result.err
}

func (service *Service) BatchEligible(execution *Execution) bool {
	runtime, ok := execution.Platform.(Platform)
	return ok && runtime.ParallelReads() && service.ParallelReads &&
		!service.ReleaseChild && execution.Mode == Reconcile && execution.Bootstrap == nil && execution.RequestedProfile == "" && execution.ResourceCommand == "" && execution.ProvisionProfile == "" && execution.Adoption == nil
}

func NewStageObserver(ctx context.Context, runtime Platform, yard domain.Context, diagnostics io.Writer, stages []application.ReconcileStage,
	known map[ports.ReconcileStageID]ports.ReconcileStageObservation) ports.ReconcileStageRunner {
	observer := &stageObserver{Platform: runtime, diagnostics: diagnostics, stages: stages, results: make([]stageObservation, len(stages))}
	observe := func(index int) {
		if observation, found := known[stages[index].ID]; found {
			observer.results[index].ReconcileStageObservation, observer.results[index].observed = observation, true
			return
		}
		probe := runtime.WithProbeOutput(&observer.results[index].output)
		observer.results[index].ReconcileStageObservation, observer.results[index].err = probe.ObserveStage(ctx, stages[index].ID)
		observer.results[index].observed = true
	}
	prefix := slices.IndexFunc(stages, func(stage application.ReconcileStage) bool { return stage.ID == ports.ReconcileStageMounts })
	if prefix < 0 || slices.ContainsFunc(stages, func(stage application.ReconcileStage) bool { return stage.ID == ports.ReconcileStageProfileRuntimes }) {
		return runtime
	}
	for index := 0; index <= prefix; index++ {
		observe(index)
		if result := observer.results[index]; result.err != nil || !result.Converged {
			return observer
		}
	}
	instance, err := runtime.Instances().Instance(ctx, yard.IncusProject, yard.YardInstanceName)
	if err != nil || !strings.EqualFold(instance.Status, "running") {
		return observer
	}
	collectStageTail(prefix+1, len(stages), func(index int) {
		switch stages[index].ID {
		case ports.ReconcileStageProvision, ports.ReconcileStageProfileServices, ports.ReconcileStageExtras, ports.ReconcileStageKeys:
			observe(index)
		}
	})
	return observer
}

func collectStageTail(first, end int, observe func(int)) {
	slots := make(chan struct{}, 3)
	var workers sync.WaitGroup
	for index := first; index < end; index++ {
		slots <- struct{}{}
		workers.Go(func() { defer func() { <-slots }(); observe(index) })
	}
	workers.Wait()
}
