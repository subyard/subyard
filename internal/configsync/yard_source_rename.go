package configsync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// YardSourceRename moves a source-managed yard: the source subtree
// hosts/<HostID>/yards/OLD becomes .../NEW in one separate local commit (no
// push), the managed cache .sync/settings/yards/OLD moves to NEW, and the
// manifest follows the renamed paths and the new commit. It generalises the
// host rename's source step from the host subtree to a yard subtree prefix.
//
// The yard rename has one commit point: the rename of the local yards/OLD
// directory. Prepare writes nothing. Finalize writes only the unreachable
// commit object before the journal. Verify runs under the configuration lock
// immediately before the commit point and refuses a source whose HEAD, index,
// worktree, registration or manifest moved since planning; before the commit
// point no source state has changed, so recovery rolls back by dropping the
// journal. After the commit point Publish moves forward idempotently: worktree
// subtree, HEAD (compare-and-swap from the planned commit), the operator's index
// (only from the two known trees, under an owned index.lock), cache directory,
// then manifest. Each step accepts its before or after state; a manifest that
// already records the new commit is done. A source that moved on in any other
// way after the commit point (a later commit, branch switch, edit or
// re-registration) is not the yard rename's to change: Publish then moves
// only the local managed cache and the manifest paths and returns
// SourceDeferred, which the rename records as a yard check finding instead
// of holding its journal.
// Prepare refuses a dirty, ignored-file or locked source, a source whose HEAD
// differs from the applied commit (sync first), a managed cache that differs
// from the manifest, an unregistered source and an occupied destination.
type YardSourceRename struct {
	Root           string   `json:"root"`
	GitDir         string   `json:"gitDir"`
	HeadRef        string   `json:"headRef"`
	RecordDigest   string   `json:"recordDigest"`
	HostID         string   `json:"hostId"`
	Old            string   `json:"old"`
	New            string   `json:"new"`
	BeforeCommit   string   `json:"beforeCommit"`
	BeforeTree     string   `json:"beforeTree"`
	AfterCommit    string   `json:"afterCommit,omitempty"`
	AfterTree      string   `json:"afterTree,omitempty"`
	AfterIndex     []byte   `json:"afterIndex,omitempty"`
	ManifestBefore []byte   `json:"manifestBefore"`
	ManifestAfter  []byte   `json:"manifestAfter,omitempty"`
	Paths          []string `json:"paths"`
	IndexEntries   []byte   `json:"-"`
}

