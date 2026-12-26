package cli

import (
	"context"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
)

func (cli *CLI) runConfigGitAuthoring(ctx context.Context, loaded config.Loaded, requests []settings.Request, content []byte) int {
	return cli.runPreparedConfigMutation(ctx, loaded, []string{requests[0].Action}, requests[0].AssumeYes, func(prepared *preparedCommand) error {
		return prepared.prepareConfigPush(ctx, settings.PushRequest{Message: settings.GitAuthoringMessage(requests), Authoring: requests, Content: content})
	})
}
