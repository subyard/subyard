package releaseruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/blang/semver/v4"
)

// UpdatePathInput carries the path a parent update is walking to the update
// it starts after its hop is ready. It only selects plan notices: every hop is
// still selected from the verified target's own table.
const UpdatePathInput = "SUBYARD_UPDATE_PATH"

// activeVersion returns the verified version of the current runtime.
func (runtime *Runtime) activeVersion(ctx context.Context, root string) (string, bool) {
	current, err := inspectRuntimeLink(root, "current")
	if err != nil || !current.present {
		return "", false
	}
	return runtime.releaseVersion(ctx, root, releasetransition.ReleaseID(strings.TrimPrefix(current.target, "releases/")))
}

// releaseVersion returns the verified version of a published release.
func (runtime *Runtime) releaseVersion(ctx context.Context, root string, release releasetransition.ReleaseID) (string, bool) {
	candidate := publishedCandidate{release: release, root: filepath.Join(root, "releases", string(release))}
	verified, err := runtime.verifyPublishedCandidate(ctx, candidate, root, nil)
	if err != nil {
		return "", false
	}
	defer verified.Close()
	return verified.version, true
}

// updatePath returns the versions from the active release through every hop
// the verified target's sealed table requires to the target, or nil for a
// direct update. A target without a table, or an active release the table
// does not cover, leaves admission to the target's own source policy.
func (runtime *Runtime) updatePath(ctx context.Context, parsed options, target *verifiedPublishedCandidate) ([]string, error) {
	if target.updatePathRaw == nil {
		return nil, nil
	}
	table, err := releasetransition.ParseUpdatePathTable(target.updatePathRaw)
	if err != nil {
		return nil, fmt.Errorf("release v%s has an invalid update path table: %w; keep the current release active and update to a corrected release", target.version, err)
	}
	active, ok := runtime.activeVersion(ctx, parsed.root)
	if !ok {
		return nil, nil
	}
	source, sourceErr := semver.Parse(active)
	destination, targetErr := semver.Parse(target.version)
	if sourceErr != nil || targetErr != nil || source.LT(semver.MustParse(table.MinimumSourceVersion)) || !source.LT(destination) {
		return nil, nil
	}
	hops, err := table.Hops(source, destination)
	if err != nil {
		return nil, fmt.Errorf("release v%s has an invalid update path table: %w; keep the current release active and update to a corrected release", target.version, err)
	}
	if len(hops) == 0 {
		return nil, nil
	}
	return append(append([]string{active}, hops...), target.version), nil
}

// offlineUpdatePathRefusals reports every hop whose release assets are not
// in the cache. The target's own assets were already read, and a resumed hop
// is already published.
func offlineUpdatePathRefusals(cache string, path []string, resumed string) error {
	var refusals []error
	for _, version := range path[1 : len(path)-1] {
		if version == resumed {
			continue
		}
		name := fmt.Sprintf("subyard-%s-%s-%s.tar.gz", version, goruntime.GOOS, goruntime.GOARCH)
		var missing []string
		for _, suffix := range []string{"", ".sha256", ".manifest.json", ".provenance.json"} {
			asset := filepath.Join(cache, version, name+suffix)
			if info, err := os.Lstat(asset); err != nil || !info.Mode().IsRegular() {
				missing = append(missing, asset)
			}
		}
		if len(missing) != 0 {
			refusals = append(refusals, fmt.Errorf(
				"offline update path %s needs release v%s; missing %s",
				releasetransition.RenderUpdatePath(path), version, strings.Join(missing, ", ")))
		}
	}
	return domain.CollectOrderedRefusals(refusals...)
}

// ResumedUnfinished reports an ordinary resume of an unfinished journal,
// which may be an interrupted hop of an update path.
func (prepared Prepared) ResumedUnfinished() bool { return prepared.newerRelease != nil }

// updatePathEligible excludes preparations that already name one exact
// release: a hop of a walk, a release tag pinned by the environment and a
// bootstrap draft. A completed-metadata admission binds its proof to the
// candidate the operator selected, after the installed release could not
// inspect itself; an automatic hop would rebind it to a release that may not
// support that admission, so the target's own source refusal stands.
func updatePathEligible(walking, tagPinned, bootstrapDraft, completedAdmission bool) bool {
	return !walking && !tagPinned && !bootstrapDraft && !completedAdmission
}

// unfinishedHop names the versions of an unfinished journal that a newer
// target would replace.
type unfinishedHop struct{ source, target string }

// forwardHop names a replaced journal that a walk may resume: only a forward
// update from a known older source. A rollback or an unknown source is never a
// hop, so the target makes its own decision.
func forwardHop(direction releasetransition.Direction, source, target string) unfinishedHop {
	from, sourceErr := semver.Parse(source)
	to, targetErr := semver.Parse(target)
	if direction != releasetransition.DirectionActivateTarget || sourceErr != nil || targetErr != nil || !from.LT(to) {
		return unfinishedHop{}
	}
	return unfinishedHop{source: source, target: target}
}

// updatePathSelection returns the path whose first hop this preparation
// selects, or nil for the target's own decision. A newer target that would
// replace an unfinished journal walks only when that journal is a hop of the
// path: the walk resumes it, rather than replacing it, then continues. Its
// target may be the first hop, or already active while it still reconciles.
func updatePathSelection(path []string, replacing bool, unfinished unfinishedHop) []string {
	switch {
	case len(path) < 3:
		return nil
	case !replacing:
		return path
	case unfinished.target == "":
		return nil
	case path[1] == unfinished.target:
		return path
	case path[0] == unfinished.target && unfinished.source != "":
		return append([]string{unfinished.source}, path...)
	default:
		return nil
	}
}

// withVersion replaces any requested version with version.
func withVersion(arguments []string, version string) []string {
	result := make([]string, 0, len(arguments)+2)
	for index := 0; index < len(arguments); index++ {
		if arguments[index] == "--version" {
			index++
			continue
		}
		result = append(result, arguments[index])
	}
	return append(result, "--version", version)
}

// updatePathNotices explains a hop this update performs and, for an update a
// previous hop started toward the same final target, the rollback target it retires.
func updatePathNotices(path []string, inherited string, target string) []string {
	if len(path) != 0 {
		target = path[len(path)-1]
	}
	var notices []string
	if len(path) > 2 {
		notices = append(notices, fmt.Sprintf(
			"update path %s: this update activates v%s; once it is ready, the yard update of v%s continues to v%s",
			releasetransition.RenderUpdatePath(path), path[1], path[1], path[len(path)-1]))
	}
	if parent := strings.Split(inherited, ","); len(parent) > 2 && parent[len(parent)-1] == target &&
		!slices.ContainsFunc(parent, func(version string) bool { _, err := semver.Parse(version); return err != nil }) {
		notices = append(notices, fmt.Sprintf("rollback to v%s will no longer be available", parent[0]))
	}
	return notices
}
