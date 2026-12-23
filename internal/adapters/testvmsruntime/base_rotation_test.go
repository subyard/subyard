package testvmsruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

type baseRotationFixture struct {
	*brokerPoolFixture
	listed, daemonImage   string
	images                map[string]incusImage
	initError             func([]string) error
	cleanupError          error
	lookupError           error
	readbackError         string
	deleteError           error
	initSources           []string
	starts, published     int
	projectLists, deletes int
}

func newBaseRotationFixture(t *testing.T) *baseRotationFixture {
	t.Helper()
	f := &baseRotationFixture{brokerPoolFixture: newBrokerPoolFixture(t, 1), listed: strings.Repeat("b", 64),
		daemonImage: strings.Repeat("a", 64), images: make(map[string]incusImage)}
	f.rt.Config.RecipeRoot = testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(f.rt.Config.RecipeRoot, "manifest.sha256"), []byte("fixture recipe"), 0600)
	testkit.WriteFile(t, filepath.Join(f.rt.Config.RecipeRoot, "recipe.tar.gz"), []byte("fixture archive"), 0600)
	f.rt.memoryProbe = func() (MemoryCapacity, error) { return MemoryCapacity{Available: 64 << 30}, nil }
	f.rt.brokerMemoryProbe = syntheticBrokerMemory
	var mu sync.Mutex // The VM builder reads its console concurrently.
	f.incus.handler = func(name string, args, env []string, input io.Reader) ([]byte, []byte, error) {
		mu.Lock()
		defer mu.Unlock()
		if name != "incus" {
			return f.incus.run(name, args, env, input)
		}
		if args[0] == "exec" {
			for i, arg := range args[:len(args)-1] {
				if arg == "-c" {
					testkit.CheckGuestProgramSize(t, "base builder", args[i+1])
				}
			}
		}
		out, err := f.buildCommand(args)
		return []byte(out), nil, err
	}
	return f
}

func (f *baseRotationFixture) buildCommand(args []string) (string, error) {
	const vm = "e2e-base-1"
	command := strings.Join(args, " ")
	project := f.rt.Config.Project + "-builder"
	switch {
	case command == "project list --format csv -c n":
		f.projectLists++
		if f.cleanupError != nil {
			return "", f.cleanupError
		}
	case command == "list --all-projects --format json":
		return "[]", nil
	case command == "query /1.0/storage-pools/default/resources":
		return `{"space":{"total":171798691840,"used":10737418240}}`, nil
	case args[0] == "image" && args[1] == "list":
		if strings.HasPrefix(args[4], "type=") {
			if f.lookupError != nil {
				return "", f.lookupError
			}
			return fakeJSON([]map[string]any{{"fingerprint": f.listed, "architecture": imageArchitecture(),
				"type": strings.TrimPrefix(args[4], "type="), "aliases": []map[string]string{{"name": args[3]}}}}), nil
		}
		matches := []incusImage{}
		for _, image := range f.images {
			key, value, property := strings.Cut(args[3], "=")
			if image.Fingerprint == args[3] || property && image.Properties[key] == value {
				matches = append(matches, image)
			}
		}
		return fakeJSON(matches), nil
	case args[0] == "image" && args[1] == "delete":
		delete(f.images, args[2])
		return "", nil
	case strings.HasPrefix(command, "query /1.0/images/"):
		fingerprint := strings.TrimSuffix(strings.TrimPrefix(args[1], "/1.0/images/"), "?project=default")
		return fakeJSON(f.images[fingerprint]), nil
	case args[0] == "init" && args[2] == vm:
		f.initSources = append(f.initSources, args[1])
		if f.initError != nil {
			if err := f.initError(args); err != nil {
				return "", err
			}
		}
		out, err := f.incus.incus(args)
		if err == nil {
			actual := f.daemonImage
			if strings.HasSuffix(args[1], ":"+f.listed) {
				actual = f.listed
			}
			f.incus.projects[project].instances[vm].config["volatile.base_image"] = actual
		}
		return out, err
	case slices.Equal(args, []string{"config", "get", vm, "volatile.base_image", "--project", project}):
		if f.readbackError != "" {
			return "", builderInitError(args, f.readbackError)
		}
	case slices.Equal(args, []string{"delete", vm, "--project", project}):
		f.deletes++
		if f.deleteError != nil {
			return "", f.deleteError
		}
	case args[0] == "start" && args[1] == vm:
		f.starts++
	case args[0] == "publish" && args[1] == vm:
		fingerprint := imageKey("fixture base", fmt.Sprint(f.published))
		f.published++
		properties := make(map[string]string)
		for _, arg := range args[2:] {
			if key, value, ok := strings.Cut(arg, "="); ok {
				properties[key] = value
			}
		}
		f.images[fingerprint] = incusImage{Fingerprint: fingerprint, Architecture: imageArchitecture(),
			Type: f.incus.projects[project].instances[vm].kind, Properties: properties}
		return "", nil
	case command == "query /1.0/instances/"+vm+"?project="+project:
		instance := f.incus.projects[project].instances[vm]
		devices := map[string]any{}
		if instance.kind == "virtual-machine" {
			devices[cloudInitDevice] = map[string]string{"type": "disk", "source": "cloud-init:config"}
		}
		return fakeJSON(map[string]any{"type": instance.kind, "status": "Stopped", "stateful": false,
			"config": instance.config, "devices": devices, "expanded_devices": devices}), nil
	case strings.HasPrefix(command, "query /1.0/instances/"+vm+"/metadata?"):
		return `{"templates":{}}`, nil
	case strings.HasPrefix(command, "info --show-log "+vm):
		return "fixture builder log", nil
	case args[0] == "exec" && args[1] == vm:
		switch {
		case strings.Contains(command, "cloud-init status --wait"):
			return `{"status":"done"}`, nil
		case strings.HasSuffix(command, "passwd --status dev"):
			return "dev P fixture", nil
		case strings.HasSuffix(command, "sshd -T"):
			return "passwordauthentication no", nil
		case strings.HasSuffix(command, "/var/lib/subyard/base-manifest.sha256"):
			return strings.Repeat("c", 64), nil
		case strings.Contains(command, "journalctl -b -1"):
			return builderGuestLogFixture, nil
		}
		return "", nil
	}
	return f.incus.incus(args)
}

