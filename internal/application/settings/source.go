package settings

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/safefs"
)

const sourceStagePrefix = ".subyard-config-source-"

const sourceInitCandidatePrefix = ".subyard-config-source-init-"

type ConnectRequest struct {
	Origin      string
	Checkout    string
	HostID      string
	Initialize  bool
	Materialize bool
}

type PreparedConnect struct {
	Origin           string
	Checkout         string
	stage            string
	existingAncestor string
	Preview          configsync.Plan
	options          configsync.Options
	NeedsClone       bool
	NeedsRegister    bool
	InitialPush      bool
	initialBranch    string
	InitialCommit    string
	InitialCandidate string
	candidateParent  string
	targetBranch     string
}

func (service *Service) PrepareConnect(
	ctx context.Context,
	loaded config.Loaded,
	request ConnectRequest,
) (*PreparedConnect, error) {
	origin, err := normalizeGitSource(request.Origin, service.WorkingDirectory)
	if err != nil {
		return nil, err
	}
	record, registered, err := configsync.ReadSourceRecord(
		loaded.Context.Paths.ConfigHome,
	)
	if err != nil {
		return nil, err
	}
	checkout := request.Checkout
	if checkout == "" && registered {
		checkout = record.Checkout
	}
	if checkout == "" {
		checkout = filepath.Join(
			loaded.Context.Paths.OperatorHome, ".local", "share", "subyard-config",
		)
	}
	if !filepath.IsAbs(checkout) {
		checkout = filepath.Join(service.WorkingDirectory, checkout)
	}
	checkout, err = filepath.Abs(checkout)
	if err != nil {
		return nil, err
	}
	checkout = filepath.Clean(checkout)
	if err := validateCheckoutBoundary(
		checkout, loaded.Context.Paths, service.RepositoryRoot,
	); err != nil {
		return nil, err
	}
	if registered && checkout != record.Checkout {
		return nil, fmt.Errorf(
			"configuration source is already registered at %s", record.Checkout,
		)
	}
	prepared := &PreparedConnect{
		Origin:        origin,
		Checkout:      checkout,
		NeedsRegister: !registered,
	}
	info, statErr := os.Lstat(checkout)
	switch {
	case statErr == nil:
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, errors.New("configuration source checkout must be a real directory")
		}
		if err := service.verifyOrigin(ctx, checkout, origin); err != nil {
			return nil, err
		}
	case errors.Is(statErr, os.ErrNotExist):
		ancestor, err := privateCheckoutAncestor(filepath.Dir(checkout))
		if err != nil {
			return nil, err
		}
		stage, err := os.MkdirTemp(ancestor, sourceStagePrefix)
		if err != nil {
			return nil, err
		}
		if err := os.Chmod(stage, 0o700); err != nil {
			_ = os.Remove(stage)
			return nil, err
		}
		prepared.stage = stage
		prepared.existingAncestor = ancestor
		prepared.NeedsClone = true
		if err := service.cloneSource(ctx, origin, stage); err != nil {
			prepared.Cleanup()
			return nil, err
		}
	default:
		return nil, statErr
	}
	sourceRoot := checkout
	if prepared.NeedsClone {
		sourceRoot = prepared.stage
	}
	environment := make(map[string]string, len(service.Environment)+1)
	for name, value := range service.Environment {
		environment[name] = value
	}
	if request.HostID != "" {
		environment["SUBYARD_HOST_ID"] = request.HostID
	}
	sourceHead, headErr := service.gitInspect(
		ctx, sourceRoot, "rev-parse", "--verify", "HEAD",
	)
	if headErr != nil {
		if !request.Initialize {
			prepared.Cleanup()
			return nil, errors.New(
				"configuration repository has no commit; repeat connect with --init to create the initial manifest",
			)
		}
		if !prepared.NeedsClone {
			prepared.candidateParent, prepared.InitialCandidate, err =
				service.cloneInitialCandidate(ctx, origin)
			if err != nil {
				prepared.Cleanup()
				return nil, err
			}
			sourceRoot = prepared.InitialCandidate
			prepared.targetBranch, err = service.gitInspect(
				ctx, checkout, "symbolic-ref", "--quiet", "--short", "HEAD",
			)
			prepared.targetBranch = strings.TrimSpace(prepared.targetBranch)
			if err != nil || prepared.targetBranch == "" {
				prepared.Cleanup()
				return nil, errors.New("empty configuration checkout has no unborn branch")
			}
		}
		hostID, _, err := configsync.ResolveHostID(loaded.Context.Paths.ConfigHome, environment)
		if err != nil {
			prepared.Cleanup()
			return nil, err
		}
		branch, branchErr := service.initializeSource(ctx, sourceRoot, hostID)
		if branchErr != nil {
			prepared.Cleanup()
			return nil, branchErr
		}
		if prepared.targetBranch != "" && prepared.targetBranch != branch {
			prepared.Cleanup()
			return nil, errors.New("prepared initial branch does not match the empty checkout")
		}
		prepared.InitialCommit, err = service.GitOutput(
			ctx, sourceRoot, "rev-parse", "--verify", "HEAD",
		)
		if err != nil {
			prepared.Cleanup()
			return nil, err
		}
		prepared.InitialCommit = strings.TrimSpace(prepared.InitialCommit)
		prepared.InitialPush = true
		prepared.initialBranch = branch
	} else if request.Initialize {
		_ = sourceHead
		prepared.Cleanup()
		return nil, errors.New(
			"--init is only valid for an empty configuration repository",
		)
	}
	prepared.options = configsync.Options{
		SourceRoot: sourceRoot, SourceIdentityRoot: checkout,
		ConfigHome:     loaded.Context.Paths.ConfigHome,
		RepositoryRoot: service.RepositoryRoot,
		OperatorHome:   loaded.Context.Paths.OperatorHome,
		Environment:    environment,
		FileSettings:   config.SyncableFileMappings(loaded),
		Adopt:          true,
		YardInUse:      service.YardInUse(loaded),
	}
	prepared.Preview, err = configsync.BuildPlan(prepared.options)
	if err != nil {
		prepared.Cleanup()
		return nil, err
	}
	if request.HostID != "" && prepared.Preview.HostID != request.HostID {
		prepared.Cleanup()
		return nil, fmt.Errorf(
			"saved owner host ID is %q, not requested %q",
			prepared.Preview.HostID, request.HostID,
		)
	}
	return prepared, nil
}