// YardSourceManaged reports whether a yard has settings in the managed cache.
func YardSourceManaged(configHome, name string) (bool, error) {
	_, err := os.Lstat(yardCacheDirectory(configHome, name))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func yardCacheDirectory(configHome, name string) string {
	return filepath.Join(configHome, config.GitSettingsRelativePath, "yards", name)
}

func (rename *YardSourceRename) sourceRel(name string) string {
	return "hosts/" + rename.HostID + "/yards/" + name
}

// Consequences describe the source step for the confirmation plan.
func (rename *YardSourceRename) Consequences() []string {
	if rename == nil {
		return nil
	}
	result := []string{fmt.Sprintf("create a separate local Git commit in %s moving %s to %s; no push", rename.Root, rename.sourceRel(rename.Old), rename.sourceRel(rename.New)),
		fmt.Sprintf("move the managed settings cache yards/%s to yards/%s and record the new source commit", rename.Old, rename.New)}
	return result
}

// PrepareYardSourceRename plans the source step without writing anything. It
// returns nil when the yard has no source-managed settings.
func PrepareYardSourceRename(options Options, old, renamed string) (*YardSourceRename, error) {
	home := options.ConfigHome
	managed, err := YardSourceManaged(home, old)
	if err != nil || !managed {
		return nil, err
	}
	record, exists, err := readSourceRecord(home)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("yard %s has Git-managed settings but no registered configuration source; connect the source with yard config sync connect first", old)
	}
	previous, err := readManifest(home)
	if err != nil {
		return nil, err
	}
	if previous.SchemaVersion != manifestSchema || !safeHostID(previous.HostID) {
		return nil, errors.New("sync the configuration source before renaming a source-managed yard")
	}
	if record.Origin != "" {
		origin, err := gitOutput(record.Checkout, "remote", "get-url", "origin")
		if err != nil || strings.TrimSpace(origin) != record.Origin {
			return nil, errors.New("source origin differs from its registration")
		}
	}
	if err := validateSourceDirectory(record.Checkout); err != nil {
		return nil, err
	}
	head, err := validateGitSource(record.Checkout, previous.HostID)
	if err != nil {
		return nil, err
	}
	if head != previous.SourceCommit {
		return nil, errors.New("configuration source HEAD differs from the applied commit; run yard config sync before renaming the yard")
	}
	rename := &YardSourceRename{Root: record.Checkout, HostID: previous.HostID, Old: old, New: renamed, BeforeCommit: head}
	if err := rename.inspectGit(); err != nil {
		return nil, err
	}
	status, err := gitOutput(record.Checkout, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	if status != "" {
		return nil, errors.New("configuration source must be clean before a yard rename")
	}
	if ignored, err := gitOutput(record.Checkout, "ls-files", "--others", "--ignored", "--exclude-standard"); err != nil || ignored != "" {
		return nil, errors.New("configuration source contains ignored files; rename refused")
	}
	if _, err := os.Lstat(filepath.Join(record.Checkout, filepath.FromSlash(rename.sourceRel(renamed)))); !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("source subtree %s already exists or cannot be inspected", rename.sourceRel(renamed))
	}
	if _, err := os.Lstat(yardCacheDirectory(home, renamed)); !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("managed settings cache of yard %s already exists or cannot be inspected", renamed)
	}
	// The cache must be exactly what the manifest recorded: a restore-drift
	// or conflicting cache is reconciled by a sync first.
	cachePrefix := gitSettingsPath("yards/"+old) + "/"
	recorded := map[string]bool{}
	for _, file := range previous.Files {
		if !strings.HasPrefix(file.Path, cachePrefix) {
			continue
		}
		recorded[file.Path] = true
		now, err := observeLocalInput(home, file.Path)
		if err != nil {
			return nil, err
		}
		if !now.Exists || now.Digest != file.Digest || now.Mode != file.Mode {
			return nil, fmt.Errorf("managed cache %s differs from the applied source; run yard config sync first", file.Path)
		}
	}
	if err := filepath.WalkDir(yardCacheDirectory(home, old), func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		relative, err := filepath.Rel(home, path)
		if err != nil {
			return err
		}
		if !recorded[filepath.ToSlash(relative)] {
			return fmt.Errorf("managed cache %s is not recorded by the applied source; run yard config sync first", filepath.ToSlash(relative))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	entries, paths, err := transformSourceTree(record.Checkout, rename.sourceRel(old)+"/", rename.sourceRel(renamed)+"/")
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("yard %s has a managed cache but no settings in the source; run yard config sync first", old)
	}
	for _, kind := range []string{"GIT_AUTHOR_IDENT", "GIT_COMMITTER_IDENT"} {
		if _, err := gitOutput(record.Checkout, "var", kind); err != nil {
			return nil, errors.New("configure Git author and committer identity before renaming a source-managed yard")
		}
	}
	rename.Paths, rename.IndexEntries = paths, entries
	if rename.BeforeTree, err = gitOutput(record.Checkout, "rev-parse", "HEAD^{tree}"); err != nil {
		return nil, err
	}
	rename.BeforeTree = strings.TrimSpace(rename.BeforeTree)
	recordBytes, err := os.ReadFile(SourceRecordPath(home))
	if err != nil {
		return nil, err
	}
	rename.RecordDigest = digestBytes(recordBytes)
	if rename.ManifestBefore, err = os.ReadFile(ManifestPath(home)); err != nil {
		return nil, err
	}
	return rename, nil
}

func (rename *YardSourceRename) inspectGit() error {
	gitDir, err := gitOutput(rename.Root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	gitDir = strings.TrimSpace(gitDir)
	info, err := os.Lstat(gitDir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("unsafe source Git metadata directory")
	}
	if err := validateOwnedMode(gitDir, info, true); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "index.lock")); err == nil {
		return errors.New("configuration source Git index is locked by another operation")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	headRef, _ := gitOutput(rename.Root, "symbolic-ref", "-q", "HEAD")
	if rename.GitDir == "" {
		rename.GitDir, rename.HeadRef = gitDir, strings.TrimSpace(headRef)
		return nil
	}
	if gitDir != rename.GitDir || strings.TrimSpace(headRef) != rename.HeadRef {
		return errors.New("source Git metadata or HEAD reference changed during yard rename")
	}
	return nil
}

