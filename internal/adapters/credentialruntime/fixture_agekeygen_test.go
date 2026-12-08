package credentialruntime

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

// writeFakeAgeKeygen installs an age-keygen double: identity files hold
// "FAKE:<recipient>", -pq writes a valid synthetic hybrid recipient (to -o
// or stdout), plain -o a classic one, and -y derives the recipient.
func writeFakeAgeKeygen(t *testing.T, runtime *Runtime) {
	t.Helper()
	initial, added := testkit.SyntheticPQRecipient(t.Name()+"/age"), testkit.SyntheticPQRecipient(t.Name()+"/age-pq")
	writeCredentialFile(t, runtime.ageKeygen, fmt.Sprintf(`#!/bin/sh
if [ "$1" = -pq ]; then
  shift
  case "$1" in
  -o) printf 'FAKE:%%s\n' '%s' > "$2" ;;
  '') printf 'FAKE:%%s\n' '%s' ;;
  *) exit 2 ;;
  esac
  exit 0
fi
case "$1" in
-o) printf 'FAKE:age1fixture\n' > "$2" ;;
-y) sed -n 's/^FAKE://p' "$2" ;;
*) exit 2 ;;
esac
`, initial, added), 0o700)
}

// classicStore turns a freshly initialized post-quantum store into one an
// older release created: a classic age identity and no PQ statement.
func classicStore(t *testing.T, runtime *Runtime) {
	t.Helper()
	identity, err := runtime.rawIdentity()
	if err != nil {
		t.Fatal(err)
	}
	identity.AgeRecipient = "age1fixture"
	payload, err := json.MarshalIndent(identity, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, runtime.identityFile, append(payload, '\n'), 0o600)
	testkit.WriteFile(t, runtime.ageIdentity, []byte("FAKE:age1fixture\n"), 0o600)
	if _, err := os.Lstat(runtime.agePQIdentity); !os.IsNotExist(err) {
		t.Fatalf("classic store has %s: %v", runtime.agePQIdentity, err)
	}
}

// writeOwnPQKey stores the fake PQ identity matching self.pq.
func writeOwnPQKey(t *testing.T, runtime *Runtime, self pqHost) {
	t.Helper()
	testkit.WriteFile(t, runtime.agePQIdentity, []byte("FAKE:"+self.pq+"\n"), 0o600)
}
