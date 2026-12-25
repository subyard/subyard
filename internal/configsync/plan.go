package configsync

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

func BuildPlan(options Options) (Plan, error) {
	if options.SourceRoot == "" || options.ConfigHome == "" ||
		options.RepositoryRoot == "" || options.OperatorHome == "" {
		return Plan{}, errors.New("source root, config root, repository root and operator home are required")
	}
	if !options.ConfigLocked {
		unlock, err := config.LockRoot(options.ConfigHome, false)
		if err != nil {
			return Plan{}, err
		}
		defer unlock()
		options.ConfigLocked = true
	}
	catalog, err := config.LoadCatalog(options.RepositoryRoot)
	if err != nil {
		return Plan{}, err
	}
	if err := validateExistingConfigurationRoot(options.ConfigHome); err != nil {
		return Plan{}, err
	}
	if err := validateConfigurationAncestors(
		options.ConfigHome, TransactionPath(options.ConfigHome),
	); err != nil {
		return Plan{}, err
	}
	if _, err := os.Lstat(TransactionPath(options.ConfigHome)); err == nil {
		return Plan{}, ErrRecoveryPending
	} else if !errors.Is(err, os.ErrNotExist) {
		return Plan{}, err
	}
	if _, err := os.Lstat(HostIDRenameTransactionPath(options.ConfigHome)); err == nil {
		return Plan{}, ErrRecoveryPending
	} else if !errors.Is(err, os.ErrNotExist) {
		return Plan{}, err
	}
	hostID, initializeHostID, err := ResolveHostID(options.ConfigHome, options.Environment)
	if err != nil {
		return Plan{}, err
	}
	source, sourceErr := readSource(options, hostID, catalog)
	previous, err := readManifest(options.ConfigHome)
	if err != nil {
		return Plan{}, domain.CollectRefusals(sourceErr, err)
	}
	if previous.SchemaVersion != 0 && previous.HostID != hostID {
		return Plan{}, domain.CollectRefusals(sourceErr, fmt.Errorf(
			"managed configuration belongs to owner host %q, not %q", previous.HostID, hostID,
		))
	}
	var identityErr error
	if source.commonInputsRead {
		identityErr = guardHostSourceIdentity(source.root, hostID, previous)
		if identityErr != nil {
			// The selected owner subtree is not the one the preserved settings came from.
			source.commonInputsRead = false
		}
	}
	// A yard the source renamed and its new name are one yard until yard
	// rename adopts it: the pair this sync applies and the pairs earlier
	// syncs kept pending.
	pair, renaming := sourceRenamePair(options.ConfigHome, source, previous)
	options.pendingRenames, err = PendingYardSourceRenames(options.ConfigHome)
	if err != nil {
		return Plan{}, err
	}
	if renaming {
		options.pendingRenames = append(options.pendingRenames, pair)
	}
	var legacyContexts []config.Loaded
	inspection := options
	inspection.inspectionOnly = true
	candidateErr := validateCandidate(inspection, source, previous, catalog, &legacyContexts)
	if errors.Is(candidateErr, errIncompleteCandidate) && (sourceErr != nil || identityErr != nil) {
		candidateErr = nil
	}
	if candidateErr != nil {
		candidateErr = fmt.Errorf("candidate configuration: %w", candidateErr)
	}
	if err := domain.CollectRefusals(sourceErr, identityErr, candidateErr); err != nil {
		return Plan{}, err
	}
	allowedAssets := map[string]bool{}
	for _, mapping := range options.FileSettings {
		allowedAssets[filepath.ToSlash(filepath.Clean(mapping.Relative))] = true
	}
	localDesired, overrides, cleanup, err := prepareLocalSSHPorts(options, &source, previous, legacyContexts)
	if err != nil {
		return Plan{}, err
	}
	defer cleanup()
	validation := options
	validation.validationOverrides = overrides
	if err := validateCandidate(validation, source, previous, catalog); err != nil {
		return Plan{}, fmt.Errorf("local SSH port migration candidate: %w", err)
	}
	plan := Plan{
		SourceRoot: source.root, SourceID: source.id, SourceCommit: source.commit,
		SourceDigest: source.digest, HostID: hostID, InitializeHostID: initializeHostID,
		PreviousGeneration: previous.Generation, Generation: previous.Generation + 1,
		Adopt: options.Adopt, options: options, desired: source.files, previous: previous,
		localDesired: localDesired,
	}
	plan.localInputs, err = observeLocalInputs(options.ConfigHome, source, previous)
	if err != nil {
		return Plan{}, err
	}
	previousFiles := make(map[string]ManagedFile, len(previous.Files))
	for _, file := range previous.Files {
		if !safeRelative(file.Path) {
			return Plan{}, fmt.Errorf("managed manifest contains unsafe path %q", file.Path)
		}
		if _, duplicate := previousFiles[file.Path]; duplicate {
			return Plan{}, fmt.Errorf("managed manifest repeats path %q", file.Path)
		}
		previousFiles[file.Path] = file
	}
	if previous.SchemaVersion == 1 {
		for _, file := range previous.Files {
			if _, pinned := localDesired[file.Path]; pinned {
				delete(previousFiles, file.Path)
				continue
			}
			delete(previousFiles, file.Path)
			target := filepath.Join(options.ConfigHome, filepath.FromSlash(file.Path))
			snapshot, err := config.ReadPersistentFileSnapshot(options.ConfigHome, target)
			if err != nil {
				return Plan{}, err
			}
			if !snapshot.Exists {
				if err := guardDeletedGitYard(options, source, previous, file.Path); err != nil {
					return Plan{}, err
				}
				continue
			}
			live := liveFile{Digest: digestBytes(snapshot.Content), Mode: snapshot.Identity.Mode & 0o777, content: snapshot.Content}
			if live.Digest != file.Digest || live.Mode != file.Mode {
				plan.Changes = append(plan.Changes, Change{
					Path: file.Path, Action: "retain-local", BeforeDigest: live.Digest,
					AfterDigest: live.Digest, Mode: live.Mode,
					Detail: "preserve changed legacy setting as a local override; relinquish Git ownership",
				})
				continue
			}
			if err := guardDeletedGitYard(options, source, previous, file.Path); err != nil {
				return Plan{}, err
			}
			plan.Changes = append(plan.Changes, Change{
				Path: file.Path, Action: "delete", BeforeDigest: live.Digest, Mode: live.Mode,
				Applications: applicationsWithPrevious(catalog, allowedAssets, file.Path, live.content, nil),
				Detail:       "move unchanged legacy setting to Git fallback storage",
			})
		}
	}
	desiredPaths := make([]string, 0, len(source.files))
	for path := range source.files {
		desiredPaths = append(desiredPaths, path)
	}
	sort.Strings(desiredPaths)
	for _, path := range desiredPaths {
		desired := source.files[path]
		target := filepath.Join(options.ConfigHome, filepath.FromSlash(path))
		live, exists, err := inspectLiveFile(options.ConfigHome, target)
		if err != nil {
			return Plan{}, err
		}
		applications := applicationsWithPrevious(catalog, allowedAssets, path, live.content, desired.Applications)
		managed, wasManaged := previousFiles[path]
		if !wasManaged {
			if exists && !options.Adopt {
				return Plan{}, fmt.Errorf(
					"unmanaged target %s already exists; repeat with --adopt after reviewing the exact plan",
					path,
				)
			}
			action, detail := "add", ""
			if exists && live.Digest == desired.Digest && live.Mode == desired.Mode {
				action, detail = "adopt", "existing content is identical"
			} else if exists {
				action, detail = "adopt-update", "existing unmanaged content differs"
			}
			plan.Changes = append(plan.Changes, Change{
				Path: path, Action: action, BeforeDigest: live.Digest,
				AfterDigest: desired.Digest, Mode: desired.Mode,
				Applications: applications, Detail: detail,
			})
			continue
		}
		delete(previousFiles, path)
		switch {
		case !exists:
			plan.Changes = append(plan.Changes, Change{
				Path: path, Action: "restore-missing", BeforeDigest: managed.Digest,
				AfterDigest: desired.Digest, Mode: desired.Mode,
				Applications: applications,
			})
		case live.Digest != managed.Digest || live.Mode != managed.Mode:
			action := "restore-drift"
			detail := "local managed content changed"
			if live.Digest == desired.Digest && live.Mode == desired.Mode {
				action = "record-converged"
				detail = "live content already matches the new source"
			}
			plan.Changes = append(plan.Changes, Change{
				Path: path, Action: action, BeforeDigest: live.Digest,
				AfterDigest: desired.Digest, Mode: desired.Mode,
				Applications: applications, Detail: detail,
			})
		case live.Digest != desired.Digest || live.Mode != desired.Mode:
			plan.Changes = append(plan.Changes, Change{
				Path: path, Action: "update", BeforeDigest: live.Digest,
				AfterDigest: desired.Digest, Mode: desired.Mode,
				Applications: applications,
			})
		}
	}
	removed := make([]string, 0, len(previousFiles))
	for path, desired := range localDesired {
		live, exists, err := inspectLiveFile(options.ConfigHome, filepath.Join(options.ConfigHome, filepath.FromSlash(path)), true)
		if err != nil {
			return Plan{}, err
		}
		if !exists || live.Digest != desired.Digest || live.Mode != desired.Mode {
			plan.Changes = append(plan.Changes, Change{Path: path, Action: "localize-ssh-port", BeforeDigest: live.Digest, AfterDigest: desired.Digest, Mode: desired.Mode,
				Applications: []config.SettingApplication{config.SettingNextCommand}, Detail: "preserve the existing effective SSH port in local yard settings; remove legacy SSH_PORT from owned Git cache"})
		}
	}
	for path := range previousFiles {
		removed = append(removed, path)
	}
	sort.Strings(removed)
	for _, path := range removed {
		managed := previousFiles[path]
		target := filepath.Join(options.ConfigHome, filepath.FromSlash(path))
		live, exists, err := inspectLiveFile(options.ConfigHome, target)
		if err != nil {
			return Plan{}, err
		}
		if guardErr := guardDeletedGitYard(options, source, previous, path); guardErr != nil || renaming && path == yardDefinitionPath(pair.Old) {
			// The renamed yard stays registered under its old name: a yard
			// with state but no local registration gets an empty one.
			if !renaming || path != yardDefinitionPath(pair.Old) {
				return Plan{}, guardErr
			}
			files := []struct{ relative, content, detail string }{{
				filepath.ToSlash(strings.TrimPrefix(config.PendingYardSourceRenamePath("", pair.Old), "/")), pair.New + "\n",
				"record the source rename of yard " + pair.Old + " to " + pair.New + " until yard rename adopts it",
			}}
			if guardErr != nil {
				files = append(files, struct{ relative, content, detail string }{
					filepath.ToSlash(filepath.Join("yards", pair.Old, "config.env")), "",
					"keep yard " + pair.Old + " registered with its state until yard rename adopts the renamed source settings",
				})
			}
			if guardErr != nil || localYardRegistered(options.ConfigHome, pair.Old) {
				for _, file := range files {
					change, candidate, err := keepChange(options.ConfigHome, file.relative, []byte(file.content), file.detail)
					if err != nil {
						return Plan{}, err
					}
					if plan.localDesired == nil {
						plan.localDesired = map[string]candidateFile{}
					}
					plan.localDesired[change.Path] = candidate
					plan.Changes = append(plan.Changes, change)
				}
			}
		}
		applications := applicationsWithPrevious(catalog, allowedAssets, path, live.content, nil)
		action, detail := "delete", ""
		if !exists {
			action, detail = "record-deleted", "managed live path is already missing"
			if len(applications) == 0 {
				// The missing managed scalar may still have an applied guest effect.
				applications = []config.SettingApplication{config.SettingYardInit}
			}
		} else if live.Digest != managed.Digest || live.Mode != managed.Mode {
			return Plan{}, fmt.Errorf(
				"managed target %s has local drift and cannot be deleted", path,
			)
		}
		plan.Changes = append(plan.Changes, Change{
			Path: path, Action: action, BeforeDigest: managed.Digest, Mode: managed.Mode,
			Applications: applications, Detail: detail,
		})
	}
	sort.Slice(plan.Changes, func(left, right int) bool {
		return plan.Changes[left].Path < plan.Changes[right].Path
	})
	plan.ManifestChanged = initializeHostID || previous.SchemaVersion != manifestSchema ||
		previous.SourceID != source.id || previous.SourceCommit != source.commit ||
		previous.SourceDigest != source.digest || len(plan.Changes) != 0
	if !plan.ManifestChanged {
		plan.Generation = previous.Generation
	}
	plan.Digest = planDigest(plan)
	return plan, nil
}

