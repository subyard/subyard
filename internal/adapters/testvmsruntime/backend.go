package testvmsruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/safefs"
)

// sourceDigest covers the non-test Go sources of this package. dev/build-engine.sh
// embeds it; a plain go build leaves it empty and its whole executable counts.
var sourceDigest string

type Backend struct {
	LogicalRepositoryRoot string
	RepositoryRoot        string
	DataHome              string
	ConfigHome            string
	Dispatcher            string
	Project               string
	Instance              string
	YardName              string
	DesiredPower          domain.DesiredPower
	HostMemory            bool
	Environment           map[string]string
	Runner                CommandRunner
	Output                io.Writer
	Start                 func(context.Context) error
	Stop                  func(context.Context) error
}

type backendState struct {
	diskBudget      string
	cacheBudget     string
	diskReserve     string
	memoryReserve   string
	vmOverhead      string
	maxCPU          string
	maxMemory       string
	maxDisk         string
	enabled         string
	cpu             string
	image           string
	memory          string
	disk            string
	slotCount       string
	bootTimeout     string
	brokerSource    string
	engineHash      string
	marker          string
	clientDirectory string
	provision       string
	downloadHelper  string
}

func (backend *Backend) Converged(ctx context.Context) (bool, error) {
	return backend.observeReadiness(ctx, false)
}

// Verify reports the first failed readiness check after applying the backend.
// Initial observation uses Converged so expected drift stays quiet.
func (backend *Backend) Verify(ctx context.Context) (bool, error) {
	return backend.observeReadiness(ctx, true)
}

func (backend *Backend) observeReadiness(ctx context.Context, diagnostic bool) (bool, error) {
	notReady := func(reason string, cause, observationError error) (bool, error) {
		if diagnostic || observationError != nil {
			return false, NewReadinessError(backend.YardName, reason, cause)
		}
		return false, nil
	}
	state, err := backend.state()
	if err != nil {
		return notReady("backend engine or configuration could not be inspected", err, err)
	}
	if backend.Runner == nil {
		backend.Runner = ProcessRunner{}
	}
	if ok, err := backend.hostMemoryConverged(ctx, state.enabled == "1" || backend.HostMemory); err != nil || !ok {
		reason := "host memory device is not converged"
		var check *doctorCheckError
		if errors.As(err, &check) {
			reason = check.reason
		}
		return notReady(reason, err, err)
	}
	marker, err := backend.incus(ctx, "config", "get", backend.Instance,
		"user.subyard.test_vms_revision", "--project", backend.Project)
	if err != nil {
		return notReady("backend revision could not be inspected", err, nil)
	}
	if strings.TrimSpace(marker) != state.marker {
		return notReady("backend revision differs", nil, nil)
	}
	outer, err := backend.outerState(ctx)
	if err != nil {
		return notReady("outer yard power state could not be inspected", err, nil)
	}
	if ok, err := backend.routeConverged(ctx, state, outer == "RUNNING"); err != nil || !ok {
		return notReady("published controller route is not converged", err, err)
	}
	if outer != "RUNNING" {
		if outer == "STOPPED" && backend.DesiredPower == domain.PowerStopped {
			return true, nil
		}
		return notReady("outer yard power state differs", nil, nil)
	}
	if backend.HostMemory && state.enabled != "1" {
		if _, err := backend.incus(ctx, "exec", backend.Instance, "--project", backend.Project,
			"--", DefaultInstalledPath, "_test-vms-host-memory-check"); err != nil {
			return notReady("physical host memory source is unavailable or unsafe", err, nil)
		}
	}
	arguments := []string{
		"exec", backend.Instance, "--project", backend.Project,
		"--env", "WANT_ENABLED=" + state.enabled,
		"--env", "WANT_ENGINE_HASH=" + state.engineHash,
	}
	if diagnostic {
		arguments = append(arguments, "--env", "WANT_DIAGNOSTIC=1")
	}
	arguments = append(arguments, "--", DefaultInstalledPath, "_test-vms-worker", "doctor")
	report, err := backend.incus(ctx, arguments...)
	// Released doctors return only an exit status. Their successful silent
	// result still proves the same readiness checks for retained runtimes.
	if diagnostic && (report != "" || err != nil) {
		if converged, reason := parseDoctorReport(report); !converged || err != nil {
			if converged {
				reason = doctorFallback
			}
			return notReady(reason, err, nil)
		}
	} else if err != nil {
		return false, nil
	}
	if current, err := backend.recipesCurrent(ctx); err != nil {
		return notReady("installed base recipes could not be inspected", err, nil)
	} else if !current {
		return notReady("installed base recipes differ", nil, nil)
	}
	return true, nil
}

