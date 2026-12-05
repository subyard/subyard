package testkit

import (
	"crypto/sha256"
	"strings"
)

// SyntheticPQRecipient is a deterministic, validly encoded age1pq1 recipient
// over 1216 bytes of seeded data; it is not a usable key.
func SyntheticPQRecipient(seed string) string {
	data := make([]byte, 0, 1216+sha256.Size)
	for counter := byte(0); len(data) < 1216; counter++ {
		digest := sha256.Sum256(append([]byte(seed), counter))
		data = append(data, digest[:]...)
	}
	return Bech32Encode("age1pq", data[:1216])
}

// Bech32Encode is a BIP 173 encoder without the 90-character limit, as age uses.
func Bech32Encode(hrp string, data []byte) string {
	const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	var values []byte
	accumulator, bits := uint32(0), uint(0)
	for _, item := range data {
		accumulator = accumulator<<8 | uint32(item)
		bits += 8
		for bits >= 5 {
			bits -= 5
			values = append(values, byte(accumulator>>bits&31))
		}
	}
	if bits > 0 {
		values = append(values, byte(accumulator<<(5-bits)&31))
	}
	var check []byte
	for index := range hrp {
		check = append(check, hrp[index]>>5)
	}
	check = append(check, 0)
	for index := range hrp {
		check = append(check, hrp[index]&31)
	}
	check = append(append(check, values...), 0, 0, 0, 0, 0, 0)
	generator := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	polymod := uint32(1)
	for _, value := range check {
		top := polymod >> 25
		polymod = (polymod&0x1ffffff)<<5 ^ uint32(value)
		for index := range generator {
			if top>>index&1 == 1 {
				polymod ^= generator[index]
			}
		}
	}
	polymod ^= 1
	for index := range 6 {
		values = append(values, byte(polymod>>(5*(5-index))&31))
	}
	var result strings.Builder
	result.WriteString(hrp + "1")
	for _, value := range values {
		result.WriteByte(charset[value])
	}
	return result.String()
}
