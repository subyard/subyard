package credentialruntime

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/safefs"
)

const (
	credentialSchema = 1
	maximumPayload   = 1 << 20
	maximumOutput    = 4 << 20
)

// gitWaitDelay is how long a cancelled git may take to end before it is
// killed, and how long a descendant of an ended git may hold its output.
var gitWaitDelay = 5 * time.Second

type Target struct {
	Name          string
	Transport     string
	Destination   string
	OwnerYardName string
	// HostID and Fingerprint name the connected host that ResolveTrust proved.
	// An unpinned target has HostID when its yard name is also that host's.
	HostID, Fingerprint string
	// Pinned accepts only the server key pinned for the host at Destination.
	Pinned bool
}

type Resolver func(context.Context, string) (Target, error)

// toolError is a failed external command with the text it printed.
type toolError struct {
	message  string
	exitCode int
}

func (err *toolError) Error() string { return err.message }

type Config struct {
	RepositoryRoot string
	Root           string
	ConsumerRoot   string
	ToolsDirectory string
	HostBase       string
	Context        string
	Program        string
	// ContextID is the yard's stable ID. Exclusive credentials are assigned
	// to HostID/ContextID when the yard has one, so they stay assigned to it
	// across a rename; consumers also accept HostID/Context.
	ContextID string
	// ContextIDError reports that this yard's stable ID could not be read or
	// that another yard records it too; ContextID is then empty although the
	// yard may have an ID.
	ContextIDError    error
	Dispatcher        string
	Environment       []string
	TargetEnvironment []string
	Stdin             io.Reader
	Stdout            io.Writer
	Stderr            io.Writer
	// Resolve finds a yard by name. ResolveTrust also finds a connected host by
	// HostID and proves its identity.
	Resolve, ResolveTrust Resolver
	// PinnedSSH returns the ssh options that reach the connected host at a
	// destination over its pinned server key; release removes their files.
	PinnedSSH func(ctx context.Context, destination string) (options []string, release func(), err error)
}

type Runtime struct {
	config           Config
	consumers        []profile.Consumer
	retiredConsumers []profile.Consumer // of removed profiles; stored credentials still name them
	retiredOwners    map[string]string  // the removed profile of each retired consumer
	consumerOwners   map[string]profile.Definition
	importExclusions [][]string
	env              map[string]string

	idDirectory    string
	ageIdentity    string
	agePQIdentity  string
	signingKey     string
	signingPublic  string
	identityFile   string
	allowedSigners string
	peersDirectory string
	stateDirectory string
	quarantine     string
	shared         string
	sharedBare     string
	local          string
	lockFile       string
	// lockHeld counts the ledger lock sections this runtime is inside.
	lockHeld atomic.Int32

	sops       string
	ageKeygen  string
	sshKeygen  string
	git        string
	sshTimeout int

	retiredMutex sync.Mutex
	retiredCache map[string]retiredCacheEntry
	// ledgerTrees caches the revision IDs in the tree of a ledger commit,
	// keyed by repository and commit.
	ledgerTrees map[string]map[string]bool

	// fault is a test-only interruption hook before each call to another
	// yard, named by the target and the exchange action.
	fault func(string) error
	// writeFault is a test-only interruption hook at each step of a ledger
	// write, named by the step.
	writeFault func(string) error
}

type Identity struct {
	SchemaVersion int    `json:"schemaVersion"`
	ActorID       string `json:"actorId"`
	IdentityScope string `json:"identityScope"`
	AgeRecipient  string `json:"ageRecipient"`
	SigningPublic string `json:"signingPublic"`
}