// EngineChanged reports whether the installed broker runs another engine
// revision than this release ships. The revision covers this package's sources
// and provision.sh. Another executable of the same revision, base recipes, yard
// settings, power, routes and host units are drift that apply repairs in place.
func (backend *Backend) EngineChanged(ctx context.Context) (bool, error) {
	state, err := backend.state()
	if err != nil {
		return false, err
	}
	if backend.Runner == nil {
		backend.Runner = ProcessRunner{}
	}
	marker, err := backend.incus(ctx, "config", "get", backend.Instance,
		"user.subyard.test_vms_revision", "--project", backend.Project)
	if err != nil {
		return false, fmt.Errorf("inspect backend revision: %w", err)
	}
	return engineRevision(strings.TrimSpace(marker)) != engineRevision(state.marker), nil
}

// engineRevision is the engine component of a revision marker; a marker
// without one never matches a release.
func engineRevision(marker string) string {
	fields := strings.Split(marker, ":")
	if len(fields) < 2 {
		return ""
	}
	return fields[1]
}

func (backend *Backend) Apply(ctx context.Context) (err error) {
	state, err := backend.state()
	if err != nil {
		return err
	}
	return backend.apply(ctx, state)
}

func (backend *Backend) apply(ctx context.Context, state backendState) (err error) {
	if backend.Runner == nil {
		backend.Runner = ProcessRunner{}
	}
	if backend.Output == nil {
		backend.Output = io.Discard
	}
	if backend.DesiredPower != domain.PowerRunning && backend.DesiredPower != domain.PowerStopped {
		return errors.New("prepared desired power is required")
	}
	outer, err := backend.outerState(ctx)
	if err != nil {
		return fmt.Errorf("inspect outer yard: %w", err)
	}
	temporaryStart := false
	if outer != "RUNNING" {
		if outer != "STOPPED" {
			return fmt.Errorf("cannot reconcile nested VM backend while yard state is %q", outer)
		}
		if backend.Start == nil || backend.Stop == nil {
			return errors.New("temporary yard power callbacks are required")
		}
		if err := backend.Start(ctx); err != nil {
			return err
		}
		temporaryStart = backend.DesiredPower == domain.PowerStopped
	}
	defer func() {
		if !temporaryStart {
			return
		}
		if stopErr := backend.Stop(ctx); stopErr != nil {
			err = errors.Join(err, fmt.Errorf("restore desired stopped state: %w", stopErr))
		}
	}()

	marker, err := backend.incus(ctx, "config", "get", backend.Instance,
		"user.subyard.test_vms_revision", "--project", backend.Project)
	if err != nil {
		return fmt.Errorf("inspect backend revision: %w", err)
	}
	installed := strings.TrimSpace(marker)
	sameRevision := installed == state.marker
	// A broker that works keeps working until its new packages are at hand.
	download := state.enabled == "1" && installed != "" && !sameRevision
	restarts := false
	defer func() {
		if err != nil && restarts {
			backend.openAcquires(ctx)
		}
	}()
	restarts, err = backend.publishEngine(ctx, state, download)
	if err != nil {
		var failure *ports.StageNotStartedError
		if errors.As(err, &failure) && (ctx.Err() != nil || !backend.keepsBroker(ctx, state, installed)) {
			return failure.Cause
		}
		return err
	}
	if sameRevision {
		// Provisioning may restart the inner Incus, so a new executable of the
		// same revision skips it unless other drift remains.
		if current, err := backend.recipesCurrent(ctx); err == nil && !current {
			if err := backend.installRecipes(ctx); err != nil {
				return NewReadinessError(backend.YardName, "base recipes could not be replaced", err)
			}
		}
		if ready, err := backend.Converged(ctx); err == nil && ready {
			fmt.Fprintln(backend.Output, "  [ ok ] nested E2E VM engine replaced in place")
			return nil
		}
	}
	step := "all"
	if download {
		step = "install"
	} else if state.enabled == "1" && installed != "" {
		if restarts, err = backend.downloadPackages(ctx, state); err == nil && restarts {
			err = backend.awaitAcquires(ctx, state)
		}
		// This broker already runs the new executable, so none is kept.
		var failure *ports.StageNotStartedError
		if errors.As(err, &failure) {
			return failure.Cause
		}
		step = "install"
	}
	if restarts {
		fmt.Fprintf(backend.Output, "  [ .. ] updating Incus in the test yard: its requests wait at most %d min, or up to %d min longer if a test VM is still being created\n",
			int(poolHold/time.Minute), int(acquireWait/time.Minute))
	}
	return backend.provisionBroker(ctx, state, step)
}

