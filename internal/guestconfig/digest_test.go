package guestconfig

import (
	"strings"
	"testing"
)

func TestDesiredDigestIsSemanticAndRequiresObject(t *testing.T) {
	first, err := DesiredDigest([]byte("{\n  \"enabled\": true, \"nested\": {\"count\": 2}\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := DesiredDigest([]byte(`{"nested":{"count":2},"enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if first != second || len(first) != 64 {
		t.Fatalf("semantic digests = %q and %q", first, second)
	}
	for _, payload := range [][]byte{[]byte(`[]`), []byte(`{"broken":`)} {
		if _, err := DesiredDigest(payload); err == nil || strings.Contains(err.Error(), "broken") {
			t.Fatalf("unsafe desired JSON error = %v", err)
		}
	}
	if _, err := DesiredDigest([]byte(`{"duplicate":1,"duplicate":2}`)); err == nil {
		t.Fatal("duplicate desired key was accepted")
	}
	integer, err := DesiredDigest([]byte(`{"number":1}`))
	if err != nil {
		t.Fatal(err)
	}
	decimal, err := DesiredDigest([]byte(`{"number":1.00e0}`))
	if err != nil || integer != decimal {
		t.Fatalf("equivalent number digests = %q and %q, err=%v", integer, decimal, err)
	}
}
