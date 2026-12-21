package domain

import (
	"regexp"
	"strings"
)

var plainShellWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=-]+$`)

// ShellWord quotes a value for a POSIX shell command shown to the operator.
func ShellWord(value string) string {
	if plainShellWord.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
