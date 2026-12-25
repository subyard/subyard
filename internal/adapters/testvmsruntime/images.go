package testvmsruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/config"
)

const baseMaxAge = 7 * 24 * time.Hour

var imageFingerprint = regexp.MustCompile(`^[a-f0-9]{64}$`)

const baseValidationRevision = "cidata-seed-clean-v2"

const upstreamRefreshDeferredPrefix = "upstream_refresh_deferred_"

const (
	baseCleanupFailed          = "base_cleanup_failed"
	upstreamLookupFailed       = "upstream_lookup_failed"
	baseCleanupAndLookupFailed = baseCleanupFailed + ", " + upstreamLookupFailed
)

var errBaseMismatch = errors.New("image ownership or immutable recipe mismatch")
var errPublishedBuilderCleanup = errors.New("clean up published base builder")

type BaseImage struct {
	Key          string    `json:"key"`
	Environment  string    `json:"environment"`
	Image        string    `json:"image,omitempty"`
	Recipe       string    `json:"recipe"`
	Upstream     string    `json:"upstream"`
	Architecture string    `json:"architecture"`
	Manifest     string    `json:"manifest"`
	Fingerprint  string    `json:"fingerprint"`
	CreatedAt    time.Time `json:"created_at"`
	LastUsedAt   time.Time `json:"last_used_at"`
	Size         uint64    `json:"compressed_bytes"`
	Unusable     bool      `json:"unusable,omitempty"`
}

type BaseBuild struct {
	Key          string            `json:"key"`
	Environment  string            `json:"environment"`
	Image        string            `json:"image,omitempty"`
	Project      string            `json:"project"`
	Memory       uint64            `json:"memory_bytes"`
	Disk         uint64            `json:"disk_peak_bytes"`
	Failure      *readinessFailure `json:"readiness_failure,omitempty"`
	IncidentID   string            `json:"incident_id,omitempty"`
	IncidentSlot LeaseSlot         `json:"incident_slot,omitempty"`
}

type ImageRegistry struct {
	SchemaVersion int                   `json:"schema_version"`
	Owner         string                `json:"owner"`
	Bases         []BaseImage           `json:"bases"`
	Build         *BaseBuild            `json:"build,omitempty"`
	BuildRetries  map[string]imageRetry `json:"build_retries,omitempty"`
	RetryAfter    time.Time             `json:"retry_after,omitempty"`
	LastError     string                `json:"last_error,omitempty"`
	RetryAttempt  uint64                `json:"retry_attempt,omitempty"`
}

type imageRetry struct {
	After   time.Time `json:"after"`
	Attempt uint64    `json:"attempt"`
}

func (registry *ImageRegistry) deferBuild(recipe string, now time.Time) {
	if registry.BuildRetries == nil {
		registry.BuildRetries = make(map[string]imageRetry)
	}
	attempt := registry.BuildRetries[recipe].Attempt + 1
	registry.BuildRetries[recipe] = imageRetry{After: now.Add(recoveryDelay(attempt)), Attempt: attempt}
}

func (registry ImageRegistry) latestRetryAfter() time.Time {
	after := registry.RetryAfter
	for _, retry := range registry.BuildRetries {
		if retry.After.After(after) {
			after = retry.After
		}
	}
	return after
}

func (registry ImageRegistry) builderCleanupFailed() bool {
	return registry.Build != nil && (registry.LastError == baseCleanupFailed || registry.LastError == baseCleanupAndLookupFailed)
}

type incusImage struct {
	Fingerprint  string            `json:"fingerprint"`
	Architecture string            `json:"architecture"`
	Type         string            `json:"type"`
	Size         uint64            `json:"size"`
	Public       bool              `json:"public"`
	Properties   map[string]string `json:"properties"`
	Aliases      []struct {
		Name string `json:"name"`
	} `json:"aliases"`
}

type incusOperation struct {
	ID          string `json:"id"`
	Class       string `json:"class"`
	Description string `json:"description"`
	StatusCode  int    `json:"status_code"`
	// Resources names the objects an operation acts on, as API paths by kind.
	Resources map[string][]string `json:"resources"`
}

func (rt *Runtime) imageRegistryPath() string {
	return filepath.Join(rt.Config.StateDir, "images.json")
}

func (rt *Runtime) imageRegistry() (ImageRegistry, error) {
	var registry ImageRegistry
	body, err := os.ReadFile(rt.imageRegistryPath())
	if os.IsNotExist(err) {
		owner, err := randomToken(16)
		return ImageRegistry{SchemaVersion: 1, Owner: owner}, err
	}
	if err != nil {
		return registry, err
	}
	if err := json.Unmarshal(body, &registry); err != nil {
		return registry, err
	}
	if registry.SchemaVersion != 1 || len(registry.Owner) != 32 {
		return registry, errors.New("invalid image ownership registry")
	}
	seen := map[string]bool{}
	for _, base := range registry.Bases {
		if !imageFingerprint.MatchString(base.Key) || !imageFingerprint.MatchString(base.Fingerprint) || seen[base.Key] {
			return registry, errors.New("invalid image registry entry")
		}
		seen[base.Key] = true
	}
	return registry, nil
}

// A single broker builder also serializes publish/prune. The nonblocking lock
// makes waiting for somebody else's build cancellable without killing its work.
func imageBuildLock(ctx context.Context, path string, operation func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			return err
		}
		if err := sleepContext(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	defer syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	return operation()
}

