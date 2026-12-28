package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/domain"
)

func TestInitStageTailBoundsWidthAndDrainsCancellation(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", canceled), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started, release, done := make(chan int, 9), make(chan struct{}), make(chan struct{})
			var active, completed atomic.Int32
			go func() {
				collectStageTail(0, 9, func(index int) {
					if active.Add(1) > 3 {
						t.Error("stage collection exceeded width three")
					}
					defer active.Add(-1)
					started <- index
					select {
					case <-release:
					case <-ctx.Done():
					}
					completed.Add(1)
				})
				close(done)
			}()
			for range 3 {
				select {
				case <-started:
				case <-time.After(10 * time.Second):
					t.Fatal("stage collection did not start three independent reads")
				}
			}
			select {
			case <-started:
				t.Fatal("fourth stage started before a slot became free")
			default:
			}
			if canceled {
				cancel()
			} else {
				close(release)
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("stage workers did not drain")
			}
			if active.Load() != 0 || completed.Load() != 9 {
				t.Fatalf("collection returned with live or missing reads: active=%d completed=%d", active.Load(), completed.Load())
			}
		})
	}
}

func TestInitStageObservationsPreserveOrderedErrorsAndConditionalReduction(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%t", pending), func(t *testing.T) {
			stages := application.InitStages(domain.Context{})[7:13]
			var output bytes.Buffer
			observer := &stageObserver{diagnostics: &output, stages: stages, results: make([]stageObservation, len(stages))}
			firstFailure, laterFailure := errors.New("first stage failure"), errors.New("later stage failure")
			laterDone := make(chan struct{})
			collectStageTail(0, len(stages), func(index int) {
				if index == 1 {
					<-laterDone
				}
				result := &observer.results[index]
				result.observed, result.Converged = true, true
				fmt.Fprintf(&result.output, "stage%d\n", index)
				if index == 1 {
					result.Converged, result.err = false, firstFailure
					if pending {
						result.err = nil
					}
				} else if index == 2 {
					result.err = laterFailure
					close(laterDone)
				}
			})
			plan, err := (application.Reconciler{Stages: stages, Runner: observer}).Plan(context.Background())
			if pending {
				if err != nil || plan.Pending() != len(stages)-1 || !plan.Steps[2].Conditional {
					t.Fatalf("later conditional error escaped: plan=%+v err=%v", plan, err)
				}
			} else if !errors.Is(err, firstFailure) || errors.Is(err, laterFailure) || !strings.Contains(err.Error(), `"`+string(stages[1].ID)+`"`) {
				t.Fatalf("completion order changed the first stage failure: %v", err)
			}
			if output.String() != "stage0\nstage1\n" {
				t.Fatalf("stage diagnostics escaped ordered reduction: %q", output.String())
			}
		})
	}
}
