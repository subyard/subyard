//go:build linux

package releaseruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/uninstall"
	"golang.org/x/sys/unix"
)

type verifiedPublishedCandidate struct {
	commandManifestBound  bool
	commandManifestDigest releasetransition.Fingerprint
	projectCreatorDigest  [sha256.Size]byte
	producerEvidence      uninstall.ProducerEvidence
	candidate             publishedCandidate
	root                  *os.File
	engine                *os.File
	manifestDigest        releasetransition.Fingerprint
	registryDigest        releasetransition.Fingerprint
	checkpointRaw         []byte
	checkpointDigest      [sha256.Size]byte
	rollbackRaw           []byte
	rollbackDigest        [sha256.Size]byte
	rollbackBound         bool
	version               string
	inventory             map[string]bool // true for directories
	published             bool
	updatePathRaw         []byte // manifest-bound update path table; nil when absent
}

func (candidate *verifiedPublishedCandidate) Close() error {
	if candidate == nil {
		return nil
	}
	var result error
	if candidate.engine != nil {
		result = candidate.engine.Close()
	}
	if candidate.root != nil {
		result = errors.Join(result, candidate.root.Close())
	}
	return result
}

type candidateManifestEntry struct {
	path   string
	digest [sha256.Size]byte
}

// Experimental owner assets cannot be interpreted by the Go release owner.
func experimentalReleaseOwnerPath(path string) bool {
	switch path {
	case "config/release-owner.json", "config/release-owner.schema.json", "config/release-owner-build.json", "bin/subyard-release-owner":
		return true
	}
	return false
}

func (runtime *Runtime) verifyPublishedCandidate(
	ctx context.Context,
	candidate publishedCandidate,
	runtimeRoot string,
	expectedDigest *releasetransition.Fingerprint,
) (*verifiedPublishedCandidate, error) {
	verified, err := runtime.verifyPublishedCandidateFiles(candidate, runtimeRoot, expectedDigest, true)
	if err != nil {
		return nil, err
	}
	version, err := runtime.runVerifiedCandidateVersion(ctx, verified, runtimeRoot)
	if err != nil {
		verified.Close()
		return nil, err
	}
	verified.version = version
	return verified, nil
}

func (runtime *Runtime) verifyPublishedCandidateFiles(candidate publishedCandidate, runtimeRoot string, expectedDigest *releasetransition.Fingerprint, sealEngine bool) (*verifiedPublishedCandidate, error) {
	if relocated, ok := runtime.relocatedCandidates[candidate.root]; ok {
		candidate.root = relocated
	}
	root, err := openVerifiedCandidateRoot(candidate, runtimeRoot)
	if err != nil {
		return nil, errors.New("published runtime directory is unavailable")
	}
	verified := &verifiedPublishedCandidate{
		candidate: candidate,
		root:      root,
	}
	if err := verifyOpenCandidateFiles(verified, expectedDigest, sealEngine); err != nil {
		verified.Close()
		return nil, err
	}
	return verified, nil
}