func New(config Config) (*Runtime, error) {
	for name, value := range map[string]string{
		"repository root": config.RepositoryRoot,
		"credential root": config.Root,
		"consumer root":   config.ConsumerRoot,
		"host base":       config.HostBase,
	} {
		if value == "" || !filepath.IsAbs(value) {
			return nil, fmt.Errorf("%s must be absolute", name)
		}
	}
	if !domain.SafeName(config.Context) {
		return nil, fmt.Errorf("invalid credential yard context %q", config.Context)
	}
	if config.Dispatcher == "" {
		config.Dispatcher = filepath.Join(config.RepositoryRoot, "bin", "yard")
	}
	if config.TargetEnvironment == nil {
		config.TargetEnvironment = append([]string(nil), config.Environment...)
	}
	if config.Stdin == nil {
		config.Stdin = strings.NewReader("")
	}
	if config.Stdout == nil {
		config.Stdout = io.Discard
	}
	if config.Stderr == nil {
		config.Stderr = io.Discard
	}
	environment := environmentMap(config.Environment)
	tools := config.ToolsDirectory
	if tools == "" {
		tools = filepath.Join(environment["SUBYARD_HOME"], "tools")
	}
	if !filepath.IsAbs(tools) {
		return nil, errors.New("credential tools directory must be absolute")
	}
	definitions, err := profile.Load(config.RepositoryRoot)
	if err != nil {
		return nil, err
	}
	runtime := &Runtime{config: config, env: environment, consumerOwners: map[string]profile.Definition{}, retiredOwners: map[string]string{}}
	consumerIDs := map[string]bool{"none": true}
	var consumerPaths []string
	for _, definition := range definitions {
		runtime.importExclusions = append(runtime.importExclusions, definition.CredentialImportExclusions...)
		for _, consumer := range definition.Consumers {
			if consumerIDs[consumer.ID] {
				return nil, fmt.Errorf("credential consumer ID collision: %s", consumer.ID)
			}
			reservedPath := consumer.Path
			if strings.Contains(reservedPath, "{zone}") {
				reservedPath = filepath.Dir(reservedPath)
			}
			paths := []string{reservedPath}
			if consumer.LegacyPath != "" {
				paths = append(paths, consumer.LegacyPath)
			}
			for _, reserved := range paths {
				for _, path := range consumerPaths {
					if pathWithin(reserved, path) || pathWithin(path, reserved) {
						return nil, errors.New("credential consumer materialization paths overlap")
					}
				}
				consumerPaths = append(consumerPaths, reserved)
			}
			consumerIDs[consumer.ID] = true
			runtime.consumers = append(runtime.consumers, consumer)
			runtime.consumerOwners[consumer.ID] = definition
		}
	}
	retired, err := profile.LoadRetired(config.RepositoryRoot)
	if err != nil {
		return nil, err
	}
	for _, component := range retired {
		runtime.retiredConsumers = append(runtime.retiredConsumers, component.Consumers...)
		for _, consumer := range component.Consumers {
			runtime.retiredOwners[consumer.ID] = component.ID
		}
	}
	runtime.idDirectory = filepath.Join(config.Root, "identity")
	runtime.ageIdentity = filepath.Join(runtime.idDirectory, "age.txt")
	runtime.agePQIdentity = filepath.Join(runtime.idDirectory, "age-pq.txt")
	runtime.signingKey = filepath.Join(runtime.idDirectory, "signing_ed25519")
	runtime.signingPublic = runtime.signingKey + ".pub"
	runtime.identityFile = filepath.Join(config.Root, "identity.json")
	runtime.allowedSigners = filepath.Join(config.Root, "allowed_signers")
	runtime.peersDirectory = filepath.Join(config.Root, "peers")
	runtime.stateDirectory = filepath.Join(config.Root, "state")
	runtime.quarantine = filepath.Join(config.Root, "quarantine")
	runtime.shared = filepath.Join(config.Root, "shared")
	runtime.sharedBare = filepath.Join(config.Root, "shared.git")
	runtime.local = filepath.Join(config.Root, "local")
	runtime.lockFile = filepath.Join(config.Root, "ledger.lock")
	runtime.sops = firstNonEmpty(environment["SUBYARD_SOPS_BIN"], filepath.Join(tools, "bin", "sops"))
	runtime.ageKeygen = firstNonEmpty(environment["SUBYARD_AGE_KEYGEN_BIN"], filepath.Join(tools, "bin", "age-keygen"))
	runtime.sshKeygen = firstNonEmpty(environment["SUBYARD_SSH_KEYGEN_BIN"], "ssh-keygen")
	runtime.git = firstNonEmpty(environment["SUBYARD_GIT_BIN"], "git")
	runtime.sshTimeout = positiveInt(environment["SUBYARD_KEYS_SSH_TIMEOUT"], 8)
	return runtime, nil
}

func (runtime *Runtime) Initialized() bool {
	missing, err := runtime.InspectInitialization()
	return err == nil && len(missing) == 0
}