func imageKey(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

func imageArchitecture() string {
	if runtime.GOARCH == "amd64" {
		return "x86_64"
	}
	if runtime.GOARCH == "arm64" {
		return "aarch64"
	}
	return runtime.GOARCH
}

func (rt *Runtime) recipeDigest(name string) (string, error) {
	if rt.Config.RecipeRoot == "" {
		return "", errors.New("prepared environment recipes are not installed")
	}
	root := rt.Config.RecipeRoot
	// This manifest is installed from an explicit public-file allowlist. No
	// checkout or operator config is ever copied into a builder.
	body, err := os.ReadFile(filepath.Join(root, "manifest.sha256"))
	if err != nil {
		return "", err
	}
	return imageKey(name, rt.Config.Image, string(body), guestDependencyRevision, baseValidationRevision), nil
}

func (rt *Runtime) prepareEnvironment(ctx context.Context, store LeaseStore, grant LeaseGrant, child *Runtime) (LeaseGrant, error) {
	if grant.Environment == nil {
		return grant, errors.New("named environment required")
	}
	if grant.Environment.Name == EnvironmentAndroid && runtime.GOARCH != "amd64" {
		return grant, errors.New("android-test requires x86_64")
	}
	cfg, err := rt.Config.withImage(grant.Environment.Image)
	if err != nil {
		return grant, err
	}
	selected := *rt
	selected.Config = cfg
	rt = &selected
	ctx, cancel := context.WithTimeout(ctx, ProvisioningTTL-provisioningSafetyMargin)
	defer cancel()
	err = imageBuildLock(ctx, rt.imageRegistryPath()+".lock", func() error {
		pinned, err := rt.pinnedRecipeRuntime()
		if err != nil {
			return err
		}
		rt = pinned
		registry, err := rt.imageRegistry()
		if err != nil {
			return err
		}
		if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
			return err
		}
		recipe, err := rt.recipeDigest(grant.Environment.Name)
		if err != nil {
			return err
		}
		now := rt.Now()
		cleanupScheduled := now.Before(registry.RetryAfter)
		retryScheduled := cleanupScheduled || now.Before(registry.BuildRetries[recipe].After)
		var refreshErr error
		switch {
		case cleanupScheduled && registry.Build != nil:
			refreshErr = errors.New("builder cleanup retry is scheduled")
		case retryScheduled:
			refreshErr = errors.New("base build retry is scheduled; retry after backoff")
		case registry.Build != nil:
			if err := rt.cleanupImageBuild(ctx, store, &registry); err != nil {
				if registry.Build == nil {
					return err
				}
				// Pending staging blocks a rebuild, but its capacity can still be
				// accounted for alongside a verified cached base.
				refreshErr = rt.deferBuilderCleanup(&registry, err)
				retryScheduled = true
			}
		}
		if err := rt.pruneImages(ctx, store, &registry, false); err != nil {
			return err
		}
		if err := rt.checkCacheBudget(ctx); err != nil {
			return err
		}
		if !retryScheduled {
			if err := rt.reserveEnvironment(ctx, store, grant, nil); err != nil {
				return err
			}
		}
		upstream, _, upstreamErr := rt.upstreamImage(ctx, environmentImageType(grant.Environment.Name))
		if upstreamErr != nil {
			if registry.builderCleanupFailed() {
				registry.LastError = baseCleanupAndLookupFailed
			} else {
				registry.LastError = upstreamLookupFailed
			}
			if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
				return errors.Join(refreshErr, upstreamErr, err)
			}
		} else {
			switch registry.LastError {
			case baseCleanupAndLookupFailed:
				registry.LastError = baseCleanupFailed
			case upstreamLookupFailed:
				registry.LastError = ""
			}
		}
		var base *BaseImage
		var staleBases []*BaseImage
		now = rt.Now()
		// pruneImages orders the registry from newest to oldest.
		for i := range registry.Bases {
			candidate := &registry.Bases[i]
			age := now.Sub(candidate.CreatedAt)
			if !candidate.matches(*grant.Environment, recipe) || age < 0 || age >= baseMaxAge {
				continue
			}
			if upstreamErr == nil && candidate.Upstream != upstream.Fingerprint {
				staleBases = append(staleBases, candidate)
			} else if base == nil {
				base = candidate
			}
		}
		if base != nil {
			usable, err := rt.cachedBaseUsable(ctx, registry.Owner, *base)
			if err != nil {
				return err
			}
			if !usable {
				base.Unusable = true
				if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
					return err
				}
				base = nil
			}
		}
		if base == nil {
			if upstreamErr != nil {
				if registry.builderCleanupFailed() {
					return errors.Join(refreshErr, upstreamErr)
				}
				return upstreamErr
			}
			var built BaseImage
			if !retryScheduled {
				built, refreshErr = rt.buildBase(ctx, store, grant, &registry, recipe)
			}
			if refreshErr != nil {
				reason := "build_failed"
				publishedCleanupFailed := errors.Is(refreshErr, errPublishedBuilderCleanup)
				if !retryScheduled && !publishedCleanupFailed {
					registry.LastError = "base_build_failed"
					var capacity *CapacityError
					if errors.As(refreshErr, &capacity) {
						reason = capacity.Resource
						registry.LastError = "capacity_" + reason
					} else {
						registry.deferBuild(recipe, rt.Now())
					}
				}
				var verifyErr error
				base, verifyErr = rt.usableStaleBase(ctx, registry.Owner, staleBases)
				if verifyErr != nil {
					if !registry.builderCleanupFailed() {
						registry.LastError = "cached_base_check_failed"
					}
					return errors.Join(fmt.Errorf("verify stale base: %w", verifyErr), writeJSONAtomic(rt.imageRegistryPath(), registry))
				}
				if base == nil {
					return errors.Join(refreshErr, writeJSONAtomic(rt.imageRegistryPath(), registry))
				}
				// Account for pending builder work alongside the lease. Publication
				// requires rechecking measured capacity even for a container.
				if build := registry.Build; !retryScheduled && build != nil && (publishedCleanupFailed || build.Memory != 0 || build.Disk != 0) {
					if err := rt.reserveEnvironment(ctx, store, grant, build); err != nil {
						// Physical build work already happened. Keep the builder
						// failure for quarantine and report capacity as diagnostic text.
						return errors.Join(refreshErr, fmt.Errorf("reserve working environment after failed build: %v", err),
							writeJSONAtomic(rt.imageRegistryPath(), registry))
					}
				}
				if !registry.builderCleanupFailed() {
					registry.LastError = upstreamRefreshDeferredPrefix + reason
				}
			} else {
				registry.LastError = ""
				delete(registry.BuildRetries, recipe)
				registry.Bases = append(registry.Bases, built)
				base = &registry.Bases[len(registry.Bases)-1]
			}
		}
		if retryScheduled {
			if err := rt.reserveEnvironment(ctx, store, grant, registry.Build); err != nil {
				return err
			}
		}
		base.LastUsedAt = rt.Now()
		if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
			return err
		}
		// Persist the pin before exposing the image to instance creation.
		grant.BaseFingerprint = base.Fingerprint
		if err := store.pinBase(grant); err != nil {
			return err
		}
		child.Config.Image = base.Fingerprint
		return nil
	})
	return grant, err
}

func (rt *Runtime) listImages(ctx context.Context, arguments ...string) ([]incusImage, error) {
	args := append([]string{"image", "list"}, arguments...)
	args = append(args, "--format", "json")
	body, err := rt.incus(ctx, args...)
	if err != nil {
		return nil, err
	}
	var images []incusImage
	if err := json.Unmarshal([]byte(body), &images); err != nil {
		return nil, err
	}
	if images == nil {
		return nil, errors.New("invalid image inventory")
	}
	return images, nil
}

func (rt *Runtime) upstreamImage(ctx context.Context, kind string) (incusImage, string, error) {
	remote, selector, hasRemote := strings.Cut(rt.Config.Image, ":")
	if !hasRemote {
		selector = remote
		remote = "local"
	}
	images, err := rt.listImages(ctx, remote+":", selector, "type="+kind)
	if err != nil {
		return incusImage{}, "", err
	}
	var selected *incusImage
	for i := range images {
		candidate := &images[i]
		match := candidate.Fingerprint == selector
		for _, alias := range candidate.Aliases {
			match = match || alias.Name == selector
		}
		if !match || candidate.Type != kind || candidate.Architecture != imageArchitecture() {
			continue
		}
		if selected != nil {
			return incusImage{}, "", errors.New("ambiguous upstream image")
		}
		selected = candidate
	}
	if selected == nil || !imageFingerprint.MatchString(selected.Fingerprint) {
		return incusImage{}, "", errors.New("upstream image fingerprint unavailable")
	}
	return *selected, remote + ":" + selected.Fingerprint, nil
}

func (rt *Runtime) verifyBase(ctx context.Context, owner string, base BaseImage) error {
	body, err := rt.incus(ctx, "query", "/1.0/images/"+base.Fingerprint+"?project=default")
	if err != nil {
		return err
	}
	var image incusImage
	if err := json.Unmarshal([]byte(body), &image); err != nil {
		return err
	}
	if image.Fingerprint != base.Fingerprint || image.Type != environmentImageType(base.Environment) || image.Public ||
		image.Architecture != base.Architecture || image.Properties["user.subyard.base_owner"] != owner ||
		image.Properties["user.subyard.base_key"] != base.Key || image.Properties["user.subyard.base_recipe"] != base.Recipe {
		return errBaseMismatch
	}
	return nil
}

func (rt *Runtime) cachedBaseUsable(ctx context.Context, owner string, base BaseImage) (bool, error) {
	images, err := rt.listImages(ctx, "local:", base.Fingerprint, "--project", "default")
	if err != nil {
		return false, err
	}
	if len(images) == 0 {
		return false, nil
	}
	if len(images) != 1 || images[0].Fingerprint != base.Fingerprint {
		return false, errors.New("ambiguous cached image inventory")
	}
	err = rt.verifyBase(ctx, owner, base)
	if errors.Is(err, errBaseMismatch) {
		return false, nil
	}
	return err == nil, err
}

func (rt *Runtime) usableStaleBase(ctx context.Context, owner string, candidates []*BaseImage) (*BaseImage, error) {
	for _, candidate := range candidates {
		// Upstream lookup and admission may have taken the base past its cutoff.
		if age := rt.Now().Sub(candidate.CreatedAt); candidate.Unusable || age < 0 || age >= baseMaxAge {
			continue
		}
		usable, err := rt.cachedBaseUsable(ctx, owner, *candidate)
		if err != nil {
			return nil, err
		}
		if usable {
			return candidate, nil
		}
		candidate.Unusable = true
	}
	return nil, nil
}

