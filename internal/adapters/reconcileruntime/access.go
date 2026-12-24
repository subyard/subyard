package reconcileruntime

import (
	"context"
	"fmt"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/yardaccess"
)

// accessRenewal plans the current source address for the keys that yard access
// added. Only a VM yard's source can change: it is the owner's bridge address.
func (runtime Runtime) accessRenewal(ctx context.Context, state ports.ReconcileState) (yardaccess.File, yardaccess.Change, error) {
	if runtime.Yard.YardKind != domain.YardVM {
		return yardaccess.File{}, yardaccess.Change{}, nil
	}
	source, err := yardaccess.Source(runtime.Yard.YardKind, state.HostBridgeConfig)
	if err != nil {
		return yardaccess.File{}, yardaccess.Change{}, err
	}
	file, err := yardaccess.Read(ctx, runtime.Executor, runtime.accessYard())
	return file, file.Renewed(source), err
}

func (runtime Runtime) accessYard() domain.Context {
	yard := runtime.Yard
	if yard.DevUser == "" {
		yard.DevUser = runtime.environmentDefault("DEV_USER", "dev")
	}
	return yard
}

// renewAccess keeps added keys working after the bridge address changed. A file
// that access cannot manage holds none of its keys and must not stop init.
func (runtime Runtime) renewAccess(ctx context.Context) error {
	if runtime.Yard.YardKind != domain.YardVM {
		return nil
	}
	state, err := runtime.reconcileState(ctx)
	if err != nil {
		return err
	}
	file, change, err := runtime.accessRenewal(ctx, state)
	if err != nil {
		if runtime.Stderr != nil {
			fmt.Fprintf(runtime.Stderr, "  [warn] keys added with yard access were not checked: %v\n", err)
		}
		return nil
	}
	return file.Write(ctx, runtime.Executor, runtime.accessYard(), change)
}