func verifyOpenCandidateFiles(verified *verifiedPublishedCandidate, expectedDigest *releasetransition.Fingerprint, sealEngine bool) error {
	rootFD := int(verified.root.Fd())
	manifest, err := openCandidateFile(rootFD, "runtime-files.sha256")
	if err != nil {
		return errors.New("published runtime file manifest is unavailable")
	}
	payload, err := io.ReadAll(io.LimitReader(manifest, 1<<20+1))
	closeErr := manifest.Close()
	if err != nil || closeErr != nil || len(payload) == 0 || len(payload) > 1<<20 {
		return errors.New("published runtime file manifest is invalid")
	}
	manifestDigest := sha256.Sum256(payload)
	verified.manifestDigest = releasetransition.Fingerprint(hex.EncodeToString(manifestDigest[:]))
	if expectedDigest != nil && verified.manifestDigest != *expectedDigest {
		return errors.New("published runtime manifest does not match the protected transition")
	}
	entries, err := parseCandidateManifest(payload)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if experimentalReleaseOwnerPath(entry.path) {
			return unsupportedReleaseOwnerError{}
		}
	}
	verified.inventory, err = verifyCandidateInventory(rootFD, entries)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		file, openErr := openCandidateFile(rootFD, entry.path)
		if openErr != nil {
			return errors.New("published runtime contains an unavailable manifest entry")
		}
		if entry.path == "bin/yard-engine" {
			info, statErr := file.Stat()
			if statErr != nil || info.Mode().Perm()&0o111 == 0 {
				file.Close()
				return errors.New("published runtime engine is unavailable")
			}
			verified.producerEvidence.EngineSHA256 = hex.EncodeToString(entry.digest[:])
			if sealEngine {
				verified.engine, err = sealVerifiedEngine(file, entry.digest)
			} else {
				err = verifyCandidateFile(file, entry.digest)
			}
		} else {
			err = verifyCandidateFile(file, entry.digest)
			if err == nil && entry.path == "scripts/02-create-project.sh" {
				verified.projectCreatorDigest = entry.digest
			}
			if err == nil && entry.path == "config/commands.registry" {
				verified.commandManifestBound = true
				verified.commandManifestDigest = releasetransition.Fingerprint(hex.EncodeToString(entry.digest[:]))
			}
			if err == nil && (entry.path == "config/systemd/subyard-power-reconcile.service.in" ||
				entry.path == "config/systemd/subyard-keys-sync.service.in" || entry.path == "config/systemd/subyard-keys-sync.timer.in") {
				body, readErr := io.ReadAll(io.NewSectionReader(file, 0, 1<<20+1))
				if readErr != nil || len(body) > 1<<20 || sha256.Sum256(body) != entry.digest {
					err = errors.New("published runtime producer template changed")
				} else {
					if verified.producerEvidence.Templates == nil {
						verified.producerEvidence.Templates = map[string]string{}
					}
					verified.producerEvidence.Templates[filepath.Base(entry.path)] = string(body)
				}
			}
			if err == nil && entry.path == "config/release-transition.json" {
				verified.registryDigest = releasetransition.Fingerprint(
					hex.EncodeToString(entry.digest[:]),
				)
			}
			if err == nil && entry.path == "config/release-checkpoint.json" {
				verified.checkpointRaw, err = io.ReadAll(io.NewSectionReader(file, 0, releasetransition.MaxMigrationCheckpointCapabilityBytes+1))
				if err == nil && (len(verified.checkpointRaw) > releasetransition.MaxMigrationCheckpointCapabilityBytes || sha256.Sum256(verified.checkpointRaw) != entry.digest) {
					err = errors.New("published runtime checkpoint capability changed")
				}
				verified.checkpointDigest = entry.digest
			}
			if err == nil && entry.path == "config/release-rollback.json" {
				verified.rollbackRaw, err = io.ReadAll(io.NewSectionReader(file, 0, releasetransition.MaxRollbackDeclarationBytes+1))
				if err == nil && len(verified.rollbackRaw) > releasetransition.MaxRollbackDeclarationBytes {
					err = errors.New("published runtime rollback declaration exceeds its size bound")
				} else if err == nil && sha256.Sum256(verified.rollbackRaw) != entry.digest {
					err = errors.New("published runtime rollback declaration changed")
				}
				verified.rollbackDigest, verified.rollbackBound = entry.digest, true
			}
			if err == nil && entry.path == "config/release-update-path.json" {
				verified.updatePathRaw, err = io.ReadAll(io.NewSectionReader(file, 0, releasetransition.MaxUpdatePathBytes+1))
				if err == nil && (len(verified.updatePathRaw) > releasetransition.MaxUpdatePathBytes || sha256.Sum256(verified.updatePathRaw) != entry.digest) {
					err = errors.New("published runtime update path table changed")
				}
			}
		}
		file.Close()
		if err != nil {
			return err
		}
	}
	if verified.producerEvidence.EngineSHA256 == "" {
		return errors.New("published runtime manifest does not bind yard-engine")
	}
	if verified.registryDigest == "" {
		registry, err := openCandidateFile(rootFD, "config/release-transition.json")
		if registry != nil {
			registry.Close()
		}
		if !errors.Is(err, os.ErrNotExist) {
			return errors.New("published runtime registry is not bound by its manifest")
		}
	}
	return nil
}

