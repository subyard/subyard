package credential

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
)

const (
	// PQStatementKind and PQStatementNamespace fix the version 1 statement
	// contract documented in docs/keys.md; a later format uses new names.
	PQStatementKind      = "age-pq-recipient"
	PQStatementNamespace = "subyard-keys-pq-recipient-v1"
	pqRecipientPrefix    = "age1pq1"
	pqRecipientBytes     = 1216 // ML-KEM-768 encapsulation key and X25519 share.
	// PQRecipientLength is the exact text length of an age1pq1 recipient.
	PQRecipientLength = len("age1pq1") + (pqRecipientBytes*8+4)/5 + 6
)

// PQStatement binds a host's set-once post-quantum age recipient to its
// unchanged classic recipient and Ed25519 signing key.
type PQStatement struct {
	SchemaVersion int    `json:"schemaVersion"`
	Kind          string `json:"kind"`
	ActorID       string `json:"actorId"`
	AgeRecipient  string `json:"ageRecipient"`
	SigningPublic string `json:"signingPublic"`
	PQRecipient   string `json:"pqRecipient"`
}

// IsPQRecipient classifies an age recipient by its prefix; bech32 data never
// contains "1", so the prefix is unambiguous.
func IsPQRecipient(recipient string) bool { return strings.HasPrefix(recipient, pqRecipientPrefix) }

// ValidatePQRecipient checks the prefix, exact length and bech32 checksum.
func ValidatePQRecipient(recipient string) error {
	if !IsPQRecipient(recipient) || len(recipient) != PQRecipientLength {
		return errors.New("post-quantum age recipient has an invalid prefix or length")
	}
	data, err := bech32Decode(recipient, "age1pq")
	if err != nil || len(data) != pqRecipientBytes {
		return errors.New("post-quantum age recipient has an invalid bech32 encoding")
	}
	return nil
}

// CanonicalPQStatement returns the only accepted byte form: one compact JSON
// line in field order, without HTML escaping, ending in a newline.
func CanonicalPQStatement(statement PQStatement) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(statement); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// ParsePQStatement accepts a version 1 statement only in canonical bytes.
func ParsePQStatement(payload []byte) (PQStatement, error) {
	var statement PQStatement
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&statement); err != nil {
		return PQStatement{}, fmt.Errorf("post-quantum statement is not valid JSON: %w", err)
	}
	canonical, err := CanonicalPQStatement(statement)
	if err != nil || !bytes.Equal(canonical, payload) {
		return PQStatement{}, errors.New("post-quantum statement is not in canonical form")
	}
	if statement.SchemaVersion != 1 || statement.Kind != PQStatementKind || !domain.SafeID(statement.ActorID) ||
		!strings.HasPrefix(statement.AgeRecipient, "age1") || IsPQRecipient(statement.AgeRecipient) ||
		!strings.HasPrefix(statement.SigningPublic, "ssh-ed25519 ") ||
		strings.ContainsAny(statement.AgeRecipient+statement.SigningPublic, "\r\n\x00") {
		return PQStatement{}, errors.New("post-quantum statement fields are invalid")
	}
	if err := ValidatePQRecipient(statement.PQRecipient); err != nil {
		return PQStatement{}, err
	}
	return statement, nil
}

// RecipientSets returns the two accepted recipient sets of a record: the
// classic set, and the post-quantum set when every actor has a PQ recipient.
// pq maps an actor to its PQ recipient; an actor whose classic recipient is
// already PQ (a PQ-only installation) uses it in both sets.
func RecipientSets(actors []string, classic, pq map[string]string) (classicSet, pqSet []string, pqComplete bool, err error) {
	pqComplete = len(actors) != 0
	for _, actor := range actors {
		recipient, found := classic[actor]
		if !found {
			return nil, nil, false, fmt.Errorf("no age recipient enrolled for actor %q", actor)
		}
		classicSet = append(classicSet, recipient)
		switch {
		case IsPQRecipient(recipient):
			pqSet = append(pqSet, recipient)
		case pq[actor] != "":
			pqSet = append(pqSet, pq[actor])
		default:
			pqComplete = false
		}
	}
	slices.Sort(classicSet)
	slices.Sort(pqSet)
	if !pqComplete {
		pqSet = nil
	}
	return slices.Compact(classicSet), slices.Compact(pqSet), pqComplete, nil
}

// IsPQRecordSet reports whether every ciphertext recipient is post-quantum.
func IsPQRecordSet(recipients []string) bool {
	if len(recipients) == 0 {
		return false
	}
	for _, recipient := range recipients {
		if !IsPQRecipient(recipient) {
			return false
		}
	}
	return true
}

// SuccessorUsesPQ decides a revision's class. A value that comes from a
// post-quantum revision (every parent, or a source the value is taken from)
// stays post-quantum and is refused rather than re-encrypted classic when a
// recipient lacks a PQ recipient. Otherwise the revision is post-quantum only
// when upgrade is set (a new value written while the whole ledger can use PQ)
// and every recipient has a PQ recipient.
func SuccessorUsesPQ(parentsPQ, sourcesPQ []bool, pqComplete, upgrade bool) (bool, error) {
	if len(parentsPQ) != 0 && !slices.Contains(parentsPQ, false) || slices.Contains(sourcesPQ, true) {
		if !pqComplete {
			return false, errors.New("a recipient has no post-quantum age recipient; update that peer before changing this post-quantum credential")
		}
		return true, nil
	}
	return upgrade && pqComplete, nil
}

const bech32Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// bech32Decode verifies a lowercase BIP 173 string of any length, as age uses
// for PQ recipients, and returns its 8-bit data.
func bech32Decode(value, hrp string) ([]byte, error) {
	if value != strings.ToLower(value) || !strings.HasPrefix(value, hrp+"1") || len(value) < len(hrp)+7 {
		return nil, errors.New("invalid bech32 prefix")
	}
	encoded := value[len(hrp)+1:]
	values := make([]byte, len(encoded))
	for index := range encoded {
		position := strings.IndexByte(bech32Charset, encoded[index])
		if position < 0 {
			return nil, errors.New("invalid bech32 character")
		}
		values[index] = byte(position)
	}
	check := make([]byte, 0, 2*len(hrp)+1+len(values))
	for index := range hrp {
		check = append(check, hrp[index]>>5)
	}
	check = append(check, 0)
	for index := range hrp {
		check = append(check, hrp[index]&31)
	}
	if bech32Polymod(append(check, values...)) != 1 {
		return nil, errors.New("invalid bech32 checksum")
	}
	var result []byte
	accumulator, bits := uint32(0), uint(0)
	for _, item := range values[:len(values)-6] {
		accumulator = accumulator<<5 | uint32(item)
		bits += 5
		if bits >= 8 {
			bits -= 8
			result = append(result, byte(accumulator>>bits))
		}
	}
	if bits >= 5 || accumulator&(1<<bits-1) != 0 {
		return nil, errors.New("invalid bech32 padding")
	}
	return result, nil
}

func bech32Polymod(values []byte) uint32 {
	generator := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	checksum := uint32(1)
	for _, value := range values {
		top := checksum >> 25
		checksum = (checksum&0x1ffffff)<<5 ^ uint32(value)
		for index := range generator {
			if top>>index&1 == 1 {
				checksum ^= generator[index]
			}
		}
	}
	return checksum
}
