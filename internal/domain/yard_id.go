package domain

import "regexp"

// YardIDKey is the additive native marker of a yard's stable ID on its
// instance and on a project this installation owns.
const YardIDKey = "user.subyard.yard_id"

var yardIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// YardIDShape reports whether a value has the stable yard ID form, a
// lowercase UUID. Yard names of this form are refused.
func YardIDShape(value string) bool { return yardIDPattern.MatchString(value) }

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