func verifyCandidateInventory(rootFD int, entries []candidateManifestEntry) (map[string]bool, error) {
	inventory := make(map[string]bool, len(entries))
	remaining := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		remaining[entry.path] = struct{}{}
	}
	var walk func(int, string, string) error
	walk = func(parentFD int, name, relative string) error {
		fd, err := unix.Openat(parentFD, name,
			unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return errors.New("published runtime inventory is unavailable")
		}
		directory := os.NewFile(uintptr(fd), "verified-release-directory")
		defer directory.Close()
		names, err := directory.Readdirnames(-1)
		if err != nil {
			return errors.New("published runtime inventory is unavailable")
		}
		for _, name := range names {
			path := filepath.Join(relative, name)
			if experimentalReleaseOwnerPath(path) {
				return unsupportedReleaseOwnerError{}
			}
			var stat unix.Stat_t
			if err := unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return errors.New("published runtime inventory is unavailable")
			}
			switch stat.Mode & unix.S_IFMT {
			case unix.S_IFDIR:
				inventory[path] = true
				if err := walk(fd, name, path); err != nil {
					return err
				}
			case unix.S_IFREG:
				inventory[path] = false
				if path == "runtime-files.sha256" {
					continue
				}
				if _, listed := remaining[path]; !listed {
					return errors.New("published runtime file manifest is not exact")
				}
				delete(remaining, path)
			default:
				return errors.New("published runtime contains a non-regular entry")
			}
		}
		return nil
	}
	if err := walk(rootFD, ".", ""); err != nil {
		return nil, err
	}
	if len(remaining) != 0 {
		return nil, errors.New("published runtime file manifest is not exact")
	}
	return inventory, nil
}

func openVerifiedCandidateRoot(
	candidate publishedCandidate,
	runtimeRoot string,
) (*os.File, error) {
	cleanRoot := filepath.Clean(runtimeRoot)
	release := string(candidate.release)
	if runtimeRoot == "" || !filepath.IsAbs(runtimeRoot) || cleanRoot == string(filepath.Separator) ||
		!domain.SafeID(release) || candidate.root != filepath.Join(cleanRoot, "releases", release) {
		return nil, errors.New("invalid published runtime directory")
	}
	components := strings.Split(strings.TrimPrefix(candidate.root, string(filepath.Separator)),
		string(filepath.Separator))
	current, err := unix.Open(
		string(filepath.Separator), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0,
	)
	if err != nil {
		return nil, err
	}
	operatorUID := uint32(os.Getuid())
	privateAncestor := false
	for index, component := range components {
		next, openErr := unix.Openat(
			current, component,
			unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0,
		)
		unix.Close(current)
		if openErr != nil {
			return nil, openErr
		}
		current = next
		var stat unix.Stat_t
		if statErr := unix.Fstat(current, &stat); statErr != nil {
			unix.Close(current)
			return nil, statErr
		}
		final := index == len(components)-1
		permissions := os.FileMode(stat.Mode).Perm()
		stickySystemAncestor := stat.Uid == 0 && stat.Mode&unix.S_ISVTX != 0 && !final
		containedOperatorAncestor := stat.Uid == operatorUID && privateAncestor && !final
		if stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Uid != 0 && stat.Uid != operatorUID ||
			permissions&0o022 != 0 && !stickySystemAncestor && !containedOperatorAncestor ||
			final && stat.Uid != operatorUID {
			unix.Close(current)
			return nil, errors.New("unsafe published runtime directory")
		}
		if stat.Uid == operatorUID && permissions&0o077 == 0 {
			privateAncestor = true
		}
		if final {
			return os.NewFile(uintptr(current), "verified-release-root"), nil
		}
	}
	unix.Close(current)
	return nil, errors.New("invalid published runtime directory")
}