// ErrCacheDiffers refuses a scalar edit that would also publish other content.
var ErrCacheDiffers = errors.New("the Git cache has differences outside this scalar edit. Run yard config sync pull before retrying")

// CheckScalarPublication proves that the full sync plan has exactly the file
// changes the scalar editor would make to the live cache.
func (plan Plan) CheckScalarPublication(target string, edit func(string, []byte) ([]byte, error)) error {
	target = gitSettingsPath(target)
	for _, change := range plan.Changes {
		if change.Path != target {
			return ErrCacheDiffers
		}
		candidate, exists := plan.desired[target]
		if !exists {
			return ErrCacheDiffers
		}
		path := filepath.Join(plan.options.ConfigHome, filepath.FromSlash(target))
		before, err := config.ReadPersistentFileSnapshot(plan.options.ConfigHome, path)
		if err != nil {
			return err
		}
		if (before.Exists && digestBytes(before.Content) != change.BeforeDigest) ||
			(!before.Exists && change.BeforeDigest != "") {
			return ErrPlanStale
		}
		if before.Exists && before.Identity.Mode&0o777 != candidate.Mode {
			return ErrCacheDiffers
		}
		expected, err := edit(path, before.Content)
		if err != nil {
			return err
		}
		if !bytes.Equal(expected, candidate.Content) {
			return ErrCacheDiffers
		}
	}
	return nil
}