const (
	// acquireWait bounds the wait for test VMs that are being created.
	acquireWait = 30 * time.Minute
	// poolHold bounds the time without an answer to a lease request. A client
	// gives its lease up after 15 minutes without one.
	poolHold = 10 * time.Minute
)

// downloadPackages fetches the inner packages and reports whether their
// installation restarts the inner Incus. After an interrupted installation
// guest-work.sh first repairs the packages, which can restart it too.
func (backend *Backend) downloadPackages(ctx context.Context, state backendState) (restarts bool, err error) {
	if _, err := backend.incus(ctx, "exec", backend.Instance, "--project", backend.Project,
		"--", "test", "-e", "/var/lib/subyard/guest-work-running"); err == nil {
		restarts = true
		if err := backend.awaitAcquires(ctx, state); err != nil {
			return restarts, err
		}
	}
	output, err := backend.runProvision(ctx, state, "download")
	if err != nil {
		return restarts, &ports.StageNotStartedError{Code: ports.StagePackagesUnavailable, Cause: err}
	}
	return restarts || slices.Contains(strings.Split(output, "\n"), "inner-incus=restarts"), nil
}

// awaitAcquires refuses new leases and waits until no VM is being created, which
// a restart of the inner Incus would break. The refusal ends by itself after
// minutes; a broker of an earlier release ignores it, so the installation checks
// again.
func (backend *Backend) awaitAcquires(ctx context.Context, state backendState) error {
	fmt.Fprintf(backend.Output, "  [ .. ] waiting for test VMs that are being created, at most %d min; until Incus in the test yard is updated, new leases are refused\n",
		int(acquireWait/time.Minute))
	if _, err := backend.runProvision(ctx, state, "wait"); err != nil {
		return &ports.StageNotStartedError{Code: ports.StageAcquireRunning, Cause: err}
	}
	return nil
}

// openAcquires ends a refusal early, also after the caller was interrupted.
func (backend *Backend) openAcquires(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, _ = backend.incus(ctx, "exec", backend.Instance, "--project", backend.Project,
		"--", "rm", "-f", "--", defaultStateDir+"/leases.json.update-until")
}

// keepsBroker reports a complete broker of an earlier release. One without a
// revision was never finished, and one that already runs the new executable
// under another revision is an update that failed after its rename.
func (backend *Backend) keepsBroker(ctx context.Context, state backendState, installed string) bool {
	if installed == "" || installed == state.marker {
		return installed != ""
	}
	sum, err := backend.incus(ctx, "exec", backend.Instance, "--project", backend.Project,
		"--", "sha256sum", DefaultInstalledPath)
	return err == nil && !strings.HasPrefix(sum, state.engineHash)
}

// publishEngine does everything that can fail while the installed engine is
// still in place, then renames the new one over it. Active lease workers keep
// their old inode while the next invocation sees the new engine. The owner
// mutation lock, held by every caller, makes the fixed candidate name safe. It
// reports, also with an error, whether the packages it downloaded restart the
// inner Incus.
func (backend *Backend) publishEngine(ctx context.Context, state backendState, download bool) (restarts bool, err error) {
	hostMemory := state.enabled == "1" || backend.HostMemory
	if hostMemory {
		if err := backend.reconcileHostMemory(ctx, true); err != nil {
			return false, &ports.StageNotStartedError{Code: ports.StageHostMemoryUnavailable, Cause: err}
		}
	}
	if download {
		if restarts, err = backend.downloadPackages(ctx, state); err != nil {
			return restarts, err
		}
	}
	candidate := DefaultInstalledPath + ".new"
	if err := streamGuestFile(ctx, backend.Runner, "incus", backend.Project, backend.Instance,
		backend.incusEnvironment(), backend.Dispatcher, candidate, "0:0", "0755", "yes"); err != nil {
		return restarts, &ports.StageNotStartedError{Code: ports.StageEngineCopyFailed, Cause: err}
	}
	if hostMemory {
		// Use the candidate checker even when upgrading an older broker. Fresh
		// setup has no broker config yet, and the installed engine stays intact
		// if the live source cannot be established.
		if _, err := backend.incus(ctx, "exec", backend.Instance, "--project", backend.Project,
			"--", candidate, "_test-vms-host-memory-check"); err != nil {
			return restarts, &ports.StageNotStartedError{Code: ports.StageHostMemoryUnavailable, Cause: err}
		}
	}
	if restarts {
		if err := backend.awaitAcquires(ctx, state); err != nil {
			return restarts, err
		}
	}
	// A lost connection can hide a finished rename, so its failure is not kept.
	_, err = backend.incus(ctx, "exec", backend.Instance, "--project", backend.Project,
		"--", "mv", "-fT", "--", candidate, DefaultInstalledPath)
	return restarts, err
}

