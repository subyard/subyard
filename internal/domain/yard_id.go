package domain

import "regexp"

// YardIDKey is the additive native marker of a yard's stable ID on its
// instance and on a project this installation owns.
const YardIDKey = "user.subyard.yard_id"

var yardIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// YardIDShape reports whether a value has the stable yard ID form, a
// lowercase UUID. Yard names of this form are refused.
func YardIDShape(value string) bool { return yardIDPattern.MatchString(value) }

// YardMarkerOwned decides native ownership from a marker map: by stable yard
// ID when both the marker and the yard carry one, otherwise by name.
func YardMarkerOwned(markers map[string]string, nameKey, name, id string) bool {
	if marker := markers[YardIDKey]; marker != "" && id != "" {
		return marker == id
	}
	return markers[nameKey] == name
}