// Finalize writes the unreachable rename commit and the manifest that records
// it. It runs once, after confirmation and before the journal is published.
func (rename *YardSourceRename) Finalize() error {
	if rename.AfterCommit != "" {
		return nil
	}
	var err error
	rename.AfterTree, rename.AfterCommit, rename.AfterIndex, err = buildRenameCommit(rename.Root, rename.IndexEntries, rename.BeforeCommit,
		fmt.Sprintf("Rename yard settings %s to %s\n", rename.Old, rename.New))
	if err != nil {
		return err
	}
	var manifest Manifest
	if err := json.Unmarshal(rename.ManifestBefore, &manifest); err != nil {
		return err
	}
	manifest.Generation++
	manifest.SourceCommit = rename.AfterCommit
	if manifest.SourceDigest, err = selectedCommitDigest(rename.Root, rename.AfterCommit, rename.HostID); err != nil {
		return err
	}
	oldPrefix, newPrefix := gitSettingsPath("yards/"+rename.Old)+"/", gitSettingsPath("yards/"+rename.New)+"/"
	for index, file := range manifest.Files {
		if strings.HasPrefix(file.Path, oldPrefix) {
			manifest.Files[index].Path = newPrefix + strings.TrimPrefix(file.Path, oldPrefix)
			manifest.Files[index].Generation = manifest.Generation
		}
	}
	slices.SortFunc(manifest.Files, func(a, b ManagedFile) int { return strings.Compare(a.Path, b.Path) })
	payload, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	rename.ManifestAfter = append(payload, '\n')
	return nil
}

// Validate checks a journaled source step.
func (rename *YardSourceRename) Validate(configHome string) error {
	if !filepath.IsAbs(rename.Root) || !filepath.IsAbs(rename.GitDir) || !safeHostID(rename.HostID) ||
		!validGitOID(rename.BeforeCommit) || !validGitOID(rename.AfterCommit) || !validGitOID(rename.BeforeTree) || !validGitOID(rename.AfterTree) ||
		len(rename.AfterIndex) == 0 || len(rename.ManifestBefore) == 0 || len(rename.ManifestAfter) == 0 {
		return errors.New("invalid yard source rename journal")
	}
	recordBytes, err := os.ReadFile(SourceRecordPath(configHome))
	if err != nil {
		return err
	}
	record, exists, err := readSourceRecord(configHome)
	if err != nil {
		return err
	}
	if !exists || record.Checkout != rename.Root || digestBytes(recordBytes) != rename.RecordDigest {
		return errors.New("source registration changed during yard rename")
	}
	return validateSourceDirectory(rename.Root)
}

func (rename *YardSourceRename) indexTransaction() *hostSourceRename {
	return &hostSourceRename{GitDir: rename.GitDir, Root: rename.Root, AfterCommit: rename.AfterCommit, AfterIndex: rename.AfterIndex}
}