func (backend *Backend) provisionBroker(ctx context.Context, state backendState, step string) error {
	fmt.Fprintln(backend.Output, "  [ .. ] reconciling nested VM physical backend")
	if err := backend.installRecipes(ctx); err != nil {
		return err
	}
	if _, err := backend.runProvision(ctx, state, step); err != nil {
		return err
	}
	if state.enabled == "1" {
		// The provisioned broker admits only granted keys: deliver the grant
		// list, including the owner host's own client key, before publication.
		if err := EnsureOwnerIdentity(ctx, backend.DataHome); err != nil {
			return err
		}
		grants, err := BuildGrants(backend.ConfigHome, backend.DataHome)
		if err != nil {
			return err
		}
		for _, skipped := range grants.Skipped {
			fmt.Fprintf(backend.Output, "test-VM grant skipped: %s\n", skipped)
		}
		if err := PushGrants(ctx, backend.Runner, "incus", backend.Project, backend.Instance, grants.Payload); err != nil {
			return err
		}
		if err := backend.publishRoute(ctx, state); err != nil {
			return err
		}
	} else {
		if !backend.HostMemory {
			if err := backend.reconcileHostMemory(ctx, false); err != nil {
				return err
			}
		}
		if err := backend.removeRoute(state); err != nil {
			return err
		}
	}
	if _, err := backend.incus(ctx, "config", "set", backend.Instance,
		"user.subyard.test_vms_revision", state.marker, "--project", backend.Project); err != nil {
		return err
	}
	if _, err := backend.incus(ctx, "config", "set", backend.Instance,
		"user.subyard.test_vms_spool_schema",
		fmt.Sprint(BrokerSpoolSchemaVersion),
		"--project", backend.Project); err != nil {
		return err
	}
	fmt.Fprintf(backend.Output, "  [ ok ] nested E2E VM backend reconciled (enabled=%s)\n",
		state.enabled)
	return nil
}