// buildBase builds a base image. A builder VM that does not power off is a QEMU or guest
// fault, not a fault of the build: once its incident is durable, the builder is discarded
// and the base is built once more. The event keeps the first failure visible. A builder QEMU
// that may still run holds its VM, so nothing is discarded or rebuilt then.
func (rt *Runtime) buildBase(ctx context.Context, store LeaseStore, grant LeaseGrant, registry *ImageRegistry, recipe string) (BaseImage, error) {
	result, err := rt.buildBaseOnce(ctx, store, grant, registry, recipe)
	var failure *readinessFailure
	if !errors.As(err, &failure) || failure.Phase != builderPowerOffPhase || ctx.Err() != nil ||
		errors.Is(err, errBuilderQEMURemains) || registry.Build == nil || registry.Build.IncidentID == "" {
		return result, err
	}
	slot := registry.Build.IncidentSlot
	if _, recordErr := rt.eventRecorder().Record(BrokerEvent{Kind: "base_builder.rebuild", SlotID: slot.SlotID,
		ResourceGeneration: slot.ResourceGeneration, LeaseEpoch: slot.LeaseEpoch, Operation: "stop", Outcome: "timeout",
		IncidentID: registry.Build.IncidentID, Error: failure.Error()}); recordErr != nil {
		return result, errors.Join(err, fmt.Errorf("persist builder rebuild event: %w", recordErr))
	}
	fmt.Fprintf(rt.Stdout, "  [warn] %s; incident %s; discarding the builder and building once more\n", failure, registry.Build.IncidentID)
	if cleanupErr := rt.cleanupImageBuild(ctx, store, registry); cleanupErr != nil {
		return result, errors.Join(err, cleanupErr)
	}
	return rt.buildBaseOnce(ctx, store, grant, registry, recipe)
}

