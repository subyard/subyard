// Package keyanswer recognizes yes/no answers typed on common keyboard layouts.
package keyanswer

import (
	"strings"
	"unicode/utf8"
)

// Each pair contains the unshifted and shifted characters at the US Y and N
// key positions. See README.md for the supported layouts.
var layouts = [...]struct{ yes, no string }{
	{"yY", "nN"}, // QWERTY and AZERTY
	{"zZ", "nN"}, // QWERTZ
	{"нН", "тТ"}, // Russian, Ukrainian and Belarusian ЙЦУКЕН
	{"υΥ", "νΝ"}, // Greek
	{"טY", "מN"}, // Hebrew
}

// Answer trims whitespace and recognizes English yes/no words and single
// characters that have one meaning across the supported layouts.
// Empty, malformed, unrecognized and ambiguous input returns false for all three results.
func Answer(input string) (yes, no, ok bool) {
	input = strings.TrimSpace(input)
	switch strings.ToLower(input) {
	case "yes":
		return true, false, true
	case "no":
		return false, true, true
	}
	key, size := utf8.DecodeRuneInString(input)
	if key == utf8.RuneError || size != len(input) {
		return false, false, false
	}
	for _, layout := range layouts {
		yes = yes || strings.ContainsRune(layout.yes, key)
		no = no || strings.ContainsRune(layout.no, key)
	}
	if yes == no {
		return false, false, false
	}
	return yes, no, true
}