// runProvision streams the provisioner into the yard. "download" only fetches
// the packages, "wait" only waits for running acquires, "install" is the rest
// without another fetch, and "all" is a first installation. All but "wait" change
// packages, so guest-work.sh runs them.
func (backend *Backend) runProvision(ctx context.Context, state backendState, step string) (string, error) {
	downloadHelper, err := os.Open(state.downloadHelper)
	if err != nil {
		return "", err
	}
	defer downloadHelper.Close()
	provision, err := os.Open(state.provision)
	if err != nil {
		return "", err
	}
	defer provision.Close()
	payload := io.MultiReader(downloadHelper, provision)
	budgetValues := map[string]string{
		"E2E_DISK_BUDGET":    state.diskBudget,
		"E2E_CACHE_BUDGET":   state.cacheBudget,
		"E2E_DISK_RESERVE":   state.diskReserve,
		"E2E_MEMORY_RESERVE": state.memoryReserve,
		"E2E_VM_OVERHEAD":    state.vmOverhead,
		"E2E_VM_MAX_CPU":     state.maxCPU,
		"E2E_VM_MAX_MEMORY":  state.maxMemory,
		"E2E_VM_MAX_DISK":    state.maxDisk,
	}
	arguments := []string{"exec", backend.Instance, "--project", backend.Project}
	for _, name := range []string{
		"E2E_DISK_BUDGET", "E2E_CACHE_BUDGET", "E2E_DISK_RESERVE", "E2E_MEMORY_RESERVE", "E2E_VM_OVERHEAD",
		"NESTED_E2E_VMS", "DEV_USER", "E2E_VM_IMAGE", "E2E_VM_CPU", "E2E_VM_MEMORY",
		"E2E_VM_DISK", "E2E_VM_SLOT_COUNT", "E2E_VM_BOOT_TIMEOUT", "E2E_BROKER_SOURCE",
		"E2E_VM_MAX_CPU", "E2E_VM_MAX_MEMORY", "E2E_VM_MAX_DISK",
	} {
		value := backend.Environment[name]
		if value == "" {
			value = budgetValues[name]
		}
		if name == "E2E_BROKER_SOURCE" && value == "" {
			value = state.brokerSource
		}
		arguments = append(arguments, "--env", name+"="+value)
	}
	arguments = append(arguments, "--env", "E2E_PROVISION_STEP="+step, "--env", "E2E_AGENT_PUBLIC_KEY=",
		"--env", fmt.Sprint("E2E_POOL_WAIT_SECONDS=", int(acquireWait/time.Second)),
		"--env", fmt.Sprint("E2E_POOL_HOLD_SECONDS=", int(poolHold/time.Second)),
		"--")
	if step != "wait" {
		guestWork, err := os.ReadFile(filepath.Join(backend.RepositoryRoot, "scripts", "lib", "guest-work.sh"))
		if err != nil {
			return "", err
		}
		arguments = append(arguments, "bash", "-c", strings.TrimRight(string(guestWork), "\n"), "subyard-guest-work")
	}
	arguments = append(arguments, "bash", "-euo", "pipefail", "-s")
	run := func() ([]byte, []byte, error) { return backend.Runner.Run(ctx, "incus", arguments, nil, payload) }
	if runner, ok := backend.Runner.(scriptRunner); ok {
		run = func() ([]byte, []byte, error) { return runner.RunScript(ctx, "incus", arguments, payload) }
	}
	stdout, stderr, runErr := run()
	if runErr != nil && len(stderr) != 0 {
		fmt.Fprint(backend.Output, string(stderr))
	}
	var command *CommandError
	if errors.As(runErr, &command) {
		// The arguments are the whole yard configuration, not a diagnostic.
		failure := *command
		failure.Args = nil
		return "", &failure
	}
	return string(stdout), runErr
}

func (backend *Backend) state() (backendState, error) {
	value := func(name, fallback string) string {
		if backend.Environment[name] != "" {
			return backend.Environment[name]
		}
		return fallback
	}
	state := backendState{
		diskBudget:    value("E2E_DISK_BUDGET", config.DefaultTestVMDiskBudget),
		cacheBudget:   value("E2E_CACHE_BUDGET", config.DefaultTestVMCacheBudget),
		diskReserve:   value("E2E_DISK_RESERVE", config.DefaultTestVMDiskReserve),
		memoryReserve: value("E2E_MEMORY_RESERVE", config.DefaultTestVMMemoryReserve),
		vmOverhead:    value("E2E_VM_OVERHEAD", config.DefaultTestVMOverhead),
		maxCPU:        value("E2E_VM_MAX_CPU", config.DefaultTestVMMaxCPU),
		maxMemory:     value("E2E_VM_MAX_MEMORY", config.DefaultTestVMMaxMemory),
		maxDisk:       value("E2E_VM_MAX_DISK", config.DefaultTestVMMaxDisk),

		enabled: value("NESTED_E2E_VMS", "0"), cpu: value("E2E_VM_CPU", "4"),
		image:           value("E2E_VM_IMAGE", "images:debian/13/cloud"),
		memory:          value("E2E_VM_MEMORY", "4GiB"),
		disk:            value("E2E_VM_DISK", "20GiB"),
		slotCount:       value("E2E_VM_SLOT_COUNT", "2"),
		bootTimeout:     value("E2E_VM_BOOT_TIMEOUT", "300"),
		brokerSource:    value("E2E_BROKER_SOURCE", backend.YardName),
		provision:       filepath.Join(backend.RepositoryRoot, "scripts", "e2e-lab", "provision.sh"),
		downloadHelper:  filepath.Join(backend.RepositoryRoot, "scripts", "lib", "download.sh"),
		clientDirectory: backend.Environment["SUBYARD_E2E_CLIENT_EXPORT_DIR"],
	}
	if state.brokerSource == "" {
		state.brokerSource = "default"
	}
	if state.enabled != "0" && state.enabled != "1" {
		return state, errors.New("invalid NESTED_E2E_VMS")
	}
	if backend.Dispatcher == "" {
		return state, errors.New("test-vms engine source is required")
	}
	if state.clientDirectory == "" {
		yard := backend.YardName
		if yard == "" {
			yard = "default"
		}
		state.clientDirectory = filepath.Join(backend.DataHome, "e2e", "routes", yard)
	}
	engineHash, err := fileSHA256(backend.Dispatcher)
	if err != nil {
		return state, err
	}
	provisionHash, err := fileSHA256(state.provision)
	if err != nil {
		return state, err
	}
	state.engineHash = engineHash
	source := sourceDigest
	if source == "" {
		source = engineHash
	}
	revision := sha256.Sum256([]byte(source + "\n" + provisionHash + "\n"))
	state.marker = strings.Join([]string{
		state.enabled, hex.EncodeToString(revision[:]), state.image, state.cpu,
		state.memory, state.disk, state.slotCount, state.bootTimeout,
		state.brokerSource, state.diskBudget, state.cacheBudget, state.diskReserve, state.memoryReserve, state.vmOverhead,
		state.maxCPU, state.maxMemory, state.maxDisk,
	}, ":")
	return state, nil
}