// Verify proves, immediately before the commit point, that the source and
// its cache are still in the planned state.
func (rename *YardSourceRename) Verify(configHome string) error {
	stale := func(format string, values ...any) error {
		return fmt.Errorf("%w: %s", domain.ErrPlanStale, fmt.Sprintf(format, values...))
	}
	if err := rename.Validate(configHome); err != nil {
		return stale("%v", err)
	}
	if err := rename.inspectGit(); err != nil {
		return stale("%v", err)
	}
	head, err := gitOutput(rename.Root, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(head) != rename.BeforeCommit {
		return stale("configuration source HEAD moved")
	}
	if status, err := gitOutput(rename.Root, "status", "--porcelain=v1", "--untracked-files=all"); err != nil || status != "" {
		return stale("configuration source is not clean")
	}
	tree, err := inspectRenameIndexTree(rename.indexTransaction())
	if err != nil || tree != rename.BeforeTree {
		return stale("configuration source index changed")
	}
	manifest, err := os.ReadFile(ManifestPath(configHome))
	if err != nil || !bytes.Equal(manifest, rename.ManifestBefore) {
		return stale("configuration sync manifest changed")
	}
	if _, err := os.Lstat(yardCacheDirectory(configHome, rename.Old)); err != nil {
		return stale("managed settings cache of yard %s disappeared", rename.Old)
	}
	if _, err := os.Lstat(yardCacheDirectory(configHome, rename.New)); !errors.Is(err, os.ErrNotExist) {
		return stale("managed settings cache of yard %s appeared", rename.New)
	}
	return nil
}

// SourceDeferred reports a source that moved on after the commit point; the
// source still names the old yard until the operator moves its subtree.
type SourceDeferred struct {
	Root, OldPath, NewPath string
	Reason                 error
	// DiscardedCache reports that the old name's managed cache copy was
	// dropped because the new name already had one.
	DiscardedCache bool
}

func (deferred *SourceDeferred) Error() string {
	return fmt.Sprintf("configuration source %s changed during the yard rename (%v); move %s to %s there and run yard config sync",
		deferred.Root, deferred.Reason, deferred.OldPath, deferred.NewPath)
}

func (deferred *SourceDeferred) Unwrap() error { return deferred.Reason }

func (rename *YardSourceRename) defer_(reason error) error {
	return &SourceDeferred{Root: rename.Root, OldPath: rename.sourceRel(rename.Old), NewPath: rename.sourceRel(rename.New), Reason: reason}
}

// deferLocal finishes the local side of a rename whose source publication is
// deferred: the managed cache and the manifest paths are local state the
// rename owns, so the old name never stays registered through the cache.
// The manifest keeps the commit actually applied; only its paths follow.
func (rename *YardSourceRename) deferLocal(configHome string, checkpoint func(string) error, reason error) error {
	oldCache, newCache := yardCacheDirectory(configHome, rename.Old), yardCacheDirectory(configHome, rename.New)
	err := moveRenamedDirectory(oldCache, newCache, nil, "", "", func() error { return reachCheckpoint(checkpoint, "source-cache") })
	discarded := errors.Is(err, errMoveConflict)
	if discarded {
		// The new name's cache wins; the old copy would keep the old name
		// registered through the cache.
		if err = reachCheckpoint(checkpoint, "source-cache"); err == nil {
			if err = os.RemoveAll(oldCache); err == nil {
				err = syncDirectory(filepath.Dir(oldCache))
			}
		}
	}
	if err != nil && !errors.Is(err, errMoveBothAbsent) {
		return err
	}
	payload, err := os.ReadFile(ManifestPath(configHome))
	if err != nil {
		return err
	}
	var manifest Manifest
	if err := json.Unmarshal(payload, &manifest); err != nil {
		return rename.defer_(errors.Join(reason, fmt.Errorf("configuration sync manifest is unreadable: %w", err)))
	}
	oldPrefix, newPrefix := gitSettingsPath("yards/"+rename.Old)+"/", gitSettingsPath("yards/"+rename.New)+"/"
	changed := false
	for index, file := range manifest.Files {
		if strings.HasPrefix(file.Path, oldPrefix) {
			manifest.Files[index].Path = newPrefix + strings.TrimPrefix(file.Path, oldPrefix)
			changed = true
		}
	}
	if changed {
		manifest.Generation++
		for index, file := range manifest.Files {
			if strings.HasPrefix(file.Path, newPrefix) {
				manifest.Files[index].Generation = manifest.Generation
			}
		}
		slices.SortFunc(manifest.Files, func(a, b ManagedFile) int { return strings.Compare(a.Path, b.Path) })
		encoded, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			return err
		}
		if err := reachCheckpoint(checkpoint, "source-manifest"); err != nil {
			return err
		}
		if err := writeFileDurable(configHome, ManifestPath(configHome), append(encoded, '\n'), 0o600); err != nil {
			return err
		}
	}
	deferred := rename.defer_(reason).(*SourceDeferred)
	deferred.DiscardedCache = discarded
	return deferred
}