func (service *Service) cloneInitialCandidate(
	ctx context.Context,
	origin string,
) (string, string, error) {
	parent, err := os.MkdirTemp("", sourceInitCandidatePrefix)
	if err != nil {
		return "", "", err
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		_ = os.Remove(parent)
		return "", "", err
	}
	candidate := filepath.Join(parent, "candidate")
	if err := service.cloneSource(ctx, origin, candidate); err != nil {
		_ = os.RemoveAll(parent)
		return "", "", err
	}
	return parent, candidate, nil
}

func (service *Service) initializeSource(
	ctx context.Context,
	checkout string,
	hostID string,
) (string, error) {
	if _, err := service.GitOutput(
		ctx, checkout, "var", "GIT_AUTHOR_IDENT",
	); err != nil {
		return "", errors.New(
			"Git author identity is not configured; set user.name and user.email for the operator account",
		)
	}
	branch, err := service.GitOutput(
		ctx, checkout, "symbolic-ref", "--quiet", "--short", "HEAD",
	)
	branch = strings.TrimSpace(branch)
	if err != nil || branch == "" {
		branch = "main"
		if err := service.GitRun(
			ctx, checkout, "symbolic-ref", "HEAD", "refs/heads/"+branch,
		); err != nil {
			return "", fmt.Errorf("initialize Git branch: %w", err)
		}
	}
	manifest := filepath.Join(checkout, "subyard-config.json")
	if err := safefs.WriteFile(
		manifest, []byte("{\n  \"schemaVersion\": 1\n}\n"), safefs.Options{Mode: 0o600},
	); err != nil {
		return "", err
	}
	if err := service.GitRun(
		ctx, checkout, "add", "--", "subyard-config.json",
	); err != nil {
		return "", fmt.Errorf("stage initial configuration manifest: %w", err)
	}
	if err := service.GitRun(
		ctx, checkout, "commit", "--quiet", "-m",
		"Initialize Subyard configuration", "-m", configsync.WriterTrailer+": "+hostID,
	); err != nil {
		return "", fmt.Errorf("create initial configuration commit: %w", err)
	}
	return branch, nil
}