func (backend *Backend) routeConverged(
	ctx context.Context,
	state backendState,
	running bool,
) (bool, error) {
	if state.enabled != "1" {
		_, err := os.Lstat(filepath.Join(state.clientDirectory, "current"))
		return os.IsNotExist(err), nil
	}
	published, exists, err := ReadPublishedRoute(state.clientDirectory)
	if err != nil || !exists {
		return false, err
	}
	if !running {
		return true, nil
	}
	observed, err := backend.observeRoute(ctx)
	if err != nil {
		return false, err
	}
	return published == observed, nil
}

func (backend *Backend) observeRoute(ctx context.Context) (RouteIdentity, error) {
	return ObserveRoute(func(arguments ...string) (string, error) {
		incusArguments := []string{
			"exec", backend.Instance, "--project", backend.Project, "--",
		}
		return backend.incus(ctx, append(incusArguments, arguments...)...)
	})
}

func (backend *Backend) publishRoute(ctx context.Context, state backendState) error {
	identity, err := backend.observeRoute(ctx)
	if err != nil {
		return err
	}
	// Clients in unprivileged yards need public traversal even under umask 077.
	if err := safefs.EnsureDir(state.clientDirectory, safefs.DirOptions{Mode: 0o755, ParentMode: 0o755, Existing: safefs.Repair}); err != nil {
		return err
	}

	generation, err := os.MkdirTemp(state.clientDirectory, ".route-")
	if err != nil {
		return err
	}
	if err := safefs.EnsureDir(generation, safefs.DirOptions{Mode: 0o755}); err != nil {
		_ = os.RemoveAll(generation)
		return err
	}
	keepGeneration := false
	defer func() {
		if !keepGeneration {
			_ = os.RemoveAll(generation)
		}
	}()
	route, knownHosts := RoutePayload(identity)
	if err := writeAtomic(filepath.Join(generation, "route.tsv"), []byte(route), 0o644); err != nil {
		return err
	}
	if err := writeAtomic(
		filepath.Join(generation, "known_hosts"), []byte(knownHosts), 0o644,
	); err != nil {
		return err
	}
	link := filepath.Join(state.clientDirectory, ".current-new")
	_ = os.Remove(link)
	if err := os.Symlink(filepath.Base(generation), link); err != nil {
		return err
	}
	if err := os.Rename(link, filepath.Join(state.clientDirectory, "current")); err != nil {
		_ = os.Remove(link)
		return err
	}
	keepGeneration = true
	return removeInactiveRouteGenerations(state.clientDirectory, filepath.Base(generation))
}

func (backend *Backend) removeRoute(state backendState) error {
	current := filepath.Join(state.clientDirectory, "current")
	if err := os.Remove(current); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func removeInactiveRouteGenerations(root, active string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == active || !strings.HasPrefix(name, ".route-") {
			continue
		}
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("unsafe inactive test-vms route generation %q", path)
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

func (backend *Backend) outerState(ctx context.Context) (string, error) {
	state, err := instanceColumn(ctx, backend.incus, backend.Project, backend.Instance, "s")
	return strings.TrimSpace(state), err
}

func (backend *Backend) incus(ctx context.Context, arguments ...string) (string, error) {
	stdout, _, err := backend.Runner.Run(ctx, "incus", arguments, backend.incusEnvironment(), nil)
	return string(stdout), err
}

func (backend *Backend) incusEnvironment() []string {
	environment := make([]string, 0, len(backend.Environment))
	for name, value := range backend.Environment {
		environment = append(environment, name+"="+value)
	}
	return environment
}
