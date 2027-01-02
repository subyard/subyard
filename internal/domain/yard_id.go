package domain

import (
	"regexp"
	"strings"
)

// YardIDKey is the additive native marker of a yard's stable ID on its
// instance and on a project this installation owns.
const YardIDKey = "user.subyard.yard_id"

// AccessPairKey, with a yard's ID, marks on another yard's project that
// `access add --from-yard` opened the network pair from that yard, so a
// revoke may close it.
const AccessPairKey = "user.subyard.access_pair."

var yardIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// YardIDShape reports whether a value has the stable yard ID form, a
// lowercase UUID. Yard names of this form are refused.
func YardIDShape(value string) bool { return yardIDPattern.MatchString(value) }

// AdditiveProjectMarker reports whether a project key is a well-formed marker
// that makes no ownership claim and may appear on any yard's project.
func AdditiveProjectMarker(key, value string) bool {
	source, pair := strings.CutPrefix(key, AccessPairKey)
	return key == YardIDKey && YardIDShape(value) || pair && YardIDShape(source)
}

// YardMarkerOwned decides native ownership from a marker map. The name marker
// stays authoritative; when both the marker and the yard carry a stable ID,
// they must also agree, so a copied identity record never claims another
// yard's native state.
func YardMarkerOwned(markers map[string]string, nameKey, name, id string) bool {
	if markers[nameKey] != name {
		return false
	}
	marker := markers[YardIDKey]
	return marker == "" || id == "" || marker == id
}