func (service *Service) cloneSource(
	ctx context.Context,
	origin string,
	destination string,
) error {
	err := service.forPlan(ctx).cloneWithEnvironment(ctx, origin, destination, nil)
	if errors.Is(err, errGitClone) {
		return classifyGitRefusal(err)
	}
	return err
}

func (service *Service) cloneRegisteredSource(
	ctx context.Context,
	origin string,
	destination string,
) error {
	return service.cloneWithEnvironment(
		ctx, origin, destination, gitInspectionOverrides(),
	)
}

func (service *Service) cloneWithEnvironment(
	ctx context.Context,
	origin string,
	destination string,
	environment map[string]string,
) error {
	_, stderr, err := service.Git.Run(ctx, service.gitCommand(filepath.Dir(destination), environment,
		"clone", "--quiet", "--", origin, destination))
	if err != nil {
		message := strings.TrimSpace(string(stderr))
		if len(message) > 4096 {
			message = message[:4096] + "..."
		}
		if message == "" {
			message = err.Error()
		}
		return fmt.Errorf("%w: %s", errGitClone, message)
	}
	if err := hardenCheckout(destination); err != nil {
		return fmt.Errorf("protect cloned configuration source: %w", err)
	}
	return service.verifyOrigin(ctx, destination, origin)
}

func (service *Service) verifyOrigin(
	ctx context.Context,
	checkout string,
	expected string,
) error {
	output, err := service.gitInspect(
		ctx, checkout, "remote", "get-url", "origin",
	)
	if err != nil {
		return errors.New("configuration source checkout has no readable Git origin")
	}
	actual := strings.TrimSpace(output)
	if actual != expected {
		return fmt.Errorf(
			"configuration source checkout origin does not match the requested Git URL",
		)
	}
	return nil
}

func normalizeGitSource(value, workingDirectory string) (string, error) {
	if value == "" || value != strings.TrimSpace(value) ||
		strings.ContainsAny(value, "\x00\r\n") {
		return "", errors.New("Git URL is empty or contains unsafe characters")
	}
	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme == "" {
			return "", errors.New("Git URL is invalid")
		}
		switch parsed.Scheme {
		case "https", "ssh", "git", "file":
		default:
			return "", fmt.Errorf("Git URL scheme %q is not supported", parsed.Scheme)
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", errors.New("Git URL must not contain a query or fragment")
		}
		if parsed.User != nil {
			_, password := parsed.User.Password()
			if password || parsed.Scheme == "https" {
				return "", errors.New(
					"Git credentials must not be embedded in the URL",
				)
			}
		}
		return value, nil
	}
	if ports.GitSCPStyle(value) {
		return value, nil
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(workingDirectory, value)
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	return filepath.Clean(absolute), nil
}

func validateCheckoutBoundary(
	checkout string,
	paths domain.RuntimePaths,
	repositoryRoot string,
) error {
	if checkout == string(filepath.Separator) || checkout == paths.OperatorHome {
		return errors.New("configuration source checkout target is too broad")
	}
	for label, root := range map[string]string{
		"live configuration": paths.ConfigHome,
		"Subyard data":       paths.DataHome,
		"runtime repository": repositoryRoot,
	} {
		if pathContains(checkout, root) || pathContains(root, checkout) {
			return fmt.Errorf(
				"configuration source checkout must not overlap %s root %s",
				label, root,
			)
		}
	}
	return nil
}