func (f *baseRotationFixture) acquire(environment, image string) (LeaseGrant, error) {
	f.t.Helper()
	spec, err := f.rt.Config.EnvironmentSpec(environment)
	brokerMust(f.t, err)
	spec.Image = image
	grant, err := f.store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", "slot-001")
	brokerMust(f.t, err)
	// This fixture runs base preparation only, before any working instance is created.
	defer func() { brokerMust(f.t, f.store.AbortProvisioning(grant)) }()
	child := f.rt.slotRuntime(1, "")
	prepared, err := f.rt.prepareEnvironment(f.ctx, f.store, grant, child)
	if err == nil && (prepared.BaseFingerprint == "" || f.slot(1).BaseFingerprint != prepared.BaseFingerprint || child.Config.Image != prepared.BaseFingerprint) {
		f.t.Fatal("prepare did not pin the selected base")
	}
	return prepared, err
}

func (f *baseRotationFixture) registry() ImageRegistry {
	f.t.Helper()
	registry, err := f.rt.imageRegistry()
	brokerMust(f.t, err)
	return registry
}

func (f *baseRotationFixture) recipe(environment, image string) string {
	f.t.Helper()
	rt := *f.rt
	var err error
	rt.Config, err = rt.Config.withImage(image)
	brokerMust(f.t, err)
	digest, err := rt.recipeDigest(environment)
	brokerMust(f.t, err)
	return digest
}

func builderInitError(args []string, message string) *CommandError {
	return &CommandError{Name: "incus", Args: slices.Clone(args), ExitCode: 1, Duration: 71 * time.Millisecond, Message: message}
}

func (f *baseRotationFixture) cacheMiss(args []string) error {
	if strings.HasSuffix(args[1], ":"+f.listed) {
		return builderInitError(args, builderImageLookupMiss)
	}
	return nil
}