func (rt *Runtime) buildBaseOnce(ctx context.Context, store LeaseStore, grant LeaseGrant, registry *ImageRegistry, recipe string) (result BaseImage, buildErr error) {
	upstream, source, err := rt.upstreamImage(ctx, environmentImageType(grant.Environment.Name))
	if err != nil {
		return result, err
	}
	buildKey := imageKey(recipe, upstream.Fingerprint, rt.Now().UTC().Format(time.RFC3339Nano))
	spec, err := rt.Config.EnvironmentSpec(grant.Environment.Name)
	if err != nil {
		return result, err
	}
	spec.Image = grant.Environment.Image
	spec.Count = 1 // Builder is private, never an allocation or grant.
	cfg := rt.Config.withEnvironment(spec)
	cfg.Project = rt.Config.Project + "-builder"
	cfg.Prefix = "e2e-base"
	cfg.Network = "incusbr0"
	cfg.StateDir = filepath.Join(rt.Config.StateDir, "builder")
	cfg.Image = source
	cfg.AgentPublicKey = ""
	builder := &Runtime{Config: cfg, Runner: rt.Runner, Stdout: rt.Stdout, Stderr: rt.Stderr, Now: rt.Now, Sleep: rt.Sleep, qemuRoot: rt.qemuRoot}
	buildRAM, buildDisk := environmentCommitment(spec, budgetBytes(rt.Config.VMOverhead, config.DefaultTestVMOverhead))
	// Keep room for builder root plus publication/unpacked image cache.
	buildDisk *= 3
	if err := rt.admitBuild(ctx, store, grant, buildRAM, buildDisk, registry); err != nil {
		return result, err
	}
	vm := cfg.vm(1)
	slot := LeaseSlot{SlotID: grant.SlotID, ResourceGeneration: grant.ResourceGeneration, LeaseEpoch: grant.LeaseEpoch}
	if slot.SlotID == "" {
		slot.SlotID = "slot-000"
	} // Private builder; never an allocation.
	// Conservatively require evidence before cleanup until validation is durable.
	// A failure-state write can fail too; the earlier staging record must protect
	// an interrupted builder even when no observed readiness outcome survives.
	registry.Build = &BaseBuild{Key: buildKey, Environment: spec.Name, Image: spec.Image, Project: cfg.Project, Memory: buildRAM, Disk: buildDisk, IncidentSlot: slot,
		Failure: &readinessFailure{Label: "base builder validation incomplete", Project: cfg.Project, VM: vm, Phase: "builder-preparation", Budget: cfg.BootTimeout, StartedAt: rt.Now(), LastProbe: "error_kind=not_observed"}}
	if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
		return result, err
	}
	// Replace pending metadata with the observed failure when possible. If this
	// write fails, the earlier staging record still protects cleanup after restart.
	defer func() {
		if buildErr == nil || registry.Build == nil || registry.Build.Failure == nil {
			return
		}
		var failure *readinessFailure
		if !errors.As(buildErr, &failure) {
			failure = registry.Build.Failure
			failure.ObservedAt = rt.Now()
			failure.LastProbe = readinessProbeMetadata(buildErr)
			var install *guestToolchainError
			if errors.As(buildErr, &install) {
				failure.Phase = "guest-toolchain"
			}
			// Quarantine must link the private builder's durable incident too.
			buildErr = errors.Join(buildErr, failure)
		}
		failure.Project = cfg.Project
		registry.Build.Failure = failure
		if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
			buildErr = errors.Join(buildErr, fmt.Errorf("persist pending builder evidence: %w", err))
			return
		}
		if err := rt.captureBuilderFailure(ctx, registry, buildErr); err != nil {
			buildErr = errors.Join(buildErr, err)
		}
	}()
	if err := builder.ensureBuilderProject(ctx, registry.Owner); err != nil {
		return result, err
	}
	if err := builder.ensureProject(ctx); err != nil {
		return result, err
	}
	if builder.vmExists(ctx, vm) {
		return result, errors.New("builder instance exists without current staging verification")
	}
	const cloud = `#cloud-config
bootcmd:
  - |
    systemctl mask --now apt-daily.timer apt-daily-upgrade.timer || echo "Could not mask builder apt timers" >&2
    if [ "$(systemctl show -p LoadState --value unattended-upgrades.service)" = loaded ]; then
      systemctl mask --now unattended-upgrades.service || echo "Could not mask builder unattended-upgrades service" >&2
    fi
    # Kernel warnings and errors reach the serial console, which the broker reads during the build.
    # The published base keeps the setting.
    if printf '%s\n' 'kernel.printk = 5 4 1 5' > /etc/sysctl.d/90-subyard-serial-console.conf; then
      sysctl -q -p /etc/sysctl.d/90-subyard-serial-console.conf || echo "Could not raise builder console log level" >&2
    else
      echo "Could not persist builder console log level" >&2
    fi
    if [ ! -d /var/log/journal ]; then
      if mkdir -p /var/log/journal; then
        systemd-tmpfiles --create --prefix /var/log/journal || echo "Could not set builder journal permissions" >&2
        timeout 5 journalctl --flush || echo "Could not flush builder journal" >&2
      else
        echo "Could not create persistent builder journal directory" >&2
      fi
    fi
users:
  - name: dev
    groups: [sudo]
    shell: /bin/bash
    sudo: ALL=(ALL) NOPASSWD:ALL
    lock_passwd: true
ssh_pwauth: false
`
	args := []string{"init", source, vm, "--project", cfg.Project,
		"-c", "user.subyard.managed=" + managedMarker, "-c", "user.subyard.base_owner=" + registry.Owner,
		"-c", "user.subyard.base_key=" + buildKey, "-c", "cloud-init.user-data=" + cloud}
	if !cfg.systemContainer() {
		args = append(args, "--vm")
	}
	for _, setting := range cfg.instanceSettings() {
		args = append(args, "-c", setting)
	}
	if _, err := builder.incus(ctx, args...); err != nil {
		if !builderSourceCacheMiss(ctx, source, err) {
			return result, err
		}
		var candidates []*BaseImage
		for i := range registry.Bases {
			if base := &registry.Bases[i]; base.matches(spec, recipe) {
				candidates = append(candidates, base)
			}
		}
		base, verifyErr := rt.usableStaleBase(ctx, registry.Owner, candidates)
		if base != nil || verifyErr != nil {
			return result, errors.Join(err, verifyErr)
		}
		// A cold build can use the daemon's current selector while its index
		// catches up. Record what Incus actually used for future freshness checks.
		args[1] = rt.Config.Image
		if _, selectorErr := builder.incus(ctx, args...); selectorErr != nil {
			return result, err
		}
		fingerprint, err := builder.incus(ctx, "config", "get", vm, "volatile.base_image", "--project", cfg.Project)
		if err != nil {
			if native := builderCommandError(err); native != nil {
				native.Message = redactBrokerText(native.Message, 8192)
				return result, native
			}
			return result, fmt.Errorf("read builder source fingerprint: %s", redactBrokerText(err.Error(), 8192))
		}
		upstream.Fingerprint = strings.TrimSpace(fingerprint)
		if !imageFingerprint.MatchString(upstream.Fingerprint) {
			return result, errors.New("builder source fingerprint unavailable")
		}
	}
	// Read before the first start: Incus answers for a started VM only through its QEMU.
	var uuid string
	if !cfg.systemContainer() {
		if uuid, err = builder.instanceUUID(ctx, vm); err != nil {
			fmt.Fprintf(rt.Stderr, "  [warn] builder UUID unavailable; a hung QEMU cannot be ended: %s\n", readinessProbeMetadata(err))
		}
	}
	// Runs before the evidence defer above, so the builder and slot incidents store the records;
	// the error text, and so the broker event and quarantine reason, only point at them.
	events := builder.watchVMEvents(ctx, vm)
	defer func() { buildErr = events.attach(buildErr) }()
	if !cfg.systemContainer() {
		if err := builder.prepareBuilderCloudInit(ctx, registry); err != nil {
			return result, err
		}
	}
	recordRecovery := func(kind, operation, detail string) error {
		slot := registry.Build.IncidentSlot
		_, err := rt.eventRecorder().Record(BrokerEvent{Kind: kind, SlotID: slot.SlotID,
			ResourceGeneration: slot.ResourceGeneration, LeaseEpoch: slot.LeaseEpoch, Operation: operation,
			Error: detail})
		return err
	}
	guard := &guestResetGuard{runtime: builder, vm: vm, events: events,
		record: func(evidence *guestResetEvidence) error {
			return recordRecovery("base_builder.guest_reset", "restart", evidence.summary())
		},
		recordReconnect: func(evidence error) error {
			return recordRecovery("base_builder.agent_reconnect", "", evidence.Error())
		},
	}
	if !cfg.systemContainer() {
		// Keep the console of the whole build: a guest reset loses the ring buffer and Incus's copy.
		guard.console = builder.watchConsole(ctx, vm, builderConsolePoll)
	}
	defer func() { guard.console.end() }()
	if err := builder.startVM(ctx, vm); err != nil {
		return result, err
	}
	if err := builder.waitAgent(ctx, vm, nil, true); err != nil {
		return result, err
	}
	// The toolchain install lock also makes a same-boot VM rerun safe.
	trackToolchainBoot := !cfg.systemContainer()
	if err := guard.run(ctx, "guest toolchain installation", trackToolchainBoot, func() error {
		return builder.ensureGuestTools(ctx, vm, trackToolchainBoot)
	}); err != nil {
		return result, err
	}
	archive := filepath.Join(rt.Config.RecipeRoot, "recipe.tar.gz")
	if err := guard.run(ctx, "base recipe staging", false, func() error {
		if err := streamGuestFile(ctx, builder.Runner, cfg.Incus, cfg.Project, vm,
			nil, archive, "/tmp/subyard-base-recipe.tar.gz", "", "", "no"); err != nil {
			return err
		}
		_, err := builder.guest(ctx, vm, nil, "sh", "-eu", "-c", `install -d -m 0700 /opt/subyard-base-recipe
tar -xzf /tmp/subyard-base-recipe.tar.gz -C /opt/subyard-base-recipe
rm -f /tmp/subyard-base-recipe.tar.gz
cd /opt/subyard-base-recipe
sha256sum -c manifest.sha256 >/dev/null`)
		return err
	}); err != nil {
		return result, err
	}
	if err := guard.run(ctx, "base recipe", false, func() error {
		_, err := builder.guest(ctx, vm, []string{"SUBYARD_BASE_ENVIRONMENT=" + spec.Name},
			"timeout", "--kill-after=10", "1800", "bash", "/opt/subyard-base-recipe/scripts/e2e-lab/base.sh")
		return err
	}); err != nil {
		return result, err
	}
	guard.console.end()
	powerOff := func() error {
		// Incus blocks every read of a VM whose QEMU hangs, so only the process tells hung from slow.
		// Its handle is taken before the stop, which removes qemu.pid.
		qemu, qemuErr := builder.ownedQEMU(vm, uuid)
		if qemuErr == nil {
			defer qemu.Release()
		}
		gone := func() bool { return cfg.systemContainer() || qemuErr == nil && builder.qemuGone(qemu) }
		started := rt.Now()
		// The margin over Incus's own timeout is for the state and log reads that follow it.
		const limit = builderPowerOffTimeout + 30*time.Second
		stopCtx, cancelStop := context.WithTimeout(ctx, limit)
		err := builder.stopRunningVM(stopCtx, vm, builderPowerOffTimeout)
		cancelStop()
		cut := rt.Now().Sub(started) >= limit && ctx.Err() == nil
		var timeout *stopTimeoutError
		timedOut := errors.As(err, &timeout)
		if err != nil && cut && gone() {
			// The bound above may only have cut a slow answer about a builder that did stop.
			state, stateErr := instanceColumn(ctx, builder.incus, cfg.Project, vm, "s")
			err = errors.Join(err, stateErr)
			if stateErr == nil && strings.TrimSpace(state) == "STOPPED" {
				err = nil
			}
		}
		if err == nil {
			// The duration shows the distance from the budget.
			fmt.Fprintf(rt.Stdout, "  [ ok ] stopped %s after %s\n", vm, rt.Now().Sub(started).Round(time.Second))
			return nil
		}
		if !timedOut && !cut {
			return err
		}
		failure := &readinessFailure{Label: "base builder power-off", Project: cfg.Project, VM: vm, Phase: builderPowerOffPhase,
			Budget: builderPowerOffTimeout, StartedAt: started, ObservedAt: rt.Now(), LastProbe: readinessProbeMetadata(err), Expired: true}
		registry.Build.Failure = failure
		if !cfg.systemContainer() {
			failure.bootDiagnostics = map[string]string{"boot_qemu_process": builder.qemuProcessSnapshot(ctx, vm, uuid)}
			if qemuErr == nil {
				qemuErr = builder.endQEMU(ctx, qemu)
			}
			if qemuErr != nil {
				err = errors.Join(err, fmt.Errorf("%w: %w", errBuilderQEMURemains, qemuErr))
			}
		}
		return errors.Join(err, failure)
	}
	// Validate a fresh boot of the upgraded OS before publishing it. A failure
	// leaves the previous selection and existing allocation pins untouched.
	registry.Build.Failure.Phase = "post-upgrade-boot"
	registry.Build.Failure.StartedAt = rt.Now()
	if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
		return result, err
	}
	if err := powerOff(); err != nil {
		return result, err
	}
	if err := builder.startVM(ctx, vm); err != nil {
		return result, err
	}
	if err := builder.waitAgent(ctx, vm, nil, false); err != nil {
		return result, err
	}
	validationStarted := builder.Now()
	validationCtx, cancelValidation := context.WithTimeout(ctx, cfg.BootTimeout)
	validationErr := builder.checkGuestTools(validationCtx, vm)
	if validationErr == nil {
		check := `incus --version >/dev/null; test -d "/lib/modules/$(uname -r)"`
		if cfg.systemContainer() {
			check = `incus --version >/dev/null; test -x /usr/bin/getfacl; test -x /usr/bin/setfacl; cd /var/lib/subyard/product-image; sha256sum -c SHA256SUMS`
		}
		check += `
test "$(systemctl is-enabled apt-daily.timer apt-daily-upgrade.timer | tr '\n' ' ')" = 'masked masked '`
		_, validationErr = builder.guest(validationCtx, vm, nil, "sh", "-eu", "-c", check)
	}
	if validationErr == nil {
		validationErr = validationCtx.Err()
	}
	expired := validationCtx.Err() != nil
	cancelValidation()
	if ctx.Err() != nil {
		return result, context.Cause(ctx)
	}
	if validationErr != nil {
		return result, &readinessFailure{Label: "post-upgrade base tool validation", VM: vm, Phase: "base-tools", Budget: cfg.BootTimeout, StartedAt: validationStarted, ObservedAt: builder.Now(), LastProbe: readinessProbeMetadata(validationErr), Expired: expired}
	}
	manifest, err := builder.guest(ctx, vm, nil, "cat", "/var/lib/subyard/base-manifest.sha256")
	if err != nil || !imageFingerprint.MatchString(strings.TrimSpace(manifest)) {
		return result, errors.New("verified base dependency manifest missing")
	}
	pendingCapture := registry.Build.Failure
	registry.Build.Failure = nil
	if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
		registry.Build.Failure = pendingCapture
		return result, err
	}
	result = BaseImage{Environment: spec.Name, Image: spec.Image, Recipe: recipe, Upstream: upstream.Fingerprint, Architecture: upstream.Architecture,
		Manifest: strings.TrimSpace(manifest), CreatedAt: rt.Now(), LastUsedAt: rt.Now()}
	result.Key = imageKey(buildKey, result.Manifest)
	// The builder never had lease keys or a checkout. Remove generated machine
	// identities only after every dependency check, immediately before shutdown.
	const sanitize = `set -eu
# The validation boot can recreate Incus database/certificate identity.
systemctl stop incus.service incus.socket
if [ -d /var/lib/incus ]; then
  [ -z "$(find /var/lib/incus/containers /var/lib/incus/virtual-machines -mindepth 1 -maxdepth 1 -print -quit 2>/dev/null || true)" ] || exit 1
  find /var/lib/incus -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
fi
cloud-init clean --logs --machine-id --seed
rm -f /etc/ssh/ssh_host_* /var/lib/dbus/machine-id
find /root /home/dev -maxdepth 2 -type d -name .ssh -exec rm -rf -- {} +
rm -rf /opt/subyard-base-recipe
truncate -s 0 /etc/machine-id
sync`
	if _, err := builder.guest(ctx, vm, nil, "sh", "-c", sanitize); err != nil {
		return result, err
	}
	if err := powerOff(); err != nil {
		return result, err
	}
	if _, err := builder.incus(ctx, "publish", vm, "--project", cfg.Project,
		"user.subyard.base_owner="+registry.Owner, "user.subyard.base_key="+result.Key,
		"user.subyard.base_recipe="+recipe, "user.subyard.build_key="+buildKey,
		"user.subyard.base_validation="+baseValidationRevision); err != nil {
		return result, err
	}
	images, err := rt.listImages(ctx, "local:", "user.subyard.base_key="+result.Key, "--project", "default")
	if err != nil {
		return result, err
	}
	if len(images) != 1 {
		return result, errors.New("published image could not be uniquely verified")
	}
	result.Fingerprint, result.Size = images[0].Fingerprint, images[0].Size
	if err := rt.verifyBase(ctx, registry.Owner, result); err != nil {
		return result, err
	}
	// Physical work has happened; report an ordinary preparation failure so
	// the current allocation is quarantined, never a pre-mutation capacity abort.
	if err := rt.checkCacheBudget(ctx); err != nil {
		return result, errors.New("published image cache exceeds budget or cannot be measured")
	}
	// Commit before removing staging: a crash can recover either side safely.
	registry.Bases = append(registry.Bases, result)
	if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
		return result, err
	}
	if err := rt.cleanupImageBuild(ctx, store, registry); err != nil {
		if registry.Build != nil {
			delete(registry.BuildRetries, recipe)
			return result, rt.deferBuilderCleanup(registry, fmt.Errorf("%w: %w", errPublishedBuilderCleanup, err))
		}
		return result, err
	}
	registry.Bases = registry.Bases[:len(registry.Bases)-1] // Caller publishes current selection.
	return result, nil
}

