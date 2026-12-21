package cli

import (
	"context"
	"fmt"
	"sync"

	"github.com/Subyard/Subyard/internal/application/yards"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
)

func (cli *CLI) aliasRegistrations(ctx context.Context, loaded config.Loaded) ownerinventory.AliasRegistrations {
	return yards.AliasRegistrations{Context: ctx, Loaded: loaded,
		Remotes: func() ports.RemoteControl { return cli.remoteControl(loaded, 0) }, Credentials: cli.yardCredentials}
}

var adoptionWarningMu sync.Mutex

// warnAdoption prints a conflict of a yard rename adoption; owner refreshes
// run concurrently.
func (cli *CLI) warnAdoption(message string) {
	adoptionWarningMu.Lock()
	defer adoptionWarningMu.Unlock()
	fmt.Fprintf(cli.options.Stderr, "warning: %s\n", message)
}