func TestColdBuilderUsesSelectorAndRecordsActualUpstream(t *testing.T) {
	f := newBaseRotationFixture(t)
	f.initError = f.cacheMiss
	first, err := f.acquire(EnvironmentContainer, "")
	brokerMust(t, err)
	if !slices.Equal(f.initSources, []string{"images:" + f.listed, f.rt.Config.Image}) || f.registry().Bases[0].Upstream != f.daemonImage {
		t.Fatalf("cold rotation lost the used source: init=%v upstream=%q", f.initSources, f.registry().Bases[0].Upstream)
	}
	starts, published := f.starts, f.published
	second, err := f.acquire(EnvironmentContainer, "")
	brokerMust(t, err)
	if second.BaseFingerprint != first.BaseFingerprint || f.starts != starts || f.published != published ||
		!slices.Equal(f.initSources[2:], []string{"images:" + f.listed}) {
		t.Fatalf("the next acquire did not reuse the rotated base: first=%q second=%q init=%v", first.BaseFingerprint, second.BaseFingerprint, f.initSources)
	}
	for _, call := range f.incus.calls {
		if call[1] == "image" && slices.Contains([]string{"export", "import", "delete"}, call[2]) {
			t.Fatalf("rotation changed upstream image storage: %v", call[:3])
		}
	}
}

func TestColdBuilderSelectorFallbackRequiresClassifiedMissAndFingerprint(t *testing.T) {
	for _, scenario := range []struct {
		name, message, daemonImage string
		wantInit                   int
	}{
		{"other init error", "invalid configuration", "", 1},
		{"local source", builderImageLookupMiss, "", 1},
		{"cancelled context", builderImageLookupMiss, "", 1},
		{"selector fails", builderImageLookupMiss, "", 2},
		{"empty fingerprint", builderImageLookupMiss, "", 2},
		{"invalid fingerprint", builderImageLookupMiss, "not-a-fingerprint", 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newBaseRotationFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.daemonImage = scenario.daemonImage
			if scenario.name == "local source" {
				f.rt.Config.Image = "local:debian/13/cloud"
			}
			var original *CommandError
			f.initError = func(args []string) error {
				if len(f.initSources) == 1 {
					original = builderInitError(args, scenario.message)
					if scenario.name == "cancelled context" {
						cancel()
					}
					return original
				}
				if scenario.name == "selector fails" {
					return errors.New("selector unavailable")
				}
				return nil
			}
			err := f.rt.RefreshBase(ctx, f.store, EnvironmentContainer)
			if err == nil || len(f.initSources) != scenario.wantInit || f.starts != 0 || f.published != 0 {
				t.Fatalf("unexpected selector fallback outcome: init=%v started=%d published=%d err=%v", f.initSources, f.starts, f.published, err)
			}
			if strings.HasSuffix(scenario.name, "fingerprint") {
				if !strings.Contains(err.Error(), "builder source fingerprint unavailable") || f.registry().Build == nil {
					t.Fatalf("invalid fingerprint lost its cleanup state: %v", err)
				}
			} else if !errors.Is(err, original) {
				t.Fatalf("original init failure lost: %v", err)
			}
		})
	}
}

func TestColdVMAcquireCanCleanFailedContainerBuildDuringItsBackoff(t *testing.T) {
	f := newBaseRotationFixture(t)
	first, err := f.acquire(EnvironmentContainer, "")
	brokerMust(t, err)
	f.listed = strings.Repeat("d", 64)
	f.initError = f.cacheMiss
	warm, err := f.acquire(EnvironmentContainer, "")
	brokerMust(t, err)
	registry := f.registry()
	recipe := f.recipe(EnvironmentContainer, "")
	if warm.BaseFingerprint != first.BaseFingerprint || !slices.Equal(f.initSources[1:], []string{"images:" + f.listed}) ||
		registry.Build == nil || registry.BuildRetries[recipe].Attempt != 1 || !registry.RetryAfter.IsZero() {
		t.Fatalf("warm refresh did not serve its stale base and defer only its recipe: init=%v retries=%v", f.initSources, registry.BuildRetries)
	}
	vm, err := f.acquire(EnvironmentPair, "")
	brokerMust(t, err)
	registry = f.registry()
	if f.images[vm.BaseFingerprint].Type != "virtual-machine" || registry.Build != nil || registry.BuildRetries[recipe].Attempt != 1 ||
		!slices.Equal(f.initSources[2:], []string{"images:" + f.listed, f.rt.Config.Image}) {
		t.Fatalf("cold VM did not replace the failed staging independently: init=%v retries=%v", f.initSources, registry.BuildRetries)
	}
}