func guardDeletedYardDefinition(options Options, path string) error {
	yard, definition := deletedYardDefinition(path)
	if !definition || options.YardInUse == nil {
		return nil
	}
	reason, inUse, err := options.YardInUse(yard)
	if err != nil {
		return fmt.Errorf("check yard %s deletion: %w", yard, err)
	}
	if inUse {
		return fmt.Errorf(
			"cannot delete yard %s definition while authoritative state exists: %s",
			yard, reason,
		)
	}
	return nil
}

func validateCandidate(
	options Options,
	source sourceSnapshot,
	previous Manifest,
	catalog config.Catalog,
	capture ...*[]config.Loaded,
) error {
	excluded, err := legacyLocalExclusions(options.ConfigHome, previous)
	if err != nil {
		return err
	}
	selectLocal := func(target string) (string, error) {
		path := filepath.Join(options.ConfigHome, filepath.FromSlash(target))
		if _, overridden := options.validationOverrides[path]; overridden {
			return path, nil
		}
		if excluded[path] {
			return "", nil
		}
		live, err := observeLocalInput(options.ConfigHome, target)
		if err != nil {
			return "", err
		}
		if live.Exists {
			return path, nil
		}
		return "", nil
	}
	selectGit := func(target string) string {
		if candidate, ok := source.files[gitSettingsPath(target)]; ok {
			return candidate.SourcePath
		}
		return ""
	}
	shared, sharedErr := selectLocal("overrides/shared/config.env")
	host, hostErr := selectLocal("config.env")
	localYards, yardErr := candidateLocalYards(options.ConfigHome, source, excluded)
	refusals := []error{sharedErr, hostErr, yardErr}
	if localYards == nil {
		localYards = map[string]string{}
	}
	gitYards := map[string]string{}
	yardNames := slices.DeleteFunc(slices.Sorted(maps.Keys(localYards)), func(name string) bool { return name == "default" })
	assetYards := append([]string{"default"}, yardNames...)
	for _, name := range assetYards {
		target := filepath.ToSlash(filepath.Join("yards", name, "config.env"))
		// SSH port migration may stage a new registration for a Git-only yard.
		if localYards[name] == "" {
			path := filepath.Join(options.ConfigHome, filepath.FromSlash(target))
			if _, overridden := options.validationOverrides[path]; overridden {
				localYards[name] = path
			}
		}
		gitYards[name] = selectGit(target)
	}
	environment := candidateEnvironment(options.Environment, options.ConfigHome, catalog)
	layerPaths := &config.LayerPaths{
		SharedSettings: shared, HostSettings: host, YardSettings: localYards,
		GitSharedSettings: selectGit("overrides/shared/config.env"),
		GitHostSettings:   selectGit("config.env"), GitYardSettings: gitYards,
		SharedAssets:    filepath.Join(options.ConfigHome, "overrides", "shared", "agents"),
		HostAssets:      filepath.Join(options.ConfigHome, "overrides", "host", "agents"),
		GitSharedAssets: source.assetRoots["overrides/shared/agents"],
		GitHostAssets:   source.assetRoots["overrides/host/agents"],
		YardAssets:      map[string]string{}, GitYardAssets: map[string]string{},
		ExcludedLocalPaths: excluded,
	}
	for _, name := range assetYards {
		layerPaths.YardAssets[name] = filepath.Join(options.ConfigHome, "yards", name, "overrides", "agents")
		layerPaths.GitYardAssets[name] = source.assetRoots[filepath.ToSlash(filepath.Join("yards", name, "overrides", "agents"))]
	}
	sourceLayers := &config.LayerPaths{GitSharedSettings: layerPaths.GitSharedSettings, GitHostSettings: layerPaths.GitHostSettings, GitYardSettings: gitYards, GitSharedAssets: layerPaths.GitSharedAssets, GitHostAssets: layerPaths.GitHostAssets, GitYardAssets: layerPaths.GitYardAssets}
	contexts := make([]config.Loaded, 0, len(yardNames)+1)
	incomplete := false
	for _, name := range assetYards {
		reset, err := config.YardFallbackReset(options.ConfigHome, name)
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		// Effective checks of a yard with an unread Git input would refuse values
		// that exist upstream; its local files still get per-file checks.
		complete := source.yardInputsComplete(name)
		loadOptions := config.LoadOptions{
			Catalog: &catalog, RepositoryRoot: options.RepositoryRoot, OperatorHome: options.OperatorHome,
			YardName: name, Environment: environment, SourceChecksOnly: !complete,
			ConfigLocked: options.ConfigLocked, LayerPaths: layerPaths, FileOverrides: options.validationOverrides,
		}
		// Reset yards are absent from effective inventory, but their retained authored
		// source must still satisfy the same schema and runtime configuration checks.
		// Git source refusals are already reported by readSource.
		if reset && gitYards[name] != "" && complete {
			retained := loadOptions
			retained.LayerPaths, retained.SyncSource = sourceLayers, true
			if _, err := config.Load(retained); err != nil {
				refusals = append(refusals, fmt.Errorf("yard %s retained source: %w", name, err))
			}
		}
		if name != "default" && reset && localYards[name] == "" {
			continue
		}
		loaded, err := config.Load(loadOptions)
		if err != nil {
			refusals = append(refusals, fmt.Errorf("yard %s: %w", name, err))
			continue
		}
		if !complete {
			incomplete = true
			continue
		}
		contexts = append(contexts, loaded)
	}
	if !options.inspectionOnly {
		refusals = append(refusals, validateInventory(contexts, options.pendingRenames))
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return err
	}
	if incomplete {
		return errIncompleteCandidate
	}
	if len(capture) != 0 {
		*capture[0] = contexts
	}
	return nil
}