func parseCandidateManifest(payload []byte) ([]candidateManifestEntry, error) {
	if len(payload) == 0 || payload[len(payload)-1] != '\n' {
		return nil, errors.New("published runtime file manifest is invalid")
	}
	lines := bytes.Split(payload[:len(payload)-1], []byte{'\n'})
	entries := make([]candidateManifestEntry, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))
	for _, line := range lines {
		if len(line) < sha256.Size*2+4 || string(line[sha256.Size*2:sha256.Size*2+4]) != "  ./" {
			return nil, errors.New("published runtime file manifest is invalid")
		}
		path := string(line[sha256.Size*2+4:])
		if !safeCandidateRelativePath(path) {
			return nil, errors.New("published runtime file manifest has an unsafe entry")
		}
		if _, duplicate := seen[path]; duplicate {
			return nil, errors.New("published runtime file manifest has a duplicate entry")
		}
		seen[path] = struct{}{}
		decoded, decodeErr := hex.DecodeString(string(line[:sha256.Size*2]))
		if decodeErr != nil || len(decoded) != sha256.Size {
			return nil, errors.New("published runtime file manifest is invalid")
		}
		var digest [sha256.Size]byte
		copy(digest[:], decoded)
		entries = append(entries, candidateManifestEntry{path: path, digest: digest})
	}
	return entries, nil
}

func safeCandidateRelativePath(path string) bool {
	if path == "" || filepath.IsAbs(path) || filepath.Clean(path) != path || strings.Contains(path, "\\") {
		return false
	}
	for _, component := range strings.Split(path, "/") {
		if component == "" || component == "." || component == ".." {
			return false
		}
	}
	return true
}

func openCandidateFile(rootFD int, path string) (*os.File, error) {
	if !safeCandidateRelativePath(path) {
		return nil, errors.New("unsafe candidate path")
	}
	current, err := unix.Dup(rootFD)
	if err != nil {
		return nil, err
	}
	components := strings.Split(path, "/")
	for index, component := range components {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if index != len(components)-1 {
			flags |= unix.O_DIRECTORY
		}
		next, openErr := unix.Openat(current, component, flags, 0)
		unix.Close(current)
		if openErr != nil {
			return nil, openErr
		}
		current = next
	}
	file := os.NewFile(uintptr(current), "verified-release-file")
	info, err := file.Stat()
	if err != nil || !safeCandidateFileInfo(info) {
		file.Close()
		return nil, errors.New("candidate manifest entry is not a regular file")
	}
	return file, nil
}

func safeCandidateFileInfo(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || stat.Uid == uint32(os.Getuid())) && stat.Nlink == 1
}

func verifyCandidateFile(file *os.File, expected [sha256.Size]byte) error {
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return errors.New("read published runtime manifest entry")
	}
	if !bytes.Equal(digest.Sum(nil), expected[:]) {
		return errors.New("published runtime files do not match their manifest")
	}
	return nil
}

func sealVerifiedEngine(file *os.File, expected [sha256.Size]byte) (*os.File, error) {
	return sealVerifiedEngineWith(file, expected, unix.FcntlInt)
}

