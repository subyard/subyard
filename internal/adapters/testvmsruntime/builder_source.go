package testvmsruntime

import (
	"context"
	"errors"
	"strings"
)

const builderImageLookupMiss = "Failed getting remote image info: Failed getting image: The requested image couldn't be found"

func builderSourceCacheMiss(ctx context.Context, source string, err error) bool {
	var native *CommandError
	return ctx.Err() == nil && !strings.HasPrefix(source, "local:") && errors.As(err, &native) && native.ExitCode == 1 &&
		strings.HasSuffix(native.Message, builderImageLookupMiss)
}