func TestBaseBuildRetriesEscalateAndClearOnSuccess(t *testing.T) {
	f := newBaseRotationFixture(t)
	f.initError = func(args []string) error { return builderInitError(args, "fixture init failure") }
	recipe := f.recipe(EnvironmentContainer, "")
	for index, delay := range []time.Duration{time.Minute, 5 * time.Minute} {
		if _, err := f.acquire(EnvironmentContainer, ""); err == nil {
			t.Fatal("fixture did not fail the build")
		}
		retry := f.registry().BuildRetries[recipe]
		if retry.Attempt != uint64(index+1) || !retry.After.Equal(f.now.Add(delay)) {
			t.Fatalf("unexpected next build retry: %+v", retry)
		}
		if _, err := f.acquire(EnvironmentContainer, ""); err == nil || len(f.initSources) != index+1 {
			t.Fatalf("acquire attempted init during backoff: %v", err)
		}
		f.now = retry.After
	}
	f.initError = nil
	_, err := f.acquire(EnvironmentContainer, "")
	brokerMust(t, err)
	if len(f.registry().BuildRetries) != 0 {
		t.Fatal("successful build left its retry deadline")
	}
}

func TestColdVMAcquireDoesNotInheritBackoffFromConfiguredMirror(t *testing.T) {
	f := newBaseRotationFixture(t)
	f.rt.Config.Image = "mirror:debian/13/cloud"
	f.initError = func(args []string) error {
		if strings.HasPrefix(args[1], "mirror:") {
			return builderInitError(args, "fixture mirror unavailable")
		}
		return nil
	}
	if _, err := f.acquire(EnvironmentPair, ""); err == nil {
		t.Fatal("fixture did not fail the mirror build")
	}
	deadline := f.registry().BuildRetries[f.recipe(EnvironmentPair, "")].After
	_, err := f.acquire(EnvironmentPair, DefaultImage)
	brokerMust(t, err)
	if got := f.registry().BuildRetries; len(got) != 1 || !got[f.recipe(EnvironmentPair, "")].After.Equal(deadline) {
		t.Fatalf("official source altered the mirror retry: %v", got)
	}
}

func TestBuilderCleanupRetryServesCachedBaseAndDefersColdBuildAndReaper(t *testing.T) {
	f := newBaseRotationFixture(t)
	cached, err := f.acquire(EnvironmentContainer, "")
	brokerMust(t, err)
	f.initError = func(args []string) error { return builderInitError(args, "fixture init failure") }
	if _, err := f.acquire(EnvironmentPair, ""); err == nil {
		t.Fatal("fixture did not leave failed VM staging")
	}
	f.cleanupError = errors.New("fixture builder inventory unavailable")
	f.listed = strings.Repeat("d", 64) // The cached container base is stale but usable.
	warm, err := f.acquire(EnvironmentContainer, "")
	brokerMust(t, err)
	retry := f.registry()
	status := f.rt.ResourceStatus(f.ctx, LeasePool{})
	if warm.BaseFingerprint != cached.BaseFingerprint || !retry.RetryAfter.Equal(f.now.Add(time.Minute)) || status.LastBuildError != "base_cleanup_failed" {
		t.Fatalf("cleanup failure lost the cached base or its diagnostic: pin=%q status=%q", warm.BaseFingerprint, status.LastBuildError)
	}
	if _, err := f.acquire(EnvironmentPair, "ubuntu-24.04"); err == nil || len(f.initSources) != 2 {
		t.Fatalf("cold acquire bypassed shared cleanup backoff: %v", err)
	}
	projectLists := f.projectLists
	brokerMust(t, f.rt.ReapImages(f.ctx, f.store))
	if f.projectLists != projectLists || f.registry().Build == nil {
		t.Fatal("reaper entered cleanup during its backoff")
	}
	f.now = retry.RetryAfter
	f.cleanupError = nil
	brokerMust(t, f.rt.ReapImages(f.ctx, f.store))
	if f.registry().Build != nil {
		t.Fatal("reaper did not clean staging after the shared deadline")
	}
}

