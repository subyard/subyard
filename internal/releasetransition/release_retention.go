package releasetransition

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/blang/semver/v4"
	"golang.org/x/sys/unix"
)

// Runtime release retention runs after verified readiness under the update
// lock. It retires published releases that neither runtime link names and that
// no protected release-transition record mentions. Retention does not interpret
// those records: any occurrence of a release ID, in any record of any state,
// keeps that release. An unexpected or unreadable record keeps every release.
const (
	retiredReleasePrefix         = ".retired-"
	maxPublishedReleaseEntries   = 1024
	maxReleaseReferenceEntries   = 8192
	maxReleaseReferenceBytes     = 256 << 20
	maxReleaseReferenceDepth     = 8
	publishedReleaseManifestName = "runtime-files.sha256"
)

// V2ReleaseRetention retires published releases after a verified transition.
// It receives the verified active links and the protected reference check.
type V2ReleaseRetention interface {
	RetireReleases(links ReleaseLinks, referenced func([]ReleaseID) (map[ReleaseID]bool, error)) error
}

// RetireReleases removes the published releases older than the active link,
// other than the previous link, that referenced does not report. Only entries
// that look like installer publications are candidates; staging, foreign
// entries and newer publications, which may be staged for a later update,
// stay untouched.
// A retired release is first renamed out of the release namespace, so an
// interrupted removal never leaves a partial tree under a release name. The
// next call finishes such removals before it selects new candidates.
func (store *RuntimeLinkStore) RetireReleases(
	links ReleaseLinks,
	referenced func([]ReleaseID) (map[ReleaseID]bool, error),
) error {
	if store == nil || referenced == nil {
		return errors.New("runtime release retention is not configured")
	}
	if err := links.Validate(); err != nil {
		return err
	}
	root, err := store.openRoot()
	if err != nil {
		return err
	}
	defer unix.Close(root)
	observed, err := observeRuntimeLinksAt(root)
	if err != nil {
		return err
	}
	actual, err := observed.public()
	if err != nil {
		return err
	}
	if !linksEqual(actual, links) {
		return ErrProtectedStoreStale
	}
	releases, err := unix.Openat(root, "releases", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer unix.Close(releases)
	if err := validateRuntimeDirectoryFD(releases); err != nil {
		return err
	}
	names, err := readDirectoryNamesAt(releases, maxPublishedReleaseEntries)
	if err != nil {
		return err
	}
	active, activeErr := publishedReleaseVersion(string(links.Active))
	var retired []string
	var candidates []ReleaseID
	for _, name := range names {
		if release, ok := strings.CutPrefix(name, retiredReleasePrefix); ok {
			if _, err := publishedReleaseVersion(release); err == nil && ownedReleaseDirectoryAt(releases, name, false) {
				retired = append(retired, name)
			}
			continue
		}
		release := ReleaseID(name)
		if release == links.Active || (links.Previous != nil && release == *links.Previous) {
			continue
		}
		if version, err := publishedReleaseVersion(name); activeErr == nil && err == nil && version.LT(active) &&
			ownedReleaseDirectoryAt(releases, name, true) {
			candidates = append(candidates, release)
		}
	}
	// No path resolves a retired name, so finishing its removal needs no
	// reference check.
	if err := store.removeRetiredReleases(releases, retired); err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}
	references, err := referenced(candidates)
	if err != nil {
		return err
	}
	retired = retired[:0]
	for _, release := range candidates {
		if references[release] {
			continue
		}
		name := retiredReleasePrefix + string(release)
		if err := unix.Renameat2(releases, string(release), releases, name, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
		retired = append(retired, name)
	}
	if len(retired) == 0 {
		return nil
	}
	if err := unix.Fsync(releases); err != nil {
		return err
	}
	if err := store.inject("after-release-retirement-rename"); err != nil {
		return err
	}
	return store.removeRetiredReleases(releases, retired)
}

func (store *RuntimeLinkStore) removeRetiredReleases(releases int, names []string) error {
	if len(names) == 0 {
		return nil
	}
	directory, err := os.OpenRoot(filepath.Join(store.root, "releases"))
	if err != nil {
		return err
	}
	defer directory.Close()
	opened, err := directory.Stat(".")
	if err != nil {
		return err
	}
	var pinned unix.Stat_t
	if err := unix.Fstat(releases, &pinned); err != nil {
		return err
	}
	if stat, ok := opened.Sys().(*syscall.Stat_t); !ok || stat.Dev != pinned.Dev || stat.Ino != pinned.Ino {
		return ErrProtectedStoreStale
	}
	for _, name := range names {
		if err := directory.RemoveAll(name); err != nil {
			return err
		}
	}
	return unix.Fsync(releases)
}

// publishedReleaseVersion parses the installer's "<version>-<12 hex>" identity.
func publishedReleaseVersion(name string) (semver.Version, error) {
	index := strings.LastIndex(name, "-")
	if validateReleaseID(ReleaseID(name), "published release") != nil || index <= 0 || len(name)-index-1 != 12 {
		return semver.Version{}, errors.New("not a published release identity")
	}
	for _, char := range name[index+1:] {
		if !(char >= '0' && char <= '9') && !(char >= 'a' && char <= 'f') {
			return semver.Version{}, errors.New("not a published release identity")
		}
	}
	return semver.Parse(name[:index])
}

// ownedReleaseDirectoryAt proves a real operator-owned directory. A published
// release also carries its regular installer manifest; a retired one may be
// partially removed.
func ownedReleaseDirectoryAt(releases int, name string, published bool) bool {
	fd, err := unix.Openat(releases, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	if validateRuntimeDirectoryFD(fd) != nil {
		return false
	}
	if !published {
		return true
	}
	var stat unix.Stat_t
	return unix.Fstatat(fd, publishedReleaseManifestName, &stat, unix.AT_SYMLINK_NOFOLLOW) == nil &&
		stat.Mode&unix.S_IFMT == unix.S_IFREG && stat.Uid == uint32(os.Getuid())
}

func readDirectoryNamesAt(directory int, maximum int) ([]string, error) {
	duplicate, err := unix.Dup(directory)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(duplicate), "directory")
	defer file.Close()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	names, err := file.Readdirnames(maximum + 1)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	if len(names) > maximum {
		return nil, errors.New("directory has too many entries for release retention")
	}
	return names, nil
}

// ReleaseReferences reports which candidates occur in protected release
// transition records, including replaced journals. It reads bytes only and
// grants no authority. Any unexpected entry or exceeded bound is an error.
func (store *POSIXV2Store) ReleaseReferences(candidates []ReleaseID) (map[ReleaseID]bool, error) {
	if store == nil {
		return nil, errors.New("release transition store is required")
	}
	scan := releaseReferenceScan{
		candidates: candidates, referenced: map[ReleaseID]bool{},
		entries: maxReleaseReferenceEntries, bytes: maxReleaseReferenceBytes,
	}
	for _, namespace := range []string{"release-transition", replacedJournalParts[0]} {
		directory, present, err := store.openParent([]string{namespace}, false)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		err = scan.directory(directory, 0)
		if closeErr := unix.Close(directory); err == nil {
			err = closeErr
		}
		if err != nil {
			return nil, err
		}
	}
	return scan.referenced, nil
}

type releaseReferenceScan struct {
	candidates []ReleaseID
	referenced map[ReleaseID]bool
	entries    int
	bytes      int64
}

func (scan *releaseReferenceScan) directory(directory int, depth int) error {
	if depth > maxReleaseReferenceDepth {
		return errors.New("protected release transition records are nested too deeply")
	}
	names, err := readDirectoryNamesAt(directory, scan.entries)
	if err != nil {
		return err
	}
	scan.entries -= len(names)
	for _, name := range names {
		var stat unix.Stat_t
		if err := unix.Fstatat(directory, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if stat.Uid != uint32(os.Getuid()) {
			return errors.New("protected release transition entry has foreign ownership")
		}
		switch stat.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			child, err := unix.Openat(directory, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			err = scan.directory(child, depth+1)
			if closeErr := unix.Close(child); err == nil {
				err = closeErr
			}
			if err != nil {
				return err
			}
		case unix.S_IFREG:
			if err := scan.record(directory, name); err != nil {
				return err
			}
		default:
			return errors.New("protected release transition entry has an unexpected type")
		}
	}
	return nil
}

func (scan *releaseReferenceScan) record(directory int, name string) error {
	fd, err := unix.Openat(directory, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Uid != uint32(os.Getuid()) || stat.Size > MaxProtectedRecordBytes {
		return errors.New("protected release transition record is outside release retention bounds")
	}
	payload, err := io.ReadAll(io.LimitReader(file, MaxProtectedRecordBytes+1))
	if err != nil {
		return err
	}
	scan.bytes -= int64(len(payload))
	if len(payload) > MaxProtectedRecordBytes || scan.bytes < 0 {
		return errors.New("protected release transition records exceed release retention bounds")
	}
	for _, release := range scan.candidates {
		if bytes.Contains(payload, []byte(release)) {
			scan.referenced[release] = true
		}
	}
	return nil
}