func sealVerifiedEngineWith(
	file *os.File, expected [sha256.Size]byte, fcntl func(uintptr, int, int) (int, error),
) (*os.File, error) {
	fd, err := createExecutableMemfd(unix.MemfdCreate)
	if err != nil {
		return nil, errors.New("create verified runtime execution image")
	}
	sealed := os.NewFile(uintptr(fd), "verified-yard-engine")
	fail := func(err error) (*os.File, error) {
		sealed.Close()
		return nil, err
	}
	digest := sha256.New()
	if _, err := io.Copy(io.MultiWriter(digest, sealed), file); err != nil {
		return fail(errors.New("copy verified runtime engine"))
	}
	if !bytes.Equal(digest.Sum(nil), expected[:]) {
		return fail(errors.New("published runtime files do not match their manifest"))
	}
	if err := sealed.Chmod(0o500); err != nil {
		return fail(errors.New("make verified runtime execution image executable"))
	}
	const seals = unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_SEAL
	const sealAttempts = 5
	for attempt := 1; attempt <= sealAttempts; attempt++ {
		_, err := fcntl(sealed.Fd(), unix.F_ADD_SEALS, seals)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EBUSY) || attempt == sealAttempts {
			return fail(fmt.Errorf("seal verified runtime execution image: %w", err))
		}
		time.Sleep(75 * time.Millisecond)
	}
	if _, err := sealed.Seek(0, io.SeekStart); err != nil {
		return fail(errors.New("rewind verified runtime execution image"))
	}
	return sealed, nil
}

func createExecutableMemfd(
	create func(string, int) (int, error),
) (int, error) {
	flags := unix.MFD_CLOEXEC | unix.MFD_ALLOW_SEALING | unix.MFD_EXEC
	fd, err := create("subyard-verified-yard-engine", flags)
	if errors.Is(err, unix.EINVAL) {
		return create(
			"subyard-verified-yard-engine",
			unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING,
		)
	}
	return fd, err
}

func (runtime *Runtime) runVerifiedCandidateVersion(
	ctx context.Context,
	candidate *verifiedPublishedCandidate,
	runtimeRoot string,
) (string, error) {
	var output bytes.Buffer
	if err := runtime.runVerifiedCandidate(
		ctx, candidate, runtimeRoot, []string{"--version"}, nil, &output, "",
	); err != nil {
		if cancelled := ctx.Err(); cancelled != nil {
			return "", cancelled
		}
		return "", errors.New("published runtime self-check failed")
	}
	fields := strings.Fields(output.String())
	if len(fields) != 2 || fields[0] != "yard-engine" || !safeVersion(fields[1]) {
		return "", errors.New("published runtime returned an invalid version")
	}
	return fields[1], nil
}

func (runtime *Runtime) runVerifiedCandidate(
	ctx context.Context,
	candidate *verifiedPublishedCandidate,
	runtimeRoot string,
	arguments []string,
	stdin io.Reader,
	stdout io.Writer,
	grant releasetransition.Authorization,
) error {
	return runtime.runVerifiedCandidateRequest(ctx, candidate, runtimeRoot, arguments, stdin, stdout, grant, nil)
}