func TestLegacyGlobalBuilderDeadlineIsReadWithoutMigration(t *testing.T) {
	f := newBaseRotationFixture(t)
	registry := ImageRegistry{SchemaVersion: 1, Owner: strings.Repeat("a", 32), RetryAfter: f.now.Add(time.Minute), RetryAttempt: 1}
	brokerMust(t, os.MkdirAll(f.rt.Config.StateDir, 0700))
	brokerMust(t, writeJSONAtomic(f.rt.imageRegistryPath(), registry))
	for _, environment := range []string{EnvironmentContainer, EnvironmentPair} {
		if _, err := f.acquire(environment, ""); err == nil || len(f.initSources) != 0 {
			t.Fatalf("active legacy deadline allowed a build for %s: %v", environment, err)
		}
	}
	if err := f.rt.RefreshBase(f.ctx, f.store, EnvironmentPair); err == nil || len(f.initSources) != 0 {
		t.Fatalf("manual refresh bypassed the global legacy deadline: %v", err)
	}
	f.now = registry.RetryAfter
	first := f.registry()
	brokerMust(t, writeJSONAtomic(f.rt.imageRegistryPath(), first))
	if !reflect.DeepEqual(first, registry) || !reflect.DeepEqual(first, f.registry()) {
		t.Fatal("reading and re-encoding changed the legacy registry")
	}
	_, err := f.acquire(EnvironmentContainer, "")
	brokerMust(t, err)
	if len(f.initSources) != 1 {
		t.Fatal("expired legacy deadline blocked the next build")
	}
}

func TestBaseBuilderIncidentKeepsVerbOnlyNativeCommand(t *testing.T) {
	f := newBaseRotationFixture(t)
	const native = "fixture Incus init failure token=fixture-token"
	f.initError = func(args []string) error { return builderInitError(args, native) }
	if err := f.rt.RefreshBase(f.ctx, f.store, EnvironmentContainer); err == nil {
		t.Fatal("fixture did not fail init")
	}
	batch, err := f.rt.eventRecorder().Export()
	brokerMust(t, err)
	if len(batch.Incidents) != 1 {
		t.Fatalf("expected one builder incident, got %d", len(batch.Incidents))
	}
	incident := batch.Incidents[0]
	want := CommandEvidence{Command: "incus init", ExitCode: 1, DurationMS: 71, Error: "fixture Incus init failure token=[redacted]"}
	if incident.Command == nil || *incident.Command != want || strings.Contains(incident.FailureReason, "cloud-init.user-data") ||
		strings.Contains(incident.FailureReason, "user.subyard.base_owner") {
		t.Fatalf("builder incident lost its native failure or included init arguments: %+v", incident.Command)
	}
	payload, err := os.ReadFile(f.rt.imageRegistryPath())
	brokerMust(t, err)
	if strings.Contains(string(payload), "fixture Incus init failure") || strings.Contains(string(payload), "native_failure") {
		t.Fatal("native text was written to the registry")
	}
}

func TestBuilderReadbackErrorRedactsRefreshAndLeaseFailure(t *testing.T) {
	for _, path := range []string{"manual refresh", "lease quarantine"} {
		t.Run(path, func(t *testing.T) {
			f := newBaseRotationFixture(t)
			f.initError = f.cacheMiss
			const token = "synthetic-readback-credential"
			const redacted = "fixture readback failed token=[redacted]"
			f.readbackError = "fixture readback failed token=" + token
			var err error
			var reported string
			switch path {
			case "manual refresh":
				err = f.rt.RefreshBase(f.ctx, f.store, EnvironmentContainer)
				if err != nil {
					reported = err.Error()
				}
			case "lease quarantine":
				spec, specErr := f.rt.Config.EnvironmentSpec(EnvironmentContainer)
				brokerMust(t, specErr)
				grant, grantErr := f.store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", "slot-001")
				brokerMust(t, grantErr)
				_, err = f.rt.prepareEnvironment(f.ctx, f.store, grant, f.rt.slotRuntime(1, ""))
				if err != nil {
					brokerMust(t, f.store.Quarantine(grant, err))
					reported = f.slot(1).FailureReason
				}
			}
			if err == nil || !strings.Contains(reported, "incus config: "+redacted) || strings.Contains(reported, token) ||
				strings.Contains(reported, "e2e-base-1 volatile.base_image") {
				t.Fatal("outward readback failure lost its context or exposed native arguments or credentials")
			}
			batch, err := f.rt.eventRecorder().Export()
			brokerMust(t, err)
			want := CommandEvidence{Command: "incus config", ExitCode: 1, DurationMS: 71, Error: redacted}
			if len(batch.Incidents) != 1 || batch.Incidents[0].Command == nil || *batch.Incidents[0].Command != want {
				t.Fatal("builder incident lost its redacted readback evidence")
			}
		})
	}
}

