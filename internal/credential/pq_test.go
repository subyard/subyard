package credential

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

var syntheticPQRecipient = testkit.SyntheticPQRecipient

func TestPQRecipientValidationPinsTypeLengthAndChecksum(t *testing.T) {
	recipient := syntheticPQRecipient("one")
	if PQRecipientLength != 1959 || len(recipient) != PQRecipientLength {
		t.Fatalf("PQ recipient length = %d/%d", PQRecipientLength, len(recipient))
	}
	if err := ValidatePQRecipient(recipient); err != nil || !IsPQRecipient(recipient) {
		t.Fatalf("valid PQ recipient rejected: %v", err)
	}
	if IsPQRecipient("age1qyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqszqgpqyqs3290gq") {
		t.Fatal("classic recipient classified as post-quantum")
	}
	flipped := []byte(recipient)
	flipped[100] = map[bool]byte{true: 'p', false: 'q'}[flipped[100] == 'q']
	for name, value := range map[string]string{
		"checksum":  string(flipped),
		"uppercase": strings.ToUpper(recipient[:10]) + recipient[10:],
		"short":     recipient[:len(recipient)-1],
		"classic":   "age1" + recipient[7:],
		"character": recipient[:50] + "b" + recipient[51:],
	} {
		if err := ValidatePQRecipient(value); err == nil {
			t.Fatalf("%s variant accepted", name)
		}
	}
}

func TestPQRecipientLengthMatchesShippedAgeTool(t *testing.T) {
	keygen := os.Getenv("SUBYARD_AGE_KEYGEN_BIN")
	if keygen == "" {
		if home := os.Getenv("SUBYARD_HOME"); home != "" {
			keygen = filepath.Join(home, "tools", "bin", "age-keygen")
		}
	}
	if _, err := os.Stat(keygen); keygen == "" || err != nil {
		t.Skip("the pinned age-keygen is not installed")
	}
	identity := filepath.Join(testkit.TempDir(t), "age-pq.txt")
	if output, err := exec.Command(keygen, "-pq", "-o", identity).CombinedOutput(); err != nil {
		t.Fatalf("age-keygen -pq: %v %s", err, output)
	}
	recipient, err := exec.Command(keygen, "-y", identity).Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidatePQRecipient(strings.TrimSpace(string(recipient))); err != nil {
		t.Fatalf("shipped age PQ recipient rejected: %v (%d bytes)", err, len(bytes.TrimSpace(recipient)))
	}
}

func TestPQStatementAcceptsOnlyCanonicalBytes(t *testing.T) {
	statement := PQStatement{
		SchemaVersion: 1, Kind: PQStatementKind, ActorID: "host-a", AgeRecipient: "age1classic",
		SigningPublic: "ssh-ed25519 AAAAkey subyard-credentials-host<&>", PQRecipient: syntheticPQRecipient("a"),
	}
	canonical, err := CanonicalPQStatement(statement)
	if err != nil || bytes.Contains(canonical, []byte(`\u003c`)) || !bytes.HasSuffix(canonical, []byte("}\n")) ||
		!bytes.HasPrefix(canonical, []byte(`{"schemaVersion":1,"kind":"age-pq-recipient","actorId":"host-a",`)) {
		t.Fatalf("canonical statement = %q, %v", canonical, err)
	}
	if parsed, err := ParsePQStatement(canonical); err != nil || parsed != statement {
		t.Fatalf("canonical statement rejected: %#v %v", parsed, err)
	}
	pqClassic := statement
	pqClassic.AgeRecipient = syntheticPQRecipient("b")
	invalidPQ := statement
	invalidPQ.PQRecipient = "age1pq1short"
	for name, payload := range map[string][]byte{
		"no newline":    bytes.TrimSuffix(canonical, []byte("\n")),
		"indented":      bytes.Replace(canonical, []byte(`{"schemaVersion"`), []byte(`{ "schemaVersion"`), 1),
		"html escaped":  bytes.Replace(canonical, []byte("<&>"), []byte(`\u003c\u0026\u003e`), 1),
		"unknown field": bytes.Replace(canonical, []byte(`}`), []byte(`,"time":1}`), 1),
		"pq classic":    mustCanonical(t, pqClassic),
		"invalid pq":    mustCanonical(t, invalidPQ),
	} {
		if _, err := ParsePQStatement(payload); err == nil {
			t.Fatalf("%s statement accepted", name)
		}
	}
}

func mustCanonical(t *testing.T, statement PQStatement) []byte {
	t.Helper()
	payload, err := CanonicalPQStatement(statement)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestRecipientSetsAndSuccessorClass(t *testing.T) {
	pqA, pqB, pqOnly := syntheticPQRecipient("a"), syntheticPQRecipient("b"), syntheticPQRecipient("c")
	classic := map[string]string{"a": "age1a", "b": "age1b", "c": pqOnly}
	classicSet, pqSet, complete, err := RecipientSets([]string{"a", "c"}, classic, map[string]string{"a": pqA})
	if err != nil || !complete || strings.Join(classicSet, ",") != strings.Join(sorted("age1a", pqOnly), ",") ||
		strings.Join(pqSet, ",") != strings.Join(sorted(pqA, pqOnly), ",") {
		t.Fatalf("sets classic=%v pq=%v complete=%v err=%v", classicSet, pqSet, complete, err)
	}
	if _, pqSet, complete, err := RecipientSets([]string{"a", "b"}, classic, map[string]string{"a": pqA}); err != nil || complete || pqSet != nil {
		t.Fatalf("incomplete PQ set = %v complete=%v err=%v", pqSet, complete, err)
	}
	if _, _, _, err := RecipientSets([]string{"unknown"}, classic, nil); err == nil {
		t.Fatal("unknown actor resolved")
	}
	if !IsPQRecordSet([]string{pqA, pqB}) || IsPQRecordSet([]string{pqA, "age1b"}) || IsPQRecordSet(nil) {
		t.Fatal("record class misclassified")
	}
	for _, test := range []struct {
		parents, sources  []bool
		complete, upgrade bool
		pq, fail          bool
	}{
		{nil, nil, true, false, false, false},
		{nil, nil, true, true, true, false},
		{nil, nil, false, true, false, false},
		{[]bool{false}, nil, true, true, true, false},
		{[]bool{true, false}, nil, true, false, false, false},
		{[]bool{true, false}, nil, true, true, true, false},
		{[]bool{true, false}, nil, false, true, false, false},
		{[]bool{true, false}, []bool{true}, true, false, true, false},
		{[]bool{true, false}, []bool{true}, false, true, false, true},
		{[]bool{false, false}, []bool{false}, true, false, false, false},
		{[]bool{false}, []bool{true}, false, false, false, true},
		{[]bool{true, true}, nil, true, false, true, false},
		{[]bool{true}, nil, false, false, false, true},
		{[]bool{true}, nil, false, true, false, true},
	} {
		pq, err := SuccessorUsesPQ(test.parents, test.sources, test.complete, test.upgrade)
		if pq != test.pq || (err != nil) != test.fail {
			t.Fatalf("SuccessorUsesPQ(%v,%v,%v,%v)=%v,%v", test.parents, test.sources, test.complete, test.upgrade, pq, err)
		}
	}
}

func sorted(values ...string) []string {
	if values[0] > values[1] {
		values[0], values[1] = values[1], values[0]
	}
	return values
}
