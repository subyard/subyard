package command

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The shipped registry has exactly one Spec per row, and each Spec classifies
// every verb and option of its row.
func TestSpecsMatchShippedRegistry(t *testing.T) {
	file, err := os.Open(filepath.Join(repositoryRoot(t), "config", "commands.registry"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	manifest, err := Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.Specs(true); err != nil {
		t.Fatal(err)
	}
}

func TestSpecsRefuseMissingAndExtraRows(t *testing.T) {
	manifest, err := Parse(strings.NewReader("extra||@status||local|read|never|public|x|simple|extra|extra||\n" +
		"start||@lifecycle||forward|mutate|never|public|x|simple|start|start|--yes --help --unclassified|\n"))
	if err != nil {
		t.Fatal(err)
	}
	err = manifest.Specs(true)
	for _, want := range []string{`registry row "extra" has no command spec`, `command spec "stop" has no registry row`, `start option "--unclassified" is unclassified`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("complete check misses %q: %v", want, err)
		}
	}
	// A partial manifest names only classified rows.
	if err := manifest.Specs(false); err == nil || strings.Contains(err.Error(), "extra") || !strings.Contains(err.Error(), "--unclassified") {
		t.Errorf("partial check: %v", err)
	}
}

// Every family has one registry token that parses back to it, and its Traits
// are internally consistent.
func TestFamiliesAreClosed(t *testing.T) {
	for _, family := range Families() {
		token := family.String()
		if family == FamilyResourceVerb {
			if familyTokens[token] != FamilyResource {
				t.Errorf("resource verb token %q", token)
			}
			continue
		}
		if familyTokens[token] != family {
			t.Errorf("family %d token %q does not parse back", family, token)
		}
		traits := family.Traits()
		if (traits.Subject == SubjectElsewhere) != (traits.GateElsewhere != "") {
			t.Errorf("%s: subject elsewhere without its owner", token)
		}
		if traits.Subject == SubjectElsewhere && traits.Prepared {
			t.Errorf("%s: a prepared family cannot be admitted elsewhere", token)
		}
	}
	if len(familyTokens) != len(Families())-1 {
		t.Fatalf("%d tokens for %d families", len(familyTokens), len(Families()))
	}
}
