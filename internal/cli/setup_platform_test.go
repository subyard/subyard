package cli

import (
	"github.com/Subyard/Subyard/internal/adapters/reconcileruntime"
	"github.com/Subyard/Subyard/internal/ports"
)

func nativeSetup(runtime reconcileruntime.Runtime) reconcileruntime.SetupPlatform {
	return reconcileruntime.SetupPlatform{Runtime: runtime}
}

func nativeRuntime(platform ports.InitPlatform) reconcileruntime.Runtime {
	return platform.(reconcileruntime.SetupPlatform).Runtime
}