func (rt *Runtime) admitBuild(ctx context.Context, store LeaseStore, pending LeaseGrant, ram, disk uint64, registry *ImageRegistry) error {
	return store.withLock(true, func(pool *LeasePool) error {
		memory, err := rt.readMemoryCapacity()
		if err != nil {
			return &CapacityError{Resource: "memory", Reason: "builder memory telemetry unavailable"}
		}
		memoryScope := memory.scope
		storageBefore, err := rt.storageCapacity(ctx)
		if err != nil {
			return &CapacityError{Resource: "disk", Reason: "builder storage telemetry unavailable"}
		}
		memoryBefore := memory
		overhead := budgetBytes(rt.Config.VMOverhead, config.DefaultTestVMOverhead)
		if pending.SlotID != "" {
			slot, err := findSlot(pool, pending.SlotID)
			if err != nil {
				return err
			}
			if slot.State != SlotProvisioning || !slot.Reserved || slot.Environment == nil || slot.LeaseID != pending.LeaseID || slot.LeaseEpoch != pending.LeaseEpoch || slot.ResourceGeneration != pending.ResourceGeneration || slot.CapabilityHash != capabilityDigest(pending.Capability) {
				return ErrLeaseLost
			}
			futureRAM, futureDisk := environmentCommitment(*slot.Environment, overhead)
			// The builder and this allocation's working VMs are sequential under
			// the image lock. Reserve their larger peak, not both simultaneously.
			if futureRAM > ram {
				ram = futureRAM
			}
			if futureDisk > disk {
				disk = futureDisk
			}
		}
		requiredRAM := ram
		for _, slot := range pool.Slots {
			if slot.SlotID == pending.SlotID || slot.State == SlotAvailable || slot.State == SlotUnavailable {
				continue
			}
			if slot.Environment != nil && !slot.Reserved {
				continue
			}
			m, d, err := rt.outstandingCommitment(ctx, slot, overhead)
			if err != nil {
				return err
			}
			ram += m
			disk += d
		}

		if err := rt.checkCacheBudget(ctx); err != nil {
			return err
		}
		memory, err = rt.readMemoryCapacity()
		if err != nil || memory.scope != memoryScope {
			return &CapacityError{Resource: "memory", Reason: "builder memory telemetry unavailable"}
		}
		storage, err := rt.storageCapacity(ctx)
		if err != nil {
			return &CapacityError{Resource: "disk", Reason: "builder storage telemetry unavailable"}
		}
		if memoryBefore.Available < memory.Available {
			memory = memoryBefore
		}
		storage.Total = min(storageBefore.Total, storage.Total)
		storage.Used = max(storageBefore.Used, storage.Used)
		storage.BudgetUsed = max(storageBefore.BudgetUsed, storage.BudgetUsed)
		err = checkCapacity(memory, storage, ram, disk, budgetBytes(rt.Config.MemoryReserve, config.DefaultTestVMMemoryReserve),
			budgetBytes(rt.Config.DiskReserve, config.DefaultTestVMDiskReserve), budgetBytes(rt.Config.DiskBudget, config.DefaultTestVMDiskBudget))
		var capacity *CapacityError
		if errors.As(err, &capacity) && capacity.Resource == "memory" {
			evidence := memoryAdmission(memory, budgetBytes(rt.Config.MemoryReserve, config.DefaultTestVMMemoryReserve), ram-requiredRAM, 0, requiredRAM)
			if pending.Environment != nil {
				evidence.Environment, evidence.Count = pending.Environment.Name, pending.Environment.Count
				evidence.SlotState = SlotProvisioning
			}
			capacity.Admission = &evidence
		}
		return err
	})
}

