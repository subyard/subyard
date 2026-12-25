package reconcileruntime

import (
	"context"
	"fmt"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/yardaccess"
)

// accessRenewal plans the current source address for the keys that yard access
// added. Only a VM yard's source can change: it is the owner's bridge address.
func (runtime Runtime) accessRenewal(ctx context.Context) (file yardaccess.File, change yardaccess.Change, err error) {
	if runtime.Yard.YardKind != domain.YardVM {
		return file, change, nil
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil {
		return file, change, err
	}
	source, err := yardaccess.Source(runtime.Yard.YardKind, state.HostBridgeConfig)
	if err != nil {
		return file, change, err
	}
	file, err = yardaccess.Read(ctx, runtime.Executor, runtime.accessYard())
	return file, file.Renewed(source), err
}

func (runtime Runtime) accessYard() domain.Context {
	yard := runtime.Yard
	if yard.DevUser == "" {
		yard.DevUser = runtime.environmentDefault("DEV_USER", "dev")
	}
	return yard
}

// renewAccess keeps added keys working after the bridge address changed. A
// failure affects only those keys and must not stop init; cancellation does.
func (runtime Runtime) renewAccess(ctx context.Context) error {
	file, change, err := runtime.accessRenewal(ctx)
	if err == nil {
		err = file.Write(ctx, runtime.Executor, runtime.accessYard(), change)
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil && runtime.Stderr != nil {
		fmt.Fprintf(runtime.Stderr, "  [warn] keys added with yard access were not renewed: %v\n", err)
	}
	return nil
}
