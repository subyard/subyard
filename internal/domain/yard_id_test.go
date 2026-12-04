package domain

import (
	"strings"
	"testing"
)

func TestYardMarkerOwnedNeedsTheNameAndAnyKnownID(t *testing.T) {
	const id, other = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b", "1c9d8e7f-2a3b-4c5d-8e9f-0a1b2c3d4e5f"
	for _, test := range []struct {
		name    string
		markers map[string]string
		yard    string
		id      string
		want    bool
	}{
		{"name only", map[string]string{"user.subyard.name": "work"}, "work", "", true},
		{"marker without local ID", map[string]string{"user.subyard.name": "work", YardIDKey: id}, "work", "", true},
		{"local ID without marker", map[string]string{"user.subyard.name": "work"}, "work", id, true},
		{"foreign name", map[string]string{"user.subyard.name": "other"}, "work", id, false},
		// A copied identity record never claims the instance of another name.
		{"same ID with another name", map[string]string{"user.subyard.name": "old", YardIDKey: id}, "work", id, false},
		{"other ID with the same name", map[string]string{"user.subyard.name": "work", YardIDKey: other}, "work", id, false},
	} {
		if got := YardMarkerOwned(test.markers, "user.subyard.name", test.yard, test.id); got != test.want {
			t.Errorf("%s: owned = %t", test.name, got)
		}
	}
	if !YardIDShape(id) || YardIDShape("work") || YardIDShape("0F2B6C1E-6F5A-4B8E-9A51-0C3D2E1F4A5B") {
		t.Fatal("yard ID shape")
	}
	if NativeYardTargetOwnership(Context{YardName: "work"}, id, map[string]string{"user.subyard.name": "old", YardIDKey: id}) == nil {
		t.Fatal("another name was accepted by its ID")
	}
	if refusal := NativeYardTargetOwnership(Context{YardName: "work"}, id, map[string]string{"user.subyard.name": "work", YardIDKey: id}); refusal != nil {
		t.Fatal(refusal)
	}
	if NativeYardTargetOwnership(Context{YardName: "work"}, id, map[string]string{"user.subyard.name": "work", YardIDKey: other}) == nil {
		t.Fatal("another yard's ID marker was accepted")
	}
}

func TestNativeTargetIDMismatchPointsAtMigration(t *testing.T) {
	const id, other = "0f2b6c1e-6f5a-4b8e-9a51-0c3d2e1f4a5b", "1c9d8e7f-2a3b-4c5d-8e9f-0a1b2c3d4e5f"
	refusal := NativeYardTargetOwnership(Context{YardName: "work"}, id, map[string]string{"user.subyard.name": "work", YardIDKey: other})
	if refusal == nil || !strings.Contains(refusal.Error(), "yard migrate") || strings.Contains(refusal.Error(), "INCUS_PROJECT") {
		t.Fatalf("refusal = %v", refusal)
	}
}
