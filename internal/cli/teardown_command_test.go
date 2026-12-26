package cli

import (
	"reflect"
	"slices"
	"testing"
)

// A capability that a constructor forgets would fail only when an operation
// first needs it.
func TestOperationServicesHaveEveryCapability(t *testing.T) {
	program := newFixture(t).New(Options{})
	// Nil leaves the native inventory in place, and says that no lock is held yet.
	optional := []string{"ObserveProducers", "OwnerLock"}
	for _, service := range []any{program.teardown(), program.setup(), program.cleanup()} {
		value := reflect.ValueOf(service).Elem()
		for index := range value.NumField() {
			field, name := value.Field(index), value.Type().Field(index).Name
			if kind := field.Kind(); (kind == reflect.Func || kind == reflect.Interface || kind == reflect.Pointer) && field.IsNil() && !slices.Contains(optional, name) {
				t.Errorf("%s has no %s", value.Type(), name)
			}
		}
	}
}