// errIncompleteCandidate marks a candidate that passed only per-file checks
// because some Git inputs were refused; those refusals are reported instead.
var errIncompleteCandidate = errors.New("candidate configuration has unread Git inputs")

func candidateEnvironment(
	source map[string]string,
	configHome string,
	catalog config.Catalog,
) map[string]string {
	result := make(map[string]string, len(source)+1)
	for name, value := range source {
		if _, setting := catalog.LookupSetting(name); setting {
			continue
		}
		result[name] = value
	}
	result["SUBYARD_CONFIG_HOME"] = configHome
	return result
}

// validateInventory refuses a native resource two yards share, except the
// pair of a yard the source renamed and its new name, which are one yard
// until yard rename adopts it.
func validateInventory(contexts []config.Loaded, pending []YardSourceRename) error {
	type owner struct {
		yard string
		kind string
	}
	resources := map[string]owner{}
	for _, loaded := range contexts {
		ctx := loaded.Context
		if ctx.AccessKind == domain.AccessRemote {
			continue
		}
		values := []struct {
			kind, value string
		}{
			{"SSH port", strconv.Itoa(ctx.SSHPort)},
			{"Incus project", ctx.IncusProject},
			{"instance", ctx.YardInstanceName},
			{"host data root", ctx.Paths.HostBase},
		}
		for _, value := range values {
			if value.value == "" || value.value == "0" {
				continue
			}
			key := value.kind + "\x00" + value.value
			if existing, duplicate := resources[key]; duplicate && !slices.ContainsFunc(pending, func(rename YardSourceRename) bool {
				return rename == YardSourceRename{Old: existing.yard, New: ctx.YardName} || rename == YardSourceRename{Old: ctx.YardName, New: existing.yard}
			}) {
				return fmt.Errorf(
					"%s %q is used by both yard %s and yard %s",
					value.kind, value.value, existing.yard, ctx.YardName,
				)
			}
			resources[key] = owner{yard: ctx.YardName, kind: value.kind}
		}
	}
	return nil
}