// InspectInitialization reads the structural prerequisites that Initialized
// requires, never credential contents: it returns the absent or malformed
// paths and every independent read failure.
func (runtime *Runtime) InspectInitialization() ([]string, error) {
	var missing []string
	var failures []error
	for _, entry := range []struct {
		path      string
		directory bool
	}{
		{runtime.identityFile, false}, {runtime.ageIdentity, false}, {runtime.signingKey, false},
		{filepath.Join(runtime.shared, ".git"), true}, {runtime.sharedBare, true}, {filepath.Join(runtime.local, ".git"), true},
	} {
		info, err := os.Lstat(entry.path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		} else if err != nil || info.Mode()&os.ModeSymlink != 0 || entry.directory != info.IsDir() || !entry.directory && !info.Mode().IsRegular() {
			missing = append(missing, entry.path)
		}
	}
	return missing, domain.CollectRefusals(failures...)
}

// PartialIdentity is the existing age identity of an uninitialized ledger,
// classic or post-quantum, which Initialize refuses to replace, or empty when
// Initialize may create it.
func (runtime *Runtime) PartialIdentity() (string, error) {
	for _, path := range []string{runtime.ageIdentity, runtime.agePQIdentity} {
		if _, err := os.Lstat(path); err == nil {
			return path, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", nil
}

func (runtime *Runtime) Initialize(ctx context.Context) error {
	if err := runtime.assertBoundary(); err != nil {
		return err
	}
	if err := runtime.requireTools(); err != nil {
		return err
	}
	if runtime.Initialized() {
		fmt.Fprintf(runtime.config.Stderr, "  [ ok ] host credential ledger already initialized at %s\n", runtime.config.Root)
		return runtime.ensurePQIdentity(ctx)
	}
	if partial, err := runtime.PartialIdentity(); err != nil {
		return err
	} else if partial != "" {
		return fmt.Errorf("incomplete key identity already exists at %s", partial)
	}
	for _, directory := range []string{
		runtime.config.Root, runtime.idDirectory, runtime.peersDirectory,
		runtime.stateDirectory, runtime.quarantine,
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(directory, 0o700); err != nil {
			return err
		}
	}
	// A new host is post-quantum only: its age identity is a hybrid key and
	// it never writes a PQ statement.
	if _, err := runtime.run(ctx, runtime.ageKeygen, []string{"-pq", "-o", runtime.ageIdentity}, nil, nil); err != nil {
		return fmt.Errorf("generate age identity: %w", err)
	}
	if err := os.Chmod(runtime.ageIdentity, 0o600); err != nil {
		return err
	}
	if _, err := runtime.run(ctx, runtime.sshKeygen,
		[]string{"-q", "-t", "ed25519", "-N", "", "-C", "subyard-credentials-host", "-f", runtime.signingKey}, nil, nil); err != nil {
		return fmt.Errorf("generate credential signing key: %w", err)
	}
	if err := os.Chmod(runtime.signingKey, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(runtime.signingPublic, 0o644); err != nil {
		return err
	}
	public, err := os.ReadFile(runtime.signingPublic)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(public)
	actor := "host-" + hex.EncodeToString(digest[:8])
	recipientOutput, err := runtime.run(ctx, runtime.ageKeygen, []string{"-y", runtime.ageIdentity}, nil, nil)
	if err != nil {
		return fmt.Errorf("derive age recipient: %w", err)
	}
	identity := Identity{
		SchemaVersion: credentialSchema, ActorID: actor, IdentityScope: "host",
		AgeRecipient: strings.TrimSpace(string(recipientOutput)), SigningPublic: strings.TrimSpace(string(public)),
	}
	if err := validateIdentity(identity); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(identity, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWrite(runtime.identityFile, append(payload, '\n'), 0o600); err != nil {
		return err
	}
	if err := atomicWrite(runtime.allowedSigners, nil, 0o600); err != nil {
		return err
	}
	if err := runtime.addAllowedSigner(identity.ActorID, identity.SigningPublic); err != nil {
		return err
	}
	if err := runtime.initRepository(ctx, runtime.shared, runtime.sharedBare); err != nil {
		return err
	}
	if err := runtime.initRepository(ctx, runtime.local, ""); err != nil {
		return err
	}
	if err := atomicWrite(filepath.Join(runtime.stateDirectory, "counter"), []byte("0\n"), 0o600); err != nil {
		return err
	}
	fmt.Fprintf(runtime.config.Stderr, "  [ ok ] initialized host-only credential ledger at %s\n", runtime.config.Root)
	return nil
}

func (runtime *Runtime) Identity() (Identity, error) {
	if err := runtime.requireInitialized(); err != nil {
		return Identity{}, err
	}
	return runtime.rawIdentity()
}

func (runtime *Runtime) rawIdentity() (Identity, error) {
	var identity Identity
	if err := readProtectedJSON(runtime.identityFile, &identity); err != nil {
		return Identity{}, err
	}
	if err := validateIdentity(identity); err != nil {
		return Identity{}, err
	}
	return identity, nil
}

func (runtime *Runtime) assertBoundary() error {
	root, err := canonicalPath(runtime.config.Root)
	if err != nil {
		return err
	}
	repository, err := canonicalPath(runtime.config.RepositoryRoot)
	if err != nil {
		return err
	}
	hostBase, err := canonicalPath(runtime.config.HostBase)
	if err != nil {
		return err
	}
	if root == string(filepath.Separator) {
		return errors.New("SUBYARD_KEYS_ROOT cannot be the filesystem root")
	}
	if pathWithin(root, repository) {
		return fmt.Errorf("SUBYARD_KEYS_ROOT must stay outside the Subyard checkout: %s", root)
	}
	if pathWithin(root, hostBase) {
		return fmt.Errorf("SUBYARD_KEYS_ROOT must stay outside HOST_BASE and every managed yard mount: %s", root)
	}
	return nil
}

func (runtime *Runtime) requireInitialized() error {
	if err := runtime.assertBoundary(); err != nil {
		return err
	}
	if !runtime.Initialized() {
		return errors.New("host credential ledger is not initialized — run: yard init")
	}
	return runtime.requireTools()
}

// requireTools checks the tools in a fixed order, so the first missing one is reported stably.
func (runtime *Runtime) requireTools() error {
	for _, tool := range [][2]string{{"git", runtime.git}, {"ssh-keygen", runtime.sshKeygen}} {
		if _, err := exec.LookPath(tool[1]); err != nil {
			return fmt.Errorf("%s is required for encrypted credential ledgers", tool[0])
		}
	}
	for _, tool := range [][2]string{{"SOPS", runtime.sops}, {"age", runtime.ageKeygen}} {
		info, err := os.Stat(tool[1])
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return fmt.Errorf("pinned %s is missing — run: yard init", tool[0])
		}
	}
	return nil
}

func (runtime *Runtime) withLock(ctx context.Context, run func() error) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(runtime.config.Root, 0o700); err != nil {
		return err
	}
	// Polling lets a cancelled command, or one whose wait ran out, stop waiting.
	lock, err := safefs.Lock(ctx, runtime.lockFile, false, 50*time.Millisecond)
	if err != nil {
		return err
	}
	defer lock.Release()
	runtime.lockHeld.Add(1)
	defer runtime.lockHeld.Add(-1)
	return run()
}

// ledgerBusy marks a peer-invoked exchange action that found this ledger
// locked; the calling peer treats it as "deliver on a later sync".
const ledgerBusy = credential.SyncErrorLedgerBusy

// withPeerLock serves an exchange action that a peer calls while it holds its
// own ledger lock. Two mutually active peers that sync each other at once
// would wait on each other forever with a blocking lock, so this one gives up
// after SUBYARD_KEYS_PEER_LOCK_SECONDS (default 10).
func (runtime *Runtime) withPeerLock(ctx context.Context, run func() error) error {
	if err := os.MkdirAll(runtime.config.Root, 0o700); err != nil {
		return err
	}
	wait, cancel := context.WithTimeoutCause(ctx,
		time.Duration(positiveInt(runtime.env["SUBYARD_KEYS_PEER_LOCK_SECONDS"], 10))*time.Second, errors.New(ledgerBusy))
	defer cancel()
	lock, err := safefs.Lock(wait, runtime.lockFile, false, 50*time.Millisecond)
	if err != nil {
		if context.Cause(ctx) == nil && context.Cause(wait) != nil {
			return fmt.Errorf("%s; it is applied on a later sync", ledgerBusy)
		}
		return err
	}
	defer lock.Release()
	runtime.lockHeld.Add(1)
	defer runtime.lockHeld.Add(-1)
	return run()
}

// peerBusy reports whether a peer refused an exchange action because its
// ledger was locked, which happens when both peers sync each other at once.
func peerBusy(err error) bool {
	return err != nil && strings.Contains(err.Error(), ledgerBusy)
}

func (runtime *Runtime) nextCounter() (int64, error) {
	path := filepath.Join(runtime.stateDirectory, "counter")
	payload, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	current := int64(0)
	if len(payload) != 0 {
		current, err = strconv.ParseInt(strings.TrimSpace(string(payload)), 10, 64)
		if err != nil || current < 0 {
			return 0, errors.New("invalid key actor counter")
		}
	}
	current++
	if err := atomicWrite(path, []byte(strconv.FormatInt(current, 10)+"\n"), 0o600); err != nil {
		return 0, err
	}
	return current, nil
}

func (runtime *Runtime) initRepository(ctx context.Context, repository, origin string) error {
	if origin != "" {
		if _, err := runtime.gitRun(ctx, "", "init", "--bare", "--initial-branch=main", origin); err != nil {
			return err
		}
		if _, err := runtime.gitRun(ctx, "", "clone", "-q", origin, repository); err != nil {
			return err
		}
	} else if _, err := runtime.gitRun(ctx, "", "init", "-q", "--initial-branch=main", repository); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(repository, "records"), 0o700); err != nil {
		return err
	}
	if err := atomicWrite(filepath.Join(repository, ".ledger"), nil, 0o600); err != nil {
		return err
	}
	if _, err := runtime.gitRun(ctx, repository, "add", ".ledger"); err != nil {
		return err
	}
	if _, err := runtime.gitSigned(ctx, repository, "commit", "--allow-empty", "-S", "-m", "Initialize encrypted credential ledger"); err != nil {
		return err
	}
	if origin != "" {
		_, err := runtime.gitRun(ctx, repository, "push", "-q", "-u", "origin", "main")
		return err
	}
	return nil
}

func (runtime *Runtime) gitRun(ctx context.Context, repository string, arguments ...string) ([]byte, error) {
	args := make([]string, 0, len(arguments)+3)
	if repository != "" {
		args = append(args, "-C", repository, "-c", "core.hooksPath=/dev/null")
	}
	args = append(args, arguments...)
	return runtime.run(ctx, runtime.git, args, nil, nil)
}

func (runtime *Runtime) gitSigned(ctx context.Context, repository string, arguments ...string) ([]byte, error) {
	identity, err := runtime.rawIdentity()
	if err != nil {
		return nil, err
	}
	args := []string{
		"-C", repository, "-c", "core.hooksPath=/dev/null",
		"-c", "user.name=" + identity.ActorID, "-c", "user.email=" + identity.ActorID + "@subyard.invalid",
		"-c", "gpg.format=ssh", "-c", "user.signingkey=" + runtime.signingKey,
		"-c", "gpg.ssh.allowedSignersFile=" + runtime.allowedSigners, "-c", "commit.gpgsign=true",
	}
	args = append(args, arguments...)
	return runtime.run(ctx, runtime.git, args, nil, nil)
}

func (runtime *Runtime) run(
	ctx context.Context,
	program string,
	arguments []string,
	stdin io.Reader,
	extraEnvironment map[string]string,
) ([]byte, error) {
	return runtime.runWithEnvironment(
		ctx, program, arguments, stdin, runtime.config.Environment, extraEnvironment,
	)
}

func (runtime *Runtime) runWithEnvironment(
	ctx context.Context,
	program string,
	arguments []string,
	stdin io.Reader,
	environment []string,
	extraEnvironment map[string]string,
) ([]byte, error) {
	command := exec.CommandContext(ctx, program, arguments...)
	if program == runtime.git {
		// A killed git leaves index.lock, which blocks every later ledger
		// write; on SIGTERM it removes its lock files.
		command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
		command.WaitDelay = gitWaitDelay
	}
	command.Dir = runtime.config.RepositoryRoot
	command.Env = append([]string(nil), environment...)
	for key, value := range extraEnvironment {
		command.Env = append(command.Env, key+"="+value)
	}
	command.Stdin = stdin
	stdout := &limitedBuffer{limit: maximumOutput}
	stderr := &limitedBuffer{limit: maximumOutput}
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		exitCode := -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			exitCode = exit.ExitCode()
		}
		return nil, &toolError{message: message, exitCode: exitCode}
	}
	if stdout.exceeded || stderr.exceeded {
		return nil, errors.New("credential tool output exceeded limit")
	}
	return append([]byte(nil), stdout.Bytes()...), nil
}