func TestPostPublicationCleanupBacksOffOnAcquireAndRefresh(t *testing.T) {
	for _, path := range []string{"acquire", "manual refresh"} {
		t.Run(path, func(t *testing.T) {
			f := newBaseRotationFixture(t)
			f.deleteError = errors.New("fixture could not delete builder")
			brokerMust(t, os.MkdirAll(f.rt.Config.StateDir, 0700))
			registry := f.registry()
			registry.BuildRetries = map[string]imageRetry{
				f.recipe(EnvironmentContainer, ""): {After: f.now, Attempt: 1},
			}
			brokerMust(t, writeJSONAtomic(f.rt.imageRegistryPath(), registry))
			var err error
			if path == "acquire" {
				_, err = f.acquire(EnvironmentContainer, "")
			} else {
				err = f.rt.RefreshBase(f.ctx, f.store, EnvironmentContainer)
			}
			if !errors.Is(err, f.deleteError) || f.published != 1 || f.deletes != 1 {
				t.Fatalf("fixture did not reach post-publication cleanup: %v", err)
			}
			registry = f.registry()
			brokerMust(t, f.rt.ReapImages(f.ctx, f.store))
			if f.deletes != 1 || registry.Build == nil || len(registry.Bases) != 1 ||
				registry.RetryAttempt != 1 || !registry.RetryAfter.Equal(f.now.Add(time.Minute)) ||
				len(registry.BuildRetries) != 0 || registry.LastError != "base_cleanup_failed" {
				t.Fatal("post-publication failure did not preserve the base and defer cleanup globally")
			}
			f.now = registry.RetryAfter
			f.deleteError = nil
			brokerMust(t, f.rt.ReapImages(f.ctx, f.store))
			if registry := f.registry(); f.deletes != 2 || registry.Build != nil || len(registry.Bases) != 1 || !registry.RetryAfter.IsZero() {
				t.Fatal("reaper did not clear staging and keep the committed base after the deadline")
			}
		})
	}
}

func TestWarmBaseReportsPendingCleanupAndUpstreamFailure(t *testing.T) {
	f := newBaseRotationFixture(t)
	initial, err := f.acquire(EnvironmentContainer, "")
	brokerMust(t, err)
	f.initError = func(args []string) error { return builderInitError(args, "fixture VM init failure") }
	if _, err := f.acquire(EnvironmentPair, ""); err == nil {
		t.Fatal("fixture did not leave failed VM staging")
	}
	f.cleanupError = errors.New("fixture builder inventory unavailable")
	f.lookupError = errors.New("fixture upstream unavailable")
	acquire := func(want string) {
		t.Helper()
		warm, err := f.acquire(EnvironmentContainer, "")
		brokerMust(t, err)
		status := f.rt.ResourceStatus(f.ctx, LeasePool{})
		if warm.BaseFingerprint != initial.BaseFingerprint || status.LastBuildError != want || status.Builder == nil || !status.RetryAfter.After(f.now) {
			t.Fatalf("warm acquire lost its cached base or pending diagnostics: error=%q want=%q", status.LastBuildError, want)
		}
	}
	acquire("base_cleanup_failed, upstream_lookup_failed")
	_, err = f.acquire(EnvironmentPair, "ubuntu-24.04")
	if err == nil || !strings.HasPrefix(err.Error(), "builder cleanup retry is scheduled\n") || !errors.Is(err, f.lookupError) {
		t.Fatalf("cold acquire did not report blocked cleanup before the upstream lookup failure: %v", err)
	}
	f.lookupError = nil
	acquire("base_cleanup_failed")
	f.now = f.registry().RetryAfter
	f.cleanupError = nil
	brokerMust(t, f.rt.ReapImages(f.ctx, f.store))
	status := f.rt.ResourceStatus(f.ctx, LeasePool{})
	if status.Builder != nil || status.LastBuildError != "" {
		t.Fatal("successful cleanup did not clear its diagnostic")
	}
}

