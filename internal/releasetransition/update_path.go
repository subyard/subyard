package releasetransition

import (
	"strconv"
	"strings"

	"github.com/blang/semver/v4"
)

const (
	UpdatePathSchemaV1 = 1
	MaxUpdatePathBytes = 16 << 10
)

// UpdatePathTable is a release's sealed config/release-update-path.json. An
// installed release below a boundary's Anchor first updates to its Hop, a
// published release that still admits the previous epoch. Boundaries ascend
// and are append-only, so the newest release's table names the whole chain
// from any source at or above MinimumSourceVersion.
type UpdatePathTable struct {
	SchemaVersion        int                  `json:"schemaVersion"`
	MinimumSourceVersion string               `json:"minimumSourceVersion"`
	Boundaries           []UpdatePathBoundary `json:"boundaries"`
}

type UpdatePathBoundary struct {
	Anchor string `json:"anchor"`
	Hop    string `json:"hop"`
}

func canonicalVersion(value, field string) (semver.Version, error) {
	version, err := semver.Parse(value)
	if err != nil || version.String() != value || len(version.Pre) != 0 || len(version.Build) != 0 {
		return semver.Version{}, invalid("update path %s must be a release version", field)
	}
	return version, nil
}

// ParseUpdatePathTable validates one sealed table.
func ParseUpdatePathTable(payload []byte) (UpdatePathTable, error) {
	var table UpdatePathTable
	if err := decodeBoundedRecord(payload, MaxUpdatePathBytes, &table); err != nil {
		return UpdatePathTable{}, invalid("decode update path table: %v", err)
	}
	if table.SchemaVersion != UpdatePathSchemaV1 {
		return UpdatePathTable{}, invalid("unsupported update path schema %d", table.SchemaVersion)
	}
	minimum, err := canonicalVersion(table.MinimumSourceVersion, "minimum source")
	if err != nil {
		return UpdatePathTable{}, err
	}
	if len(table.Boundaries) == 0 {
		return UpdatePathTable{}, invalid("update path table needs at least one boundary")
	}
	previousAnchor, previousHop := minimum, minimum
	for index, boundary := range table.Boundaries {
		anchor, err := canonicalVersion(boundary.Anchor, "anchor")
		if err != nil {
			return UpdatePathTable{}, err
		}
		hop, err := canonicalVersion(boundary.Hop, "hop")
		if err != nil {
			return UpdatePathTable{}, err
		}
		if !anchor.GT(previousAnchor) || hop.LT(anchor) || index > 0 && !hop.GT(previousHop) {
			return UpdatePathTable{}, invalid("update path anchors must ascend above the minimum source, each hop at least its anchor and above the previous hop")
		}
		previousAnchor, previousHop = anchor, hop
	}
	return table, nil
}

// Anchor is the oldest source a direct update to the table's release accepts.
func (table UpdatePathTable) Anchor() string {
	return table.Boundaries[len(table.Boundaries)-1].Anchor
}

// Hops returns the intermediate releases from source in order. Each hop is
// below target; a hop equal to target is the target itself. A source below the
// minimum, or a table naming a hop above target, has no path.
func (table UpdatePathTable) Hops(source, target semver.Version) ([]string, error) {
	if source.LT(semver.MustParse(table.MinimumSourceVersion)) {
		return nil, invalid("installed v%s predates the supported update path from v%s", source, table.MinimumSourceVersion)
	}
	var hops []string
	for _, boundary := range table.Boundaries {
		if !source.LT(semver.MustParse(boundary.Anchor)) {
			continue
		}
		hop := semver.MustParse(boundary.Hop)
		if hop.GT(target) {
			return nil, invalid("update path hop v%s is newer than its target v%s", hop, target)
		}
		if hop.EQ(target) {
			break
		}
		hops = append(hops, boundary.Hop)
		source = hop
	}
	return hops, nil
}

// RenderUpdatePath prints a path of versions as "vA -> vH -> vT, N steps".
func RenderUpdatePath(path []string) string {
	steps := len(path) - 1
	unit := "steps"
	if steps == 1 {
		unit = "step"
	}
	return "v" + strings.Join(path, " -> v") + ", " + strconv.Itoa(steps) + " " + unit
}