func (rt *Runtime) cleanupImageBuild(ctx context.Context, store LeaseStore, registry *ImageRegistry) error {
	build := registry.Build
	if build == nil {
		return nil
	}
	builder, err := rt.builderRuntime(build)
	if err != nil {
		return err
	}
	cfg := builder.Config
	exists, err := builder.projectPresence(ctx)
	if err != nil {
		return err
	}
	instanceAbsent := !exists
	if exists {
		if err := builder.requireProjectMarker(ctx); err != nil {
			return err
		}
		owner, err := builder.incus(ctx, "project", "get", build.Project, "user.subyard.base_owner")
		if err != nil {
			return err
		}
		if strings.TrimSpace(owner) != registry.Owner {
			return errors.New("foreign builder project")
		}
		// Incus publish creates a server-side task that can outlive a killed
		// client. The task has no source resource until publication completes,
		// so only the dedicated, marker-owned builder project scopes it safely.
		operations, err := builder.builderOperations(ctx)
		if err != nil {
			return err
		}
		for _, operation := range operations {
			if operation.Class == "task" && operation.Description == "Downloading image" && operation.StatusCode < 200 {
				return errors.New("builder image publication still in progress")
			}
		}
		names, err := builder.projectInstances(ctx)
		if err != nil {
			return err
		}
		if err := verifyBuilderInstances(ctx, builder, registry, names); err != nil {
			return err
		}
		if len(names) == 0 {
			// A failed init client can leave a server-side creation task. Empty
			// inventory proves absence only after native operations have ended.
			for _, operation := range operations {
				if operation.StatusCode < 200 {
					return errors.New("builder operation still in progress")
				}
			}
			instanceAbsent = true
		}
		if build.Failure != nil && build.IncidentID == "" && !instanceAbsent {
			if len(names) != 1 {
				return errors.New("failed builder evidence target ambiguous")
			}
			if err := rt.saveBuilderIncident(ctx, ctx, builder, registry, false, false, nil); err != nil {
				return err
			}
		}
		for _, name := range names {
			_, stopErr := builder.incus(ctx, "stop", name, "--force", "--project", cfg.Project)
			state, stateErr := instanceColumn(ctx, builder.incus, cfg.Project, name, "s")
			if stateErr != nil {
				return errors.Join(stopErr, stateErr)
			}
			if strings.TrimSpace(state) != "STOPPED" {
				return errors.Join(stopErr, errors.New("builder did not stop"))
			}

			if _, err := builder.incus(ctx, "delete", name, "--project", cfg.Project); err != nil {
				return err
			}
		}
		remaining, err := builder.projectInstances(ctx)
		if err != nil {
			return err
		}
		if len(remaining) != 0 {
			return errors.New("builder instances remain after cleanup")
		}
	}
	if build.Failure != nil && build.IncidentID == "" {
		if !instanceAbsent {
			return errors.New("failed builder evidence unavailable before cleanup")
		}
		if err := rt.saveBuilderIncident(ctx, ctx, builder, registry, true, false, nil); err != nil {
			return err
		}
	}
	// A crash after publish but before the registry commit can leave a complete
	// image. Only images carrying this exact staging identity are ours to remove.
	published, err := rt.listImages(ctx, "local:", "user.subyard.build_key="+build.Key, "--project", "default")
	if err != nil {
		return err
	}
	pins, err := rt.imageReferences(ctx, store)
	if err != nil {
		return err
	}
	for _, image := range published {
		if image.Properties["user.subyard.build_key"] != build.Key || image.Properties["user.subyard.base_owner"] != registry.Owner || !imageFingerprint.MatchString(image.Fingerprint) {
			return errors.New("unrecognized image in builder staging")
		}
		committed := false
		for _, base := range registry.Bases {
			committed = committed || base.Fingerprint == image.Fingerprint
		}
		if committed {
			continue
		}
		if pins[image.Fingerprint] || len(image.Aliases) != 0 {
			return errors.New("uncommitted builder image has external references")
		}
		if err := rt.deleteImageAndVerify(ctx, image.Fingerprint); err != nil {
			return err
		}
	}
	if build.IncidentID != "" {
		if _, err := rt.eventRecorder().Record(BrokerEvent{Kind: "base_builder.cleaned", SlotID: build.IncidentSlot.SlotID, ResourceGeneration: build.IncidentSlot.ResourceGeneration, LeaseEpoch: build.IncidentSlot.LeaseEpoch, IncidentID: build.IncidentID}); err != nil {
			return fmt.Errorf("persist builder cleanup receipt: %w", err)
		}
	}
	registry.Build = nil
	registry.RetryAfter, registry.RetryAttempt = time.Time{}, 0
	switch registry.LastError {
	case baseCleanupFailed:
		registry.LastError = ""
	case baseCleanupAndLookupFailed:
		registry.LastError = upstreamLookupFailed
	}
	return writeJSONAtomic(rt.imageRegistryPath(), registry)
}

func (rt *Runtime) deferBuilderCleanup(registry *ImageRegistry, cause error) error {
	if registry.LastError != baseCleanupAndLookupFailed {
		registry.LastError = baseCleanupFailed
	}
	registry.RetryAttempt++
	registry.RetryAfter = rt.Now().Add(recoveryDelay(registry.RetryAttempt))
	return errors.Join(cause, writeJSONAtomic(rt.imageRegistryPath(), registry))
}

func (rt *Runtime) pruneImages(ctx context.Context, store LeaseStore, registry *ImageRegistry, _ bool) error {
	pool, err := store.Inspect()
	if err != nil {
		return err
	}
	pins := map[string]bool{}
	for _, slot := range pool.Slots {
		if slot.BaseFingerprint != "" {
			pins[slot.BaseFingerprint] = true
		}
	}
	latest := map[string]string{}
	sort.Slice(registry.Bases, func(i, j int) bool { return registry.Bases[i].CreatedAt.After(registry.Bases[j].CreatedAt) })
	for _, base := range registry.Bases {
		if !base.Unusable && latest[base.identity()] == "" {
			latest[base.identity()] = base.Key
		}
	}
	var references map[string]bool
	for i := len(registry.Bases) - 1; i >= 0; i-- {
		base := registry.Bases[i]
		// Keep the current image even after expiry. A failed refresh must not
		// remove it; eligibility for issuing an image is checked separately.
		if pins[base.Fingerprint] || latest[base.identity()] == base.Key {
			continue
		}
		images, err := rt.listImages(ctx, "local:", base.Fingerprint, "--project", "default")
		if err != nil {
			return err
		}
		if len(images) > 1 || (len(images) == 1 && images[0].Fingerprint != base.Fingerprint) {
			return errors.New("ambiguous image inventory")
		}
		if len(images) == 1 {
			if err := rt.verifyBase(ctx, registry.Owner, base); err != nil {
				if errors.Is(err, errBaseMismatch) {
					// Changed objects are no longer deletion candidates. Keep the
					// evidence without blocking another healthy generation.
					continue
				}
				return err
			}
			if len(images[0].Aliases) != 0 {
				continue
			}
			if references == nil {
				references, err = rt.imageReferences(ctx, store)
				if err != nil {
					return err
				}
			}
			if references[base.Fingerprint] {
				continue
			}
			if err := rt.deleteImageAndVerify(ctx, base.Fingerprint); err != nil {
				return err
			}
		}
		// Absence also reconciles a crash after deletion but before this write.
		registry.Bases = append(registry.Bases[:i], registry.Bases[i+1:]...)
		if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
			return err
		}
	}
	return nil
}

func (rt *Runtime) ensureBuilderProject(ctx context.Context, owner string) error {
	exists, err := rt.projectPresence(ctx)
	if err != nil {
		return err
	}
	if exists {
		if err := rt.requireProjectMarker(ctx); err != nil {
			return err
		}
		marker, err := rt.incus(ctx, "project", "get", rt.Config.Project, "user.subyard.base_owner")
		if err != nil {
			return err
		}
		if strings.TrimSpace(marker) != owner {
			return errors.New("foreign builder project")
		}
		names, err := rt.projectInstances(ctx)
		if err != nil {
			return err
		}
		if len(names) != 0 {
			return errors.New("builder staging must be cleaned before reuse")
		}
		return nil
	}
	// Ownership is present from the first durable physical object, so restart
	// cleanup never has to adopt an unmarked project after an interrupted build.
	_, err = rt.incus(ctx, "project", "create", rt.Config.Project,
		"-c", "features.images=false", "-c", "user.subyard.managed="+managedMarker,
		"-c", "user.subyard.base_owner="+owner, "-c", "restricted=true",
		"-c", "limits.cpu="+fmt.Sprint(rt.Config.CPU), "-c", "limits.memory="+rt.Config.Memory)
	return err
}

func (rt *Runtime) imageReferences(ctx context.Context, store LeaseStore) (map[string]bool, error) {
	pool, err := store.Inspect()
	if err != nil {
		return nil, err
	}
	references := map[string]bool{}
	for _, slot := range pool.Slots {
		if slot.BaseFingerprint != "" {
			references[slot.BaseFingerprint] = true
		}
	}
	body, err := rt.incus(ctx, "list", "--all-projects", "--format", "json")
	if err != nil {
		return nil, err
	}
	var instances []struct {
		Config         map[string]string `json:"config"`
		ExpandedConfig map[string]string `json:"expanded_config"`
	}
	if err := json.Unmarshal([]byte(body), &instances); err != nil {
		return nil, err
	}
	if instances == nil {
		return nil, errors.New("invalid instance reference inventory")
	}
	for _, instance := range instances {
		for _, cfg := range []map[string]string{instance.Config, instance.ExpandedConfig} {
			if fingerprint := cfg["volatile.base_image"]; fingerprint != "" {
				references[fingerprint] = true
			}
		}
	}
	return references, nil
}

func (rt *Runtime) deleteImageAndVerify(ctx context.Context, fingerprint string) error {
	if _, err := rt.incus(ctx, "image", "delete", fingerprint, "--project", "default"); err != nil {
		return err
	}
	remaining, err := rt.listImages(ctx, "local:", fingerprint, "--project", "default")
	if err != nil {
		return err
	}
	if len(remaining) != 0 {
		return errors.New("image remains after deletion")
	}
	return nil
}