func (runtime *Runtime) runVerifiedCandidateRequest(
	ctx context.Context,
	candidate *verifiedPublishedCandidate,
	runtimeRoot string,
	arguments []string,
	stdin io.Reader,
	stdout io.Writer,
	grant releasetransition.Authorization,
	request *releasetransition.ProcessRequest,
) error {
	if candidate == nil || candidate.root == nil || candidate.engine == nil {
		return errors.New("verified published runtime is unavailable")
	}
	transition := len(arguments) != 0 && arguments[0] == "_release-transition"
	if transition {
		if request == nil || request.RuntimeRoot != runtimeRoot {
			return staleRetainedSelection(runtimeRoot, candidate.candidate.release)
		}
		unlock, err := runtime.lockReleaseTransition(ctx, grant, request)
		if err != nil {
			return err
		}
		defer unlock()
	}
	extra := make([]*os.File, 0, 3)
	var grantReader *os.File
	if grant != "" {
		reader, writer, err := os.Pipe()
		if err != nil {
			return err
		}
		if _, err = io.WriteString(writer, string(grant)+"\n"); err != nil {
			reader.Close()
			writer.Close()
			return err
		}
		if err = writer.Close(); err != nil {
			reader.Close()
			return err
		}
		grantReader = reader
		defer grantReader.Close()
		extra = append(extra, grantReader)
	} else {
		// Keep the engine on the same child descriptor with or without a grant.
		// The repository uses the updater-owned pin below so its path remains
		// stable across the separate inspection and convergence processes.
		placeholder, err := os.Open(os.DevNull)
		if err != nil {
			return err
		}
		defer placeholder.Close()
		extra = append(extra, placeholder)
	}
	rootChildFD := 3 + len(extra)
	extra = append(extra, candidate.root)
	engineChildFD := 3 + len(extra)
	extra = append(extra, candidate.engine)
	enginePath := fmt.Sprintf("/proc/self/fd/%d", engineChildFD)
	command := exec.CommandContext(ctx, enginePath, arguments...)
	command.Args[0] = "yard-engine"
	command.ExtraFiles = extra
	repositoryRoot := fmt.Sprintf("/proc/self/fd/%d", rootChildFD)
	if runtime.pinnedCandidateRoot != nil &&
		runtime.pinnedCandidateRelease == candidate.candidate.release {
		repositoryRoot = fmt.Sprintf(
			"/proc/%d/fd/%d", os.Getpid(), runtime.pinnedCandidateRoot.Fd(),
		)
	}
	command.Env = releaseMigrationEnvironment(
		runtime.config.Inputs, runtime.config.Context, repositoryRoot, runtimeRoot,
	)
	if grant != "" {
		command.Env = append(command.Env, "SUBYARD_RELEASE_TRANSITION_GRANT_FD=3")
	}
	owner, shared, borrowErr := uninstall.BorrowOwnerBarrier(runtime.ownerDataHome())
	if borrowErr != nil {
		return borrowErr
	}
	if owner != nil {
		defer owner.Close()
		command.Env = append(command.Env, fmt.Sprintf("SUBYARD_OWNER_LOCK_FD=%d", 3+len(command.ExtraFiles)))
		command.ExtraFiles = append(command.ExtraFiles, owner)
		if shared {
			command.Env = append(command.Env, uninstall.OwnerLockSharedEnvironment+"=1")
		}
	}
	// Operator input is distinct from the JSON protocol and never grants assent;
	// it and --yes answer only the separate live work question.
	if grant != "" && runtime.config.OperatorInput != nil {
		command.Env = append(command.Env, fmt.Sprintf("SUBYARD_MIGRATION_OPERATOR_INPUT_FD=%d", 3+len(command.ExtraFiles)))
		command.ExtraFiles = append(command.ExtraFiles, runtime.config.OperatorInput)
	}
	if grant != "" && runtime.config.AssumeYes != nil {
		assumeYes := "0"
		if runtime.config.AssumeYes() {
			assumeYes = "1"
		}
		command.Env = append(command.Env, "SUBYARD_MIGRATION_ASSUME_YES="+assumeYes)
	}
	command.Stdin, command.Stdout, command.Stderr = stdin, stdout, runtime.config.Stderr
	if transition {
		if err := runtime.admitTransitionLaunch(ctx, candidate, *request); err != nil {
			return err
		}
	}
	err := command.Run()
	if err != nil && ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	return err
}