type liveFile struct {
	Digest  string
	Mode    uint32
	content []byte
}

func inspectLiveFile(configHome, path string, local ...bool) (liveFile, bool, error) {
	if !pathWithin(path, configHome) {
		return liveFile{}, false, errors.New("live target escaped configuration root")
	}
	if err := validateConfigurationAncestors(configHome, path); err != nil {
		return liveFile{}, false, err
	}
	privateConfig := filepath.Base(path) == "config.env" && !(len(local) != 0 && local[0])
	deny := fs.FileMode(0o022)
	if privateConfig {
		deny = 0o077
	}
	_ = safefs.RepairPath(path, deny)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return liveFile{}, false, nil
	}
	if err != nil {
		return liveFile{}, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return liveFile{}, false, metadataSafetyError(path, "live target is not a regular non-symlink file", "type=regular", info)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return liveFile{}, false, metadataSafetyError(path, "live target is group/world writable", "writable mask=0000 (mask=0022)", info)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) || stat.Nlink != 1 {
		return liveFile{}, false, metadataSafetyError(path, "live target has unsafe ownership or hard links", fmt.Sprintf("uid=%d, links=1", os.Getuid()), info)
	}
	maximum := int64(maxAssetBytes)
	if filepath.Base(path) == "config.env" {
		maximum = maxConfigBytes
		if privateConfig && info.Mode().Perm()&0o077 != 0 {
			return liveFile{}, false, metadataSafetyError(path, "live config.env must be private", "no group or other access", info)
		}
	}
	if info.Size() > int64(maximum) {
		return liveFile{}, false, fmt.Errorf("live target exceeds size limit: %s", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return liveFile{}, false, err
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, maximum+1))
	if err != nil {
		return liveFile{}, false, err
	}
	if int64(len(content)) > maximum {
		return liveFile{}, false, fmt.Errorf("live target exceeds size limit: %s", path)
	}
	return liveFile{Digest: digestBytes(content), Mode: uint32(info.Mode().Perm()), content: content}, true, nil
}

