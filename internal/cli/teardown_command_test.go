package cli

import (
	"reflect"
	"slices"
	"testing"
)

// A capability that the constructor forgets would fail only when a teardown
// first needs it.
func TestTeardownServiceHasEveryCapability(t *testing.T) {
	program := newFixture(t).New(Options{})
	service := reflect.ValueOf(program.teardown()).Elem()
	// Nil leaves the native inventory in place.
	optional := []string{"ObserveProducers"}
	for index := range service.NumField() {
		field, name := service.Field(index), service.Type().Field(index).Name
		if kind := field.Kind(); (kind == reflect.Func || kind == reflect.Interface) && field.IsNil() && !slices.Contains(optional, name) {
			t.Errorf("teardown service has no %s", name)
		}
	}
}