func (runtime *Runtime) invokeVerifiedCandidateTransition(
	ctx context.Context,
	candidate *verifiedPublishedCandidate,
	request releasetransition.ProcessRequest,
	grant releasetransition.Authorization,
) (releasetransition.ProcessResponse, error) {
	if candidate == nil || candidate.root == nil || candidate.engine == nil {
		return releasetransition.ProcessResponse{}, errors.New("verified published runtime is unavailable")
	}
	if candidate.registryDigest == "" {
		return releasetransition.ProcessResponse{},
			errors.New("published runtime manifest does not bind release transition registry")
	}
	if err := runtime.pinCandidateRoot(candidate); err != nil {
		return releasetransition.ProcessResponse{}, err
	}
	if request.RegistryDigest != "" && request.RegistryDigest != candidate.registryDigest {
		return releasetransition.ProcessResponse{},
			errors.New("published runtime registry changed after inspection")
	}
	request.RegistryDigest = candidate.registryDigest
	payload, err := json.Marshal(request)
	if err != nil {
		return releasetransition.ProcessResponse{}, err
	}
	var stdout boundedResponseBuffer
	if err := runtime.runVerifiedCandidateRequest(
		ctx, candidate, request.RuntimeRoot, []string{"_release-transition"},
		bytes.NewReader(append(payload, '\n')), &stdout, grant, &request,
	); err != nil {
		return releasetransition.ProcessResponse{},
			fmt.Errorf("candidate release transition failed: %w", err)
	}
	if stdout.Len() > maximumCandidateResponseBytes {
		return releasetransition.ProcessResponse{}, errors.New("candidate release transition response is too large")
	}
	var response releasetransition.ProcessResponse
	// ProcessResponse's frozen V1 codec owns schema, shape and trailing-data checks.
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		return releasetransition.ProcessResponse{},
			errors.New("candidate returned an invalid release transition response")
	}
	return response, nil
}

const maximumCandidateResponseBytes = 1 << 20

type boundedResponseBuffer struct{ bytes.Buffer }

func (buffer *boundedResponseBuffer) Write(payload []byte) (int, error) {
	written := len(payload)
	remaining := maximumCandidateResponseBytes + 1 - buffer.Len()
	if remaining > len(payload) {
		remaining = len(payload)
	}
	if remaining > 0 {
		_, _ = buffer.Buffer.Write(payload[:remaining])
	}
	return written, nil
}

func (runtime *Runtime) pinCandidateRoot(candidate *verifiedPublishedCandidate) error {
	if candidate == nil || candidate.root == nil {
		return errors.New("verified published runtime is unavailable")
	}
	if runtime.pinnedCandidateRoot != nil {
		if runtime.pinnedCandidateRelease == candidate.candidate.release {
			pinned, pinnedErr := runtime.pinnedCandidateRoot.Stat()
			current, currentErr := candidate.root.Stat()
			if pinnedErr != nil || currentErr != nil || !os.SameFile(pinned, current) {
				return errors.New("published runtime directory changed after inspection")
			}
			return nil
		}
		if err := runtime.pinnedCandidateRoot.Close(); err != nil {
			return err
		}
		runtime.pinnedCandidateRoot = nil
		runtime.pinnedCandidateRelease = ""
	}
	descriptor, err := unix.Dup(int(candidate.root.Fd()))
	if err != nil {
		return errors.New("pin published runtime directory")
	}
	unix.CloseOnExec(descriptor)
	runtime.pinnedCandidateRoot = os.NewFile(uintptr(descriptor), "pinned-release-root")
	runtime.pinnedCandidateRelease = candidate.candidate.release
	return nil
}

// lockReleaseTransition serializes a release transition launch with owner
// writers. An unauthorized launch from a journal gate or an installation
// observation shares the barrier with other observations and never waits: a
// writer holding it means release state is changing.
func (runtime *Runtime) lockReleaseTransition(ctx context.Context, grant releasetransition.Authorization, request *releasetransition.ProcessRequest) (func(), error) {
	readOnlyGate := grant == "" && (journalGateLaunch(ctx, request) != nil || observing(ctx))
	unlock, err := runtime.lockReleaseSelection(ctx, readOnlyGate)
	if readOnlyGate && errors.Is(err, unix.EWOULDBLOCK) {
		return nil, staleReleaseState(request.RuntimeRoot, request.Target, "release state is changing; retry", "retry the command")
	}
	return unlock, err
}