func readManifest(configHome string) (Manifest, error) {
	path := ManifestPath(configHome)
	if err := validateConfigurationAncestors(configHome, path); err != nil {
		return Manifest{}, err
	}
	_ = safefs.RepairPath(path, 0o077)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return Manifest{}, nil
	}
	if err != nil {
		return Manifest{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
		info.Mode().Perm()&0o077 != 0 {
		return Manifest{}, metadataSafetyError(path, "config sync manifest must be a private regular file", "type=regular, no group or other access", info)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, err
	}
	var manifest Manifest
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, config.OwnerMetadataError(path, "protected configuration metadata", "invalid JSON metadata", "", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return Manifest{}, err
	}
	if manifest.SchemaVersion != 1 && manifest.SchemaVersion != manifestSchema {
		return Manifest{}, fmt.Errorf(
			"unsupported config sync manifest schema %d", manifest.SchemaVersion,
		)
	}
	if manifest.Generation == 0 || !safeHostID(manifest.HostID) ||
		!validGitOID(manifest.SourceCommit) ||
		!validHexDigest(manifest.SourceID, sha256.Size*2) ||
		!validHexDigest(manifest.SourceDigest, sha256.Size*2) {
		return Manifest{}, errors.New("config sync manifest is invalid")
	}
	for _, file := range manifest.Files {
		localPath := file.Path
		if manifest.SchemaVersion == manifestSchema {
			localPath = localSettingsPath(file.Path)
		}
		_, validRole := managedSettingRole(localPath)
		if !safeRelative(file.Path) ||
			!validRole ||
			(manifest.SchemaVersion == manifestSchema &&
				!strings.HasPrefix(file.Path, config.GitSettingsRelativePath+"/")) {
			return Manifest{}, errors.New("config sync manifest contains an invalid managed path")
		}
	}
	return manifest, nil
}

func validGitOID(value string) bool {
	return validHexDigest(value, 40) || validHexDigest(value, 64)
}

func validHexDigest(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func deletedYardDefinition(path string) (string, bool) {
	path = strings.TrimPrefix(filepath.ToSlash(path), config.GitSettingsRelativePath+"/")
	parts := strings.Split(path, "/")
	if len(parts) == 3 && parts[0] == "yards" && parts[2] == "config.env" &&
		domain.SafeName(parts[1]) && parts[1] != "default" {
		return parts[1], true
	}
	return "", false
}

// applicationsWithPrevious names what reads a changed file. A file that is no
// file setting of this release, such as one a newer release defines, is read
// by no application.
func applicationsWithPrevious(catalog config.Catalog, knownAssets map[string]bool, path string, live []byte, desired []config.SettingApplication) []config.SettingApplication {
	if asset, _ := managedSettingRole(localSettingsPath(path)); asset != "" {
		if len(desired) != 0 {
			return desired
		}
		if !knownAssets[asset] {
			return nil
		}
		return []config.SettingApplication{config.SettingConfigApply}
	}
	names, err := config.AssignedSettingNames(path, live)
	var applications []config.SettingApplication
	if err != nil {
		applications = []config.SettingApplication{config.SettingYardInit}
	} else {
		applications = settingApplications(catalog, names)
	}
	applications = append(applications, desired...)
	slices.Sort(applications)
	return slices.Compact(applications)
}

func planDigest(plan Plan) string {
	type digestPlan struct {
		SourceID         string
		SourceCommit     string
		SourceDigest     string
		HostID           string
		InitializeHostID bool
		Previous         uint64
		Generation       uint64
		Changes          []Change
		Adopt            bool
		LocalInputs      []localInputObservation
	}
	content, _ := json.Marshal(digestPlan{
		SourceID: plan.SourceID, SourceCommit: plan.SourceCommit,
		SourceDigest: plan.SourceDigest, HostID: plan.HostID,
		InitializeHostID: plan.InitializeHostID, Previous: plan.PreviousGeneration,
		Generation: plan.Generation, Changes: plan.Changes, Adopt: plan.Adopt,
		LocalInputs: plan.localInputs,
	})
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