func pathContains(root, target string) bool {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	relative, err := filepath.Rel(root, target)
	return err == nil && relative != ".." &&
		!strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func (prepared *PreparedConnect) Cleanup() {
	if prepared == nil {
		return
	}
	if prepared.stage != "" {
		parent := filepath.Dir(prepared.stage)
		if parent == prepared.existingAncestor &&
			strings.HasPrefix(filepath.Base(prepared.stage), sourceStagePrefix) {
			_ = os.RemoveAll(prepared.stage)
		}
		prepared.stage = ""
	}
	if prepared.candidateParent != "" &&
		filepath.Dir(prepared.InitialCandidate) == prepared.candidateParent &&
		strings.HasPrefix(filepath.Base(prepared.candidateParent), sourceInitCandidatePrefix) {
		_ = os.RemoveAll(prepared.candidateParent)
	}
	prepared.InitialCandidate = ""
	prepared.candidateParent = ""
}

// Connect installs, registers and applies the approved source, then
// pushes its initial commit.
func (service *Service) Connect(ctx context.Context, prepared *PreparedConnect) (configsync.Plan, error) {
	if prepared.NeedsClone {
		if err := installCheckout(
			prepared.stage, prepared.Checkout, prepared.existingAncestor,
		); err != nil {
			return configsync.Plan{}, err
		}
		prepared.stage = ""
	}
	if prepared.InitialCandidate != "" {
		if err := service.installInitialCandidate(ctx, prepared); err != nil {
			return configsync.Plan{}, err
		}
	}
	finalOptions := prepared.options
	finalOptions.SourceRoot = prepared.Checkout
	finalOptions.SourceIdentityRoot = prepared.Checkout
	finalPlan, err := configsync.BuildPlan(finalOptions)
	if err != nil {
		return configsync.Plan{}, fmt.Errorf(
			"revalidate installed configuration source: %w", err,
		)
	}
	if finalPlan.Digest != prepared.Preview.Digest {
		return configsync.Plan{}, errors.New(
			"configuration source or live settings changed after preview; rerun connect",
		)
	}
	if err := configsync.RegisterSourceOrigin(
		finalOptions.ConfigHome, prepared.Checkout, prepared.Origin,
	); err != nil {
		return configsync.Plan{}, err
	}
	if err := configsync.Apply(finalPlan); err != nil {
		return configsync.Plan{}, err
	}
	if prepared.InitialPush {
		refspec := "HEAD:refs/heads/" + prepared.initialBranch
		if err := service.GitRun(
			ctx, prepared.Checkout, "push", "--porcelain", "--set-upstream",
			"origin", refspec,
		); err != nil {
			return configsync.Plan{}, fmt.Errorf(
				"push initial configuration commit: %w; checkout remains registered and ahead for a safe retry",
				err,
			)
		}
	}
	return finalPlan, nil
}

func (service *Service) installInitialCandidate(
	ctx context.Context,
	prepared *PreparedConnect,
) error {
	if err := service.verifyOrigin(ctx, prepared.Checkout, prepared.Origin); err != nil {
		return err
	}
	if head, err := service.GitOutput(
		ctx, prepared.Checkout, "rev-parse", "--verify", "HEAD",
	); err == nil || strings.TrimSpace(head) != "" {
		return errors.New("configuration source checkout gained a commit after preview")
	}
	branch, err := service.GitOutput(
		ctx, prepared.Checkout, "symbolic-ref", "--quiet", "--short", "HEAD",
	)
	if err != nil || strings.TrimSpace(branch) != prepared.targetBranch {
		return errors.New("configuration source checkout branch changed after preview")
	}
	status, err := service.GitOutput(
		ctx, prepared.Checkout, "status", "--porcelain=v1", "--untracked-files=all",
	)
	if err != nil || strings.TrimSpace(status) != "" {
		return errors.New("configuration source checkout changed after preview")
	}
	refs, err := service.GitOutput(
		ctx, prepared.Checkout, "for-each-ref", "--format=%(refname):%(objectname)",
	)
	if err != nil || strings.TrimSpace(refs) != "" {
		return errors.New("configuration source checkout refs changed after preview")
	}
	candidate, err := service.GitOutput(
		ctx, prepared.InitialCandidate, "rev-parse", "--verify", "HEAD",
	)
	if err != nil || strings.TrimSpace(candidate) != prepared.InitialCommit {
		return errors.New("prepared initial configuration commit changed")
	}
	if err := service.GitRun(
		ctx, prepared.Checkout, "fetch", "--quiet", "--no-tags", "--",
		prepared.InitialCandidate, prepared.InitialCommit,
	); err != nil {
		return fmt.Errorf("import prepared initial configuration commit: %w", err)
	}
	if err := service.GitRun(
		ctx, prepared.Checkout, "reset", "--hard", prepared.InitialCommit,
	); err != nil {
		return fmt.Errorf("initialize configuration checkout: %w", err)
	}
	return hardenCheckout(prepared.Checkout)
}
