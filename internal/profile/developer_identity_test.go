package profile

import "testing"

// A runtime owner without a developer identity contract refuses every DEV_USER
// rename while its runtime state exists, including for opt-in profiles.
func TestShippedRuntimeOwnersDeclareDeveloperIdentityContract(t *testing.T) {
	definitions, err := Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	owners := 0
	for _, definition := range definitions {
		if definition.Runtime == nil {
			continue
		}
		owners++
		contract, err := definition.DeveloperIdentityContract()
		if err != nil {
			t.Errorf("profile %s: %v", definition.Name, err)
		} else if contract == "" {
			t.Errorf("profile %s declares a runtime without developer-identity.json; DEV_USER renames would be refused", definition.Name)
		}
	}
	if owners == 0 {
		t.Fatal("no shipped runtime owners")
	}
}