// Resolve a versioned recipe symlink once per build request, under the image
// build lock. A concurrent setup may switch the public link but cannot change
// the recipe this request hashes, and pruneRecipes cannot remove it.
func (rt *Runtime) pinnedRecipeRuntime() (*Runtime, error) {
	if rt.Config.RecipeRoot == "" {
		return nil, errors.New("prepared environment recipes are not installed")
	}
	resolved, err := filepath.EvalSymlinks(rt.Config.RecipeRoot)
	if err != nil {
		return nil, err
	}
	pinned := *rt
	pinned.Config.RecipeRoot = resolved
	return &pinned, nil
}

// ReapImages never waits for an active builder. Lease expiry remains the first
// reaper duty; idle cache maintenance has its own short physical-operation bound.
func (rt *Runtime) ReapImages(ctx context.Context, store LeaseStore) error {
	rt.prepareDefaults()
	if _, err := os.Stat(rt.imageRegistryPath()); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	lock, err := os.OpenFile(rt.imageRegistryPath()+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return nil
		}
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	registry, err := rt.imageRegistry()
	if err != nil {
		return err
	}
	if registry.Build != nil {
		if rt.Now().Before(registry.RetryAfter) {
			return nil
		}
		if err := rt.cleanupImageBuild(ctx, store, &registry); err != nil {
			return rt.deferBuilderCleanup(&registry, err)
		}
	}
	return errors.Join(rt.pruneImages(ctx, store, &registry, false), rt.pruneRecipes())
}

// builderRuntime projects the persisted staging identity, never the slot's VMs.
func (rt *Runtime) builderRuntime(build *BaseBuild) (*Runtime, error) {
	if build.Project != rt.Config.Project+"-builder" || !imageFingerprint.MatchString(build.Key) {
		return nil, errors.New("unrecognized builder staging")
	}
	spec, err := rt.Config.EnvironmentSpec(build.Environment)
	if err != nil {
		return nil, err
	}
	spec.Count = 1
	cfg := rt.Config.withEnvironment(spec)
	cfg.Project, cfg.Prefix = build.Project, "e2e-base"
	return &Runtime{Config: cfg, Runner: rt.Runner, Stdout: rt.Stdout, Stderr: rt.Stderr, Now: rt.Now, Sleep: rt.Sleep, qemuRoot: rt.qemuRoot}, nil
}

func verifyBuilderInstances(ctx context.Context, builder *Runtime, registry *ImageRegistry, names []string) error {
	for _, name := range names {
		if name != builder.Config.vm(1) {
			return errors.New("foreign builder instance")
		}
		for property, want := range map[string]string{"user.subyard.managed": managedMarker, "user.subyard.base_owner": registry.Owner, "user.subyard.base_key": registry.Build.Key} {
			got, err := builder.incus(ctx, "config", "get", name, property, "--project", builder.Config.Project)
			if err != nil {
				return err
			}
			if strings.TrimSpace(got) != want {
				return errors.New("builder ownership mismatch")
			}
		}
	}
	return nil
}

func (rt *Runtime) builderOperations(ctx context.Context) ([]incusOperation, error) {
	body, err := rt.incus(ctx, "operation", "list", "--project", rt.Config.Project, "--format", "json")
	if err != nil {
		return nil, err
	}
	var operations []incusOperation
	if err := json.Unmarshal([]byte(body), &operations); err != nil || operations == nil {
		return nil, errors.New("builder operation inventory unavailable")
	}
	return operations, nil
}

func (rt *Runtime) captureBuilderFailure(ctx context.Context, registry *ImageRegistry, buildErr error) error {
	build := registry.Build
	if build == nil || build.Failure == nil || build.IncidentID != "" {
		return nil
	}
	builder, err := rt.builderRuntime(build)
	if err != nil {
		return err
	}
	captureCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	exists, err := builder.projectPresence(captureCtx)
	if err != nil {
		return err
	}
	if !exists {
		return rt.saveBuilderIncident(ctx, captureCtx, builder, registry, true, false, buildErr)
	}
	if err := builder.requireProjectMarker(captureCtx); err != nil {
		return err
	}
	owner, err := builder.incus(captureCtx, "project", "get", build.Project, "user.subyard.base_owner")
	if err != nil {
		return err
	}
	if strings.TrimSpace(owner) != registry.Owner {
		return errors.New("foreign builder project")
	}
	names, err := builder.projectInstances(captureCtx)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		operations, err := builder.builderOperations(captureCtx)
		if err != nil {
			return err
		}
		for _, operation := range operations {
			if operation.StatusCode < 200 {
				return errors.New("builder operation still in progress")
			}
		}
		// A native init can finish between the first inventory and the operation
		// read. Confirm absence again after observing that no task is pending.
		names, err = builder.projectInstances(captureCtx)
		if err != nil {
			return err
		}
		if len(names) == 0 {
			return rt.saveBuilderIncident(ctx, captureCtx, builder, registry, true, false, buildErr)
		}
	}
	if err := verifyBuilderInstances(captureCtx, builder, registry, names); err != nil {
		return err
	}
	return rt.saveBuilderIncident(ctx, captureCtx, builder, registry, false, true, buildErr)
}

// Save the private builder's evidence separately from any working allocation.
func (rt *Runtime) saveBuilderIncident(ctx, nativeCtx context.Context, builder *Runtime, registry *ImageRegistry, instanceAbsent, waitForAgent bool, buildErr error) error {
	build := registry.Build
	if build.Failure.Project != build.Project || build.Failure.VM != builder.Config.vm(1) || !brokerSlotID.MatchString(build.IncidentSlot.SlotID) {
		return errors.New("invalid failed builder evidence identity")
	}
	if build.Failure.LastProbe == "error_kind=not_observed" {
		build.Failure.ObservedAt = time.Now()
		if rt.Now != nil {
			build.Failure.ObservedAt = rt.Now()
		}
	}
	var events *vmEventsError
	errors.As(buildErr, &events)
	diagnostics := map[string]string{"builder_inventory": "verified_absent"}
	if !instanceAbsent {
		diagnostics = builder.recoveryDiagnostics(nativeCtx, build.Failure.VM)
		builder.captureBuilderGuestLogs(ctx, build.Failure.VM, waitForAgent && !build.Failure.stoppedDuringBoot() && build.Failure.Phase != builderPowerOffPhase, diagnostics)
	}
	var install *guestToolchainError
	if errors.As(buildErr, &install) {
		diagnostics["builder_toolchain_output"] = install.output
		if install.output == "" {
			diagnostics["builder_toolchain_output"] = "no output received before install failed"
		}
		if !instanceAbsent {
			evidence := builder.builderAPTNetworkEvidence(ctx, build.Failure.VM)
			diagnostics["builder_toolchain_output"] = redactBrokerLogTail(diagnostics["builder_toolchain_output"] + "\n\n" + evidence)
		}
	}
	// The builder incident is the only one a manual refresh writes; keep each guest reset's evidence.
	for name, value := range guestResetSections(buildErr) {
		diagnostics[name] = value
	}
	diagnostics["readiness"] = readinessEvidence(build.Failure)
	diagnostics["resource"] = incidentJSON(map[string]string{
		"resource_kind": "base_builder", "project": build.Project, "vm": build.Failure.VM, "build_key": build.Key,
	})
	cause := error(build.Failure)
	if native := builderCommandError(buildErr); native != nil {
		cause = errors.Join(cause, native)
	}
	if events != nil {
		cause = errors.Join(cause, events)
	}
	artifact, err := rt.eventRecorder().SaveIncident(build.IncidentSlot, cause, diagnostics)
	if err != nil {
		return fmt.Errorf("persist builder incident before cleanup: %w", err)
	}
	memory, disk := build.Memory, build.Disk
	if instanceAbsent {
		build.Memory, build.Disk = 0, 0
	}
	build.IncidentID = artifact.IncidentID
	if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
		// The immutable artifact remains; a retry may make another incident,
		// but must not treat this in-memory receipt as a durable cleanup permit.
		build.IncidentID = ""
		build.Memory, build.Disk = memory, disk
		return fmt.Errorf("persist builder incident receipt: %w", err)
	}
	build.Failure.builderIncidentID = artifact.IncidentID
	return nil
}

func builderCommandError(err error) *CommandError {
	var native *CommandError
	if !errors.As(err, &native) {
		return nil
	}
	return &CommandError{Name: "incus", Args: native.Args[:min(1, len(native.Args))],
		ExitCode: native.ExitCode, Duration: native.Duration, Message: native.Message}
}