func (runtime *Runtime) addAllowedSigner(actor, public string) error {
	if !domain.SafeID(actor) {
		return fmt.Errorf("invalid key actor ID %q", actor)
	}
	fields := strings.Fields(public)
	if len(fields) < 2 || fields[0] != "ssh-ed25519" {
		return fmt.Errorf("peer %q did not provide an ed25519 signing key", actor)
	}
	payload, err := os.ReadFile(runtime.allowedSigners)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, line := range strings.Split(string(payload), "\n") {
		parts := strings.Fields(line)
		if len(parts) != 0 && parts[0] == actor {
			return nil
		}
	}
	payload = append(payload, []byte(fmt.Sprintf("%s %s %s\n", actor, fields[0], fields[1]))...)
	return atomicWrite(runtime.allowedSigners, payload, 0o600)
}

func validateIdentity(identity Identity) error {
	if identity.SchemaVersion != credentialSchema || identity.IdentityScope != "host" ||
		!domain.SafeID(identity.ActorID) || !strings.HasPrefix(identity.AgeRecipient, "age1") ||
		strings.ContainsAny(identity.AgeRecipient, "\r\n\x00") ||
		!strings.HasPrefix(identity.SigningPublic, "ssh-ed25519 ") ||
		strings.ContainsAny(identity.SigningPublic, "\r\n\x00") {
		return errors.New("credential host identity is invalid")
	}
	return nil
}