func TestPostPublicationCleanupQuarantinesWhenCachedBaseCapacityFails(t *testing.T) {
	f := newBaseRotationFixture(t)
	_, err := f.acquire(EnvironmentContainer, "")
	brokerMust(t, err)
	f.now = f.now.Add(time.Second)
	f.listed = strings.Repeat("c", 64)
	f.deleteError = errors.New("fixture failed staging delete")
	f.rt.memoryProbe = func() (MemoryCapacity, error) {
		if f.deletes > 1 {
			return MemoryCapacity{}, errors.New("fixture telemetry unavailable")
		}
		return MemoryCapacity{Available: 64 << 30}, nil
	}
	f.facade.OnAcquire = func(ctx context.Context, grant LeaseGrant, key string) (LeaseGrant, error) {
		return f.rt.AcquireSlot(ctx, f.store, grant, key)
	}
	f.rt.finishQuarantine = func(context.Context, LeaseStore, LeaseSlot, error) error { return nil }
	var response facadeResponse
	f.request(fmt.Sprintf("acquire-v3 %s client-1 SHA256:controller test-yard Broker-Tests 00000001 tests %s slot-001", EnvironmentContainer, fixturePublicKey(t)), &response)
	registry := f.registry()
	slot := f.slot(1)
	if f.published != 2 || f.deletes != 2 || registry.Build == nil || registry.LastError != "base_cleanup_failed" {
		t.Fatalf("fixture did not leave failed replacement staging: publishes=%d deletes=%d last_error=%q", f.published, f.deletes, registry.LastError)
	}
	if response.Code != "quarantined" || slot.State != SlotQuarantined ||
		!strings.Contains(slot.FailureReason, f.deleteError.Error()) ||
		!strings.Contains(slot.FailureReason, "reserve working environment after failed build") {
		t.Fatalf("cleanup failure lost quarantine or capacity evidence: code=%q state=%q reason=%q", response.Code, slot.State, slot.FailureReason)
	}
}

func TestLegacyCompletedCleanupDoesNotMaskNewBuildFailure(t *testing.T) {
	for _, path := range []string{"acquire", "manual refresh"} {
		t.Run(path, func(t *testing.T) {
			f := newBaseRotationFixture(t)
			brokerMust(t, os.MkdirAll(f.rt.Config.StateDir, 0700))
			// A 0.36 reaper could remove staging while leaving its expired retry and error.
			registry := f.registry()
			registry.LastError = "base_cleanup_failed"
			registry.RetryAfter = f.now.Add(-time.Minute)
			registry.RetryAttempt = 1
			brokerMust(t, writeJSONAtomic(f.rt.imageRegistryPath(), registry))
			f.initError = func(args []string) error { return builderInitError(args, "fixture init failed") }
			var err error
			if path == "acquire" {
				_, err = f.acquire(EnvironmentContainer, "")
			} else {
				err = f.rt.RefreshBase(f.ctx, f.store, EnvironmentContainer)
			}
			if err == nil || len(f.initSources) != 1 {
				t.Fatalf("fixture did not reach initial build failure: %v", err)
			}
			failed := f.registry()
			_, retryErr := f.acquire(EnvironmentContainer, "")
			retry := failed.BuildRetries[f.recipe(EnvironmentContainer, "")]
			if failed.LastError != "base_build_failed" || retry.Attempt != 1 || !retry.After.Equal(f.now.Add(time.Minute)) ||
				retryErr == nil || len(f.initSources) != 1 {
				t.Fatalf("legacy cleanup masked scoped retry: last_error=%q retry=%+v init_count=%d", failed.LastError, retry, len(f.initSources))
			}
		})
	}
}