func (rt *Runtime) builderAPTNetworkEvidence(ctx context.Context, vm string) string {
	// Cloud-init provides Python before the toolchain adds curl. Probe each
	// APT origin once and let the guest choose the address family.
	const script = `import concurrent.futures
import subprocess
import sys
from urllib.parse import urlsplit

def emit(line):
    sys.stdout.write(line + "\n")

def read_command(*command, deadline=2):
    try:
        return subprocess.check_output(command, timeout=deadline, text=True, errors="replace")
    except (OSError, subprocess.SubprocessError) as error:
        emit(f"{command[0]}: {type(error).__name__}")
        return ""

for family in ("-4", "-6"):
    routes = read_command("ip", family, "route", "show", "default", deadline=0.5)
    emit(f"Default routes (IPv{family[1:]}): {routes.strip()[:420] or '(none reported)'}")
for path in ("/etc/resolv.conf", "/run/systemd/resolve/resolv.conf"):
    try:
        with open(path, "rb") as resolver:
            lines = resolver.read(8192).decode(errors="replace").splitlines()
        settings = "\n".join(line for line in lines if line.startswith(("nameserver ", "options ")))
    except FileNotFoundError:
        if path != "/etc/resolv.conf":
            continue
        settings = "FileNotFoundError"
    except OSError as error:
        settings = type(error).__name__
    emit(f"DNS resolver ({path}):\n{settings[:256] or '(none reported)'}")

mirrors = {}
for line in read_command("apt-get", "--print-uris", "update").splitlines():
    if line.startswith("'"):
        try:
            uri = urlsplit(line.split("'", 2)[1])
            if uri.scheme in ("http", "https") and uri.hostname:
                port = uri.port or (443 if uri.scheme == "https" else 80)
                mirrors.setdefault((uri.scheme, uri.hostname, port), uri.path or "/")
        except ValueError:
            continue
emit(f"Configured APT mirrors: {len(mirrors)}")

# A subprocess deadline covers DNS, all candidate connections, and the HTTP
# response. Flush the addresses before the request so they survive a timeout.
probe_script = """
import contextlib
import http.client
import socket
import sys

scheme, host, port, path, mirror = sys.argv[1:]
try:
    try:
        peers = socket.getaddrinfo(host, port, type=socket.SOCK_STREAM)
        addresses = ", ".join(sorted({peer[4][0] for peer in peers}))
    except OSError as error:
        addresses = type(error).__name__
    sys.stdout.write(f"{mirror} resolved: {addresses[:240]}\\n")
    connect = http.client.HTTPSConnection if scheme == "https" else http.client.HTTPConnection
    with contextlib.closing(connect(host, int(port), timeout=2)) as peer:
        peer.request("HEAD", path)
        result = peer.getresponse().status
except Exception as error:
    result = type(error).__name__
sys.stdout.write(f"{mirror} HTTP probe: {result}\\n")
"""

with concurrent.futures.ThreadPoolExecutor() as workers:
    probes = {}
    for (scheme, host, port), path in mirrors.items():
        authority = f"[{host}]" if ":" in host else host
        mirror = f"{scheme}://{authority}:{port}"
        command = [sys.executable, "-u", "-c", probe_script, scheme, host, str(port), path, mirror]
        probes[workers.submit(subprocess.check_output, command, timeout=2)] = mirror
    for future in concurrent.futures.as_completed(probes):
        mirror = probes[future]
        try:
            sys.stdout.write(future.result().decode(errors="replace"))
        except subprocess.TimeoutExpired as error:
            sys.stdout.write((error.output or b"").decode(errors="replace"))
            emit(f"{mirror} HTTP probe: TimeoutError")
        except Exception as error:
            emit(f"{mirror} HTTP probe: {type(error).__name__}")`
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 9*time.Second)
	defer cancel()
	output, err := rt.guest(probeCtx, vm, nil, "timeout", "--kill-after=1", "7", "python3", "-u", "-c", script)
	if err != nil {
		var native *CommandError
		if errors.As(err, &native) && native.Message != strings.TrimSpace(output) {
			message := sanitizeBrokerText(native.Message)
			tail := message[max(0, len(message)-512):]
			output = redactBrokerText(output, 2300) + "\n" + strings.ToValidUTF8(tail, "")
		}
		output = "APT network snapshot incomplete: " + readinessProbeMetadata(err) + "\n" + output
	}
	return redactBrokerText(output, 3072)
}

func (rt *Runtime) captureBuilderGuestLogs(ctx context.Context, vm string, wait bool, diagnostics map[string]string) {
	const status = "builder_guest_log_status"
	err := rt.readBuilderGuestLogs(ctx, vm, diagnostics)
	if err == nil {
		return
	}
	diagnostics[status] = "unavailable: " + readinessProbeMetadata(err)
	if !wait || ctx.Err() != nil {
		return
	}
	// The build still holds imageBuildLock, so cleanup cannot delete the VM
	// while the agent is coming back. Start a bounded wait at this point.
	probe := *rt
	probe.Config.BootTimeout = min(probe.Config.BootTimeout, 2*time.Minute)
	if err := probe.waitAgentReachable(ctx, vm, "collecting builder failure logs: waiting for "+vm+" Incus agent", nil, false); err != nil {
		var failure *readinessFailure
		if errors.As(err, &failure) {
			diagnostics[status] = "unavailable: " + failure.Error()
		} else {
			diagnostics[status] = "unavailable: " + readinessProbeMetadata(err)
		}
		return
	}
	if err := rt.readBuilderGuestLogs(ctx, vm, diagnostics); err != nil {
		diagnostics[status] = "unavailable: " + readinessProbeMetadata(err)
		return
	}
	delete(diagnostics, status)
}

// builderGuestLogSection prints one NUL-delimited section: the newest
// builderGuestLogWindow bytes of a command's output and one more, so the host can
// tell an exact fit from a cut. The host drops a cut first line, redacts the rest
// and keeps the hosted incident exporter's field cap.
const (
	builderGuestLogWindow  = 32 << 10
	builderGuestLogSection = `section() {
  printf '\000'
  "$@" 2>&1 | tail -c 32769
}
`
)

// builderGuestLogValue keeps the newest redacted part of one section.
func builderGuestLogValue(section string) string {
	return redactedTail(lineAlignedTail(section, len(section) > builderGuestLogWindow), 3072)
}

func (rt *Runtime) readBuilderGuestLogs(ctx context.Context, vm string, diagnostics map[string]string) error {
	const script = builderGuestLogSection + `probe() {
  timeout -k 0.1 3 "$@" || printf '\n[partial] [exit %s]\n' "$?"
}
section probe journalctl -b -1 -g 'reboot|shutdown|power|kexec|panic|watchdog|unattended|needrestart|logind' -n 30 --no-pager
section probe journalctl -b -1 -n 100 --no-pager
section probe journalctl -b 0 -n 100 --no-pager
section probe tail -n 80 /var/log/apt/term.log
section probe tail -n 40 /var/log/apt/history.log
cloud() {
  probe tail -n 80 /var/log/cloud-init.log
  probe cloud-init status --long
}
section cloud`
	fields := [...]string{"builder_previous_boot_reboot_journal", "builder_previous_boot_journal", "builder_current_boot_journal", "builder_apt_term",
		"builder_apt_history", "builder_cloud_init"}
	for _, field := range fields {
		delete(diagnostics, field)
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	logs, err := rt.guest(probeCtx, vm, nil, "sh", "-c", script)
	sections := strings.SplitN(logs, "\x00", len(fields)+2)
	if len(sections) != len(fields)+1 || sections[0] != "" {
		return errors.Join(err, errors.New("incomplete builder guest log response"))
	}
	for i, value := range sections[1:] {
		diagnostics[fields[i]] = builderGuestLogValue(value)
	}
	return err
}

// Missing image metadata belongs to the original Debian base namespace.
func (base BaseImage) identity() string {
	return base.Environment + "/" + normalizedImage(base.Image)
}

func (base BaseImage) matches(spec EnvironmentSpec, recipe string) bool {
	return !base.Unusable && base.Environment == spec.Name && normalizedImage(base.Image) == normalizedImage(spec.Image) &&
		base.Recipe == recipe && base.Architecture == imageArchitecture()
}