func readProtectedJSON(path string, target any) error {
	return readProtectedJSONLimit(path, target, maximumOutput)
}

func readProtectedJSONLimit(path string, target any, limit int64) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o077 != 0 {
		return errors.New("protected JSON is not a private regular file")
	}
	if info.Size() > limit {
		return errors.New("protected JSON exceeds size limit")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, limit+1))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("protected JSON has trailing data")
	}
	return nil
}

func atomicWrite(path string, payload []byte, mode os.FileMode) error {
	return safefs.WriteFile(path, payload, safefs.Options{
		Mode: mode, ParentMode: 0o700, TempPattern: ".subyard-write-*",
	})
}

func randomHex(bytesCount int) (string, error) {
	payload := make([]byte, bytesCount)
	if _, err := rand.Read(payload); err != nil {
		return "", err
	}
	return hex.EncodeToString(payload), nil
}

func canonicalPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	absolute = filepath.Clean(absolute)
	probe := absolute
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(probe)
		if err == nil {
			for index := len(suffix) - 1; index >= 0; index-- {
				resolved = filepath.Join(resolved, suffix[index])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return absolute, nil
		}
		suffix = append(suffix, filepath.Base(probe))
		probe = parent
	}
}

func pathWithin(path, root string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func environmentMap(environment []string) map[string]string {
	result := make(map[string]string, len(environment))
	for _, pair := range environment {
		key, value, ok := strings.Cut(pair, "=")
		if ok {
			result[key] = value
		}
	}
	return result
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func positiveInt(value string, fallback int) int {
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < 1 {
		return fallback
	}
	return parsed
}

type limitedBuffer struct {
	bytes.Buffer
	limit    int
	exceeded bool
}

// Do not inherit bytes.Buffer.ReadFrom: io.Copy would bypass the output limit.
func (buffer *limitedBuffer) ReadFrom(reader io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{buffer}, reader)
}

func (buffer *limitedBuffer) Write(payload []byte) (int, error) {
	written := len(payload)
	remaining := buffer.limit - buffer.Len()
	if remaining <= 0 {
		buffer.exceeded = true
		return written, nil
	}
	if len(payload) > remaining {
		payload = payload[:remaining]
		buffer.exceeded = true
	}
	_, _ = buffer.Buffer.Write(payload)
	return written, nil
}

func (runtime *Runtime) now() time.Time { return time.Now().UTC().Truncate(time.Second) }