// Publish moves the source step forward after the commit point. Every step
// accepts its before or after state, so an interrupted publication reruns;
// checkpoint is the test-only interruption hook before each durable effect.
func (rename *YardSourceRename) Publish(configHome string, checkpoint func(string) error) error {
	manifest, err := os.ReadFile(ManifestPath(configHome))
	if err != nil {
		return err
	}
	if bytes.Equal(manifest, rename.ManifestAfter) {
		// The manifest is the last effect; only an owned index lock may remain.
		return cleanupRenameIndex(rename.indexTransaction())
	}
	if !bytes.Equal(manifest, rename.ManifestBefore) {
		return rename.deferLocal(configHome, checkpoint, errors.New("configuration sync manifest changed"))
	}
	if err := rename.Validate(configHome); err != nil {
		return rename.deferLocal(configHome, checkpoint, err)
	}
	if err := rename.inspectGitMetadata(); err != nil {
		return rename.deferLocal(configHome, checkpoint, err)
	}
	head, err := gitOutput(rename.Root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	head = strings.TrimSpace(head)
	if head != rename.BeforeCommit && head != rename.AfterCommit {
		return rename.deferLocal(configHome, checkpoint, errors.New("source HEAD moved"))
	}
	if err := reachCheckpoint(checkpoint, "source-index-lock"); err != nil {
		return err
	}
	transaction := rename.indexTransaction()
	releaseIndex, err := lockRenameIndex(transaction)
	if err != nil {
		return err
	}
	defer releaseIndex()
	image, err := os.Lstat(renameIndexImage(transaction))
	if err != nil {
		return err
	}
	index, err := inspectRenameIndexTree(transaction)
	if err != nil {
		return err
	}
	if index != rename.BeforeTree && index != rename.AfterTree {
		return rename.deferLocal(configHome, checkpoint, errors.New("source index changed"))
	}
	oldRel, newRel := rename.sourceRel(rename.Old), rename.sourceRel(rename.New)
	if err := moveRenamedDirectory(filepath.Join(rename.Root, filepath.FromSlash(oldRel)), filepath.Join(rename.Root, filepath.FromSlash(newRel)),
		func(currentRel string) error {
			if err := verifySourceSubtree(rename.Root, rename.BeforeCommit, oldRel, currentRel); err != nil {
				return subtreeChanged{err}
			}
			return nil
		}, oldRel, newRel,
		func() error { return reachCheckpoint(checkpoint, "source-tree") }); err != nil {
		var changed subtreeChanged
		if errors.As(err, &changed) || errors.Is(err, errMoveConflict) || errors.Is(err, errMoveBothAbsent) {
			return rename.deferLocal(configHome, checkpoint, fmt.Errorf("source subtree: %w", err))
		}
		return fmt.Errorf("source subtree: %w", err)
	}
	if head == rename.BeforeCommit {
		if err := reachCheckpoint(checkpoint, "source-head"); err != nil {
			return err
		}
		if _, err := gitOutput(rename.Root, "update-ref", "HEAD", rename.AfterCommit, rename.BeforeCommit); err != nil {
			return err
		}
	}
	if index == rename.BeforeTree {
		if err := reachCheckpoint(checkpoint, "source-index"); err != nil {
			return err
		}
		if err := publishRenameIndex(transaction, image, index); err != nil {
			return err
		}
	}
	oldCache, newCache := yardCacheDirectory(configHome, rename.Old), yardCacheDirectory(configHome, rename.New)
	if err := moveRenamedDirectory(oldCache, newCache, nil, "", "", func() error { return reachCheckpoint(checkpoint, "source-cache") }); err != nil && !errors.Is(err, errMoveBothAbsent) {
		return fmt.Errorf("managed settings cache: %w", err)
	}
	if !bytes.Equal(manifest, rename.ManifestAfter) {
		if err := reachCheckpoint(checkpoint, "source-manifest"); err != nil {
			return err
		}
		if err := writeFileDurable(configHome, ManifestPath(configHome), rename.ManifestAfter, 0o600); err != nil {
			return err
		}
	}
	releaseIndex()
	return cleanupRenameIndex(transaction)
}

func (rename *YardSourceRename) inspectGitMetadata() error {
	gitDir, err := gitOutput(rename.Root, "rev-parse", "--absolute-git-dir")
	if err != nil || strings.TrimSpace(gitDir) != rename.GitDir {
		return errors.New("source Git metadata directory changed during yard rename")
	}
	headRef, _ := gitOutput(rename.Root, "symbolic-ref", "-q", "HEAD")
	if strings.TrimSpace(headRef) != rename.HeadRef {
		return errors.New("source HEAD reference changed during yard rename")
	}
	return nil
}

var (
	errMoveConflict   = errors.New("both the old and the new directory are present")
	errMoveBothAbsent = errors.New("both the old and the new directory are absent")
)

// subtreeChanged marks a source subtree that differs from the planned one.
type subtreeChanged struct{ error }

// moveRenamedDirectory moves old to renamed once: only old present is moved,
// only renamed present is done, anything else is a conflict.
func moveRenamedDirectory(old, renamed string, verify func(string) error, oldRel, newRel string, checkpoint func() error) error {
	_, oldErr := os.Lstat(old)
	_, newErr := os.Lstat(renamed)
	switch {
	case oldErr == nil && errors.Is(newErr, os.ErrNotExist):
		if verify != nil {
			if err := verify(oldRel); err != nil {
				return err
			}
		}
		if err := checkpoint(); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(renamed), 0o700); err != nil {
			return err
		}
		if err := os.Rename(old, renamed); err != nil {
			return err
		}
		return syncDirectory(filepath.Dir(renamed))
	case errors.Is(oldErr, os.ErrNotExist) && newErr == nil:
		if verify != nil {
			return verify(newRel)
		}
		return nil
	case oldErr == nil && newErr == nil:
		return fmt.Errorf("%s and %s: %w", old, renamed, errMoveConflict)
	case errors.Is(oldErr, os.ErrNotExist) && errors.Is(newErr, os.ErrNotExist):
		return fmt.Errorf("%s and %s: %w", old, renamed, errMoveBothAbsent)
	default:
		return errors.Join(oldErr, newErr)
	}
}
