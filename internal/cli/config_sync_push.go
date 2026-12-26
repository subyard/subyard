package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Subyard/Subyard/internal/application/settings"
)

func parseConfigSyncPushOptions(
	arguments []string,
) (settings.PushRequest, error) {
	var result settings.PushRequest
	for index := 0; index < len(arguments); index++ {
		switch arguments[index] {
		case "-m", "--message":
			if index+1 >= len(arguments) {
				return result, errors.New("-m needs a value")
			}
			index++
			if result.Message != "" {
				return result, errors.New("-m may be specified only once")
			}
			result.Message = arguments[index]
		case "--apply":
			result.Materialize = true
		case "-y", "--yes":
		default:
			return result, fmt.Errorf(
				"unknown option %q", arguments[index],
			)
		}
	}
	if result.Message != "" && (strings.TrimSpace(result.Message) == "" ||
		strings.ContainsAny(result.Message, "\x00\r\n")) {
		return result, errors.New(
			"-m must contain a non-empty single-line commit message",
		)
	}
	return result, nil
}
