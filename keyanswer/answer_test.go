package keyanswer

import "testing"

func TestAnswer(t *testing.T) {
	for _, test := range []struct {
		input   string
		yes, no bool
	}{
		{input: " \tYeS\r\n", yes: true},
		{input: " No ", no: true},
		{input: " \u00a0Н ", yes: true},
		{input: "\tт\n", no: true},
		{input: "Z", yes: true},
		{input: "υ", yes: true},
		{input: "Ν", no: true},
		{input: "ט", yes: true},
		{input: "מ", no: true},
		{input: " "},
		{input: "maybe"},
		{input: "нт"},
		{input: "ы"},
		{input: "\x85"},
		{input: "\x98"},
		{input: "\xa5"},
		{input: "\xcf"},
	} {
		yes, no, ok := Answer(test.input)
		if yes != test.yes || no != test.no || ok != (test.yes || test.no) {
			t.Errorf("Answer(%q) = %t, %t, %t; want %t, %t, %t",
				test.input, yes, no, ok, test.yes, test.no, test.yes || test.no)
		}
	}
}

func TestLayoutAnswersAreUnambiguous(t *testing.T) {
	yesKeys := make(map[rune]bool)
	noKeys := make(map[rune]bool)
	for _, layout := range layouts {
		for _, key := range layout.yes {
			yesKeys[key] = true
		}
		for _, key := range layout.no {
			noKeys[key] = true
		}
	}
	for key := range yesKeys {
		yes, no, ok := Answer(string(key))
		if yes != !noKeys[key] || no || ok != !noKeys[key] {
			t.Errorf("unexpected answer for Y-position character %q: %t, %t, %t", key, yes, no, ok)
		}
	}
	for key := range noKeys {
		yes, no, ok := Answer(string(key))
		if yes || no != !yesKeys[key] || ok != !yesKeys[key] {
			t.Errorf("unexpected answer for N-position character %q: %t, %t, %t", key, yes, no, ok)
		}
	}
}
