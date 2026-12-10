package profile

import "testing"

// A runtime owner without a developer identity contract refuses every DEV_USER
// rename while its runtime state exists. A profile that yards select by default
// has that state in every default yard, so it must declare a contract.
func TestShippedDefaultRuntimeOwnersDeclareDeveloperIdentityContract(t *testing.T) {
	definitions, err := Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	owners := 0
	for _, definition := range definitions {
		if definition.Runtime == nil || len(definition.DefaultYards) == 0 {
			continue
		}
		owners++
		contract, err := definition.DeveloperIdentityContract()
		if err != nil {
			t.Errorf("profile %s: %v", definition.Name, err)
		} else if contract == "" {
			t.Errorf("profile %s is selected by default and declares a runtime without developer-identity.json; DEV_USER renames would be refused", definition.Name)
		}
	}
	if owners == 0 {
		t.Fatal("no shipped default runtime owners")
	}
}
