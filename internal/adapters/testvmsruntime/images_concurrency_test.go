package testvmsruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestConcurrentColdPrepareBuildsOnceAndPreservesBothPins(t *testing.T) {
	cfg := fixtureConfig(t)
	cfg.RecipeRoot = testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(cfg.RecipeRoot, "manifest.sha256"), []byte("fixture recipe"), 0600)
	const recipe = "\x1f\x8b\x00fixture archive"
	testkit.WriteFile(t, filepath.Join(cfg.RecipeRoot, "recipe.tar.gz"), []byte(recipe), 0640)
	// Only a guard against a hung request; every wait below ends on completed work.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	building, finishBuild := make(chan struct{}, 2), make(chan struct{})
	var release sync.Once
	var requests sync.WaitGroup
	defer func() {
		cancel()
		release.Do(func() { close(finishBuild) })
		requests.Wait()
	}()
	project := cfg.Project + "-builder"
	upstream, fingerprint := strings.Repeat("a", 64), strings.Repeat("b", 64)
	var storageTotal uint64 = 160 << 30
	var mu sync.Mutex
	var projectExists, vmExists, builderRunning bool
	var recipeStaged bool
	var recipeCompleted, stoppedAfterRecipe, restartedAfterRecipe, agentAfterRestart, cloudAfterRestart, toolsAfterRestart, sanitized bool
	var validationFault string
	var guestLogAttempts int
	var rebootPolls int
	// intercept, when set, sees every other command first and may answer it.
	var intercept func(context.Context, string) (handled bool, output string, err error)
	const aptNetworkFixture = "Default routes (IPv4): default via 192.0.2.1\n" +
		"Default routes (IPv6): (none reported)\nDNS resolver (/etc/resolv.conf):\n" +
		"nameserver 192.0.2.53\nConfigured APT mirrors: 1\n" +
		"http://mirror.example:80 resolved: 192.0.2.10\nhttp://mirror.example:80 HTTP probe: 503\n"
	var aptNetworkProbes int
	var metadataAttached bool
	var builderMetadata string
	var owner, buildKey string
	var builds, publications, deletions int
	images := map[string]incusImage{}
	var deletedImages []string
	refreshedFingerprint := strings.Repeat("d", 64)
	retriedFingerprint := strings.Repeat("e", 64)
	// Each request has its own fakeRunner call log; only the simulated Incus
	// state is shared. No fixture lock serializes the blocked recipe execution.
	handler := func(callCtx context.Context, _ string, args, _ []string, stdin io.Reader) ([]byte, []byte, error) {
		command := strings.Join(args, " ")
		if strings.HasSuffix(command, "bash /opt/subyard-base-recipe/scripts/e2e-lab/base.sh") {
			select {
			case building <- struct{}{}:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
			select {
			case <-finishBuild:
				mu.Lock()
				recipeCompleted = true
				mu.Unlock()
				return nil, nil, nil
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if intercept != nil {
			if handled, output, err := intercept(callCtx, command); handled {
				return []byte(output), nil, err
			}
		}
		encode := func(value any) ([]byte, []byte, error) {
			body, err := json.Marshal(value)
			return body, nil, err
		}
		properties := func() map[string]string {
			values := map[string]string{}
			for _, arg := range args {
				if key, value, ok := strings.Cut(arg, "="); ok {
					values[key] = value
				}
			}
			return values
		}
		switch command {
		case "query /1.0/storage-pools/default/resources":
			return fmt.Appendf(nil, `{"space":{"total":%d,"used":10737418240}}`, storageTotal), nil, nil
		case "image list images: debian/13/cloud type=virtual-machine --format json":
			return []byte(`[{"fingerprint":"` + upstream + `","architecture":"` + imageArchitecture() + `","type":"virtual-machine","aliases":[{"name":"debian/13/cloud"}]}]`), nil, nil
		case "project list --format csv -c n":
			if projectExists {
				return []byte(project), nil, nil
			}
			return nil, nil, nil
		case "project get " + project + " user.subyard.managed", "config get e2e-base-1 user.subyard.managed --project " + project:
			return []byte(managedMarker), nil, nil
		case "project get " + project + " user.subyard.base_owner", "config get e2e-base-1 user.subyard.base_owner --project " + project:
			return []byte(owner), nil, nil
		case "config get e2e-base-1 user.subyard.base_key --project " + project:
			return []byte(buildKey), nil, nil
		case "project get " + project + " limits.cpu", "project get " + project + " limits.memory":
			return nil, nil, nil
		case "list --project " + project + " -f csv -c n":
			if vmExists {
				return []byte("e2e-base-1"), nil, nil
			}
			return nil, nil, nil
		case "info e2e-base-1 --project " + project:
			if !vmExists {
				return nil, nil, errors.New("instance absent")
			}
			return nil, nil, nil
		case "profile device list default --project " + project:
			return []byte("root\neth0"), nil, nil
		case "list e2e-base-1 --project " + project + " -f csv -c ns":
			if validationFault == "toolchain-reset" && guestLogAttempts == 1 && rebootPolls == 1 {
				return []byte("e2e-base-1,STOPPED"), nil, nil
			}
			if builderRunning {
				return []byte("e2e-base-1,RUNNING"), nil, nil
			}
			return []byte("e2e-base-1,STOPPED"), nil, nil
		case "query /1.0/instances/e2e-base-1?project=" + project:
			devices := map[string]map[string]string{}
			if metadataAttached {
				devices[cloudInitDevice] = map[string]string{"type": "disk", "source": "cloud-init:config"}
			}
			return encode(map[string]any{"type": "virtual-machine", "status": "Stopped", "stateful": false, "config": map[string]string{"user.subyard.managed": managedMarker, "user.subyard.base_owner": owner, "user.subyard.base_key": buildKey, "volatile.uuid": "00000000-0000-0000-0000-000000000001"}, "devices": devices, "expanded_devices": devices})
		case "config device add e2e-base-1 " + cloudInitDevice + " disk source=cloud-init:config --project " + project:
			metadataAttached = true
			return nil, nil, nil
		case "start e2e-base-1 --project " + project:
			if !metadataAttached {
				return nil, nil, errors.New("builder started without metadata")
			}
			builderRunning = true
			if recipeCompleted && stoppedAfterRecipe {
				restartedAfterRecipe = true
			}
			return nil, nil, nil
		case "operation list --project " + project + " --format json", "list --all-projects --format json":
			return []byte("[]"), nil, nil
		case "delete e2e-base-1 --project " + project:
			vmExists = false
			deletions++
			return nil, nil, nil
		}
		switch {
		case strings.HasPrefix(command, "project create "+project+" "):
			projectExists, owner = true, properties()["user.subyard.base_owner"]
		case strings.HasPrefix(command, "init images:"+upstream+" e2e-base-1 "):
			if properties()["boot.autostart"] != "false" {
				return nil, nil, errors.New("builder can start without admission after daemon restart")
			}
			wantRawQEMU := ""
			if imageArchitecture() == "x86_64" {
				wantRawQEMU = "[global][0]\ndriver = \"ICH9-LPC\"\nproperty = \"disable_s3\"\nvalue = \"0\"\n\n[device \"qemu_balloon\"]\nfree-page-reporting = \"on\"\n\n[device \"qemu_gpu\"]\n\n[machine]\ndump-guest-core = \"off\"\n"
			}
			if properties()["raw.qemu.conf"] != wantRawQEMU {
				return nil, nil, errors.New("builder sleep configuration does not match architecture")
			}
			builds++
			metadataAttached = false
			recipeStaged = false
			builderMetadata = `{ "architecture":"x86_64", "creation_date":1, "properties":{}, "templates":{ "/var/lib/cloud/seed/nocloud-net/meta-data":{"template":"meta.tpl", "when":["create"]}}}`
			recipeCompleted, stoppedAfterRecipe, restartedAfterRecipe, agentAfterRestart, cloudAfterRestart, toolsAfterRestart, sanitized = false, false, false, false, false, false, false
			vmExists, buildKey = true, properties()["user.subyard.base_key"]
		case strings.HasPrefix(command, "query /1.0/instances/e2e-base-1/metadata?"):
			if len(args) > 2 {
				builderMetadata = args[5]
			}
			return []byte(builderMetadata), nil, nil
		case strings.HasPrefix(command, "publish e2e-base-1 "):
			if !recipeCompleted || !restartedAfterRecipe || !agentAfterRestart || !cloudAfterRestart || !toolsAfterRestart || !sanitized || builderRunning || strings.Contains(builderMetadata, "nocloud-net") {
				return nil, nil, errors.New("base published without post-upgrade boot validation")
			}
			publications++
			published := []string{fingerprint, refreshedFingerprint, retriedFingerprint, strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64), strings.Repeat("4", 64), strings.Repeat("5", 64)}[publications-1]
			images[published] = incusImage{Fingerprint: published, Architecture: imageArchitecture(), Type: "virtual-machine", Properties: properties()}
		case strings.HasPrefix(command, "query /1.0/images/"):
			selected := strings.TrimSuffix(strings.TrimPrefix(args[1], "/1.0/images/"), "?project=default")
			return encode(images[selected])
		case strings.HasPrefix(command, "image list local: "):
			matching := []incusImage{}
			for _, image := range images {
				key, value, property := strings.Cut(args[3], "=")
				if image.Fingerprint == args[3] || (property && image.Properties[key] == value) {
					matching = append(matching, image)
				}
			}
			return encode(matching)
		case strings.HasPrefix(command, "image delete "):
			deletedImages = append(deletedImages, args[2])
			delete(images, args[2])
		case strings.HasPrefix(command, "exec e2e-base-1 "):
			if len(args) > 10 && args[10] == "subyard-install-file" {
				expectedOwner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
				archive, err := io.ReadAll(stdin)
				if args[4] != "--mode=non-interactive" ||
					!slices.Equal(args[11:], []string{"/tmp/subyard-base-recipe.tar.gz", fmt.Sprint(len(recipe)), expectedOwner, "0640", "no"}) ||
					err != nil || string(archive) != recipe {
					return nil, nil, fmt.Errorf("wrong archive transfer: %s (%v)", command, err)
				}
				recipeStaged = true
			}
			if strings.Contains(command, "tar -xzf /tmp/subyard-base-recipe.tar.gz") && !recipeStaged {
				return nil, nil, errors.New("builder extracted recipe before transfer")
			}
			if strings.Contains(command, "Configured APT mirrors:") {
				aptNetworkProbes++
				if validationFault != "toolchain-reset" {
					t.Error("APT network diagnostics ran without a toolchain failure")
				}
				return []byte(aptNetworkFixture + strings.Repeat("x", 4096) + "beyond-limit"), nil, nil
			}
			if strings.Contains(command, "journalctl -b -1") {
				guestLogAttempts++
				if validationFault == "toolchain-reset" && guestLogAttempts == 1 {
					return nil, nil, errors.New("agent reconnecting")
				}
				return []byte(builderGuestLogFixture), nil, nil
			}
			if validationFault == "toolchain-reset" {
				switch {
				case guestLogAttempts == 1 && strings.HasSuffix(command, "-- true"):
					rebootPolls++
					if rebootPolls < 3 {
						return nil, nil, errors.New("agent reconnecting")
					}
				case strings.Contains(command, "apt-get"):
					return []byte(strings.Repeat("x", 70<<10) + "\napt unpacking package\n"), nil,
						&CommandError{Name: "incus", ExitCode: 255, Message: "vsock reset"}
				case strings.Contains(command, "command -v git"):
					return nil, nil, errors.New("toolchain missing")
				}
			}
			if restartedAfterRecipe && strings.HasSuffix(command, "-- true") {
				agentAfterRestart = true
			}
			if restartedAfterRecipe && strings.Contains(command, "cloud-init status --wait") {
				cloudAfterRestart = true
				if validationFault == "registry-write" {
					// Preserve the actual earlier image registry while making both
					// failure-state writes fail with ENOTDIR, regardless of UID.
					if err := os.Rename(cfg.StateDir, cfg.StateDir+".saved"); err != nil {
						t.Fatal(err)
					}
					testkit.WriteFile(t, cfg.StateDir, []byte("blocked registry directory"), 0600)
					return nil, nil, errors.New("native cloud-init readiness failure")
				}
				if validationFault == "cloud-init" {
					return nil, nil, errors.New("synthetic validation failure")
				}
			}
			if restartedAfterRecipe && strings.Contains(command, "command -v git") {
				toolsAfterRestart = true
				if validationFault == "tools" {
					return nil, nil, errors.New("synthetic missing tool")
				}
				if validationFault == "tools-timeout" {
					// Like a native command killed at the validation deadline: return
					// only once that deadline has expired.
					<-callCtx.Done()
					return nil, nil, callCtx.Err()
				}
			}
			if strings.Contains(command, "cloud-init clean --logs --machine-id --seed") {
				if !restartedAfterRecipe || !cloudAfterRestart || !toolsAfterRestart || !strings.Contains(command, "systemctl stop incus.service incus.socket") {
					return nil, nil, errors.New("base sanitized before validation or retained Incus state")
				}
				sanitized = true
			}
			if strings.Contains(command, "cloud-init status") {
				return []byte(`{"status":"done","extended_status":"done"}`), nil, nil
			}
			if strings.HasSuffix(command, "-- cat /var/lib/subyard/base-manifest.sha256") {
				return []byte(strings.Repeat("c", 64)), nil, nil
			}
			if strings.HasSuffix(command, " passwd --status dev") {
				return []byte("dev P fixture"), nil, nil
			}
			if strings.HasSuffix(command, " sshd -T") {
				return []byte("passwordauthentication no"), nil, nil
			}
		case strings.HasPrefix(command, "stop e2e-base-1 "):
			builderRunning = false
			if recipeCompleted {
				stoppedAfterRecipe = true
			}
		case strings.HasPrefix(command, "project set "+project+" "),
			strings.HasPrefix(command, "profile device set default root "):
		default:
			return nil, nil, fmt.Errorf("unexpected command %s", command)
		}
		return nil, nil, nil
	}
	now := time.Now()
	// Every runtime streams the builder's native events; each keeps its own output.
	type eventRuntime struct {
		runner *streamingRunner
		stdout *strings.Builder
	}
	var runtimesMu sync.Mutex
	var runtimes []eventRuntime
	newRuntime := func() *Runtime {
		runner := &streamingRunner{fakeRunner: &fakeRunner{contextHandler: handler}, output: builderStopEvents}
		stdout := &strings.Builder{}
		runtimesMu.Lock()
		runtimes = append(runtimes, eventRuntime{runner, stdout})
		runtimesMu.Unlock()
		rt := &Runtime{
			Config: cfg, Runner: runner, Stdout: stdout, Stderr: io.Discard,
			Now:            func() time.Time { return now },
			memoryProbe:    func() (MemoryCapacity, error) { return MemoryCapacity{Available: 64 << 30}, nil },
			diskUsageProbe: func(context.Context) (uint64, error) { return 10 << 30, nil },
			cacheProbe:     func(context.Context) (CacheUsage, error) { return CacheUsage{}, nil },
			usageProbe:     func(context.Context, LeaseSlot) allocationUsage { return allocationUsage{} },
		}
		rt.prepareDefaults()
		return rt
	}
	store := LeaseStore{Path: cfg.leaseState(), SlotCount: 2}
	spec, err := cfg.EnvironmentSpec(EnvironmentPair)
	if err != nil {
		t.Fatal(err)
	}
	grants := make([]LeaseGrant, 2)
	for i := range grants {
		grants[i], err = store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", fmt.Sprintf("slot-%03d", i+1))
		if err != nil {
			t.Fatal(err)
		}
	}
	type result struct {
		grant LeaseGrant
		image string
		err   error
	}
	results := make(chan result, 2)
	prepare := func(i int) {
		defer requests.Done()
		rt := newRuntime()
		child := rt.slotRuntime(i+1, "")
		grant, err := rt.prepareEnvironment(ctx, store, grants[i], child)
		results <- result{grant, child.Config.Image, err}
	}
	requests.Add(1)
	go prepare(0)
	select {
	case <-building:
	case result := <-results:
		t.Fatalf("first request failed before recipe execution: %v", result.err)
	case <-ctx.Done():
		t.Fatal("first request did not reach recipe execution")
	}
	requests.Add(1)
	secondStarted := make(chan struct{})
	go func() {
		close(secondStarted)
		prepare(1)
	}()
	<-secondStarted
	select {
	case <-building:
		t.Fatal("second request started a concurrent base build")
	case result := <-results:
		t.Fatalf("request completed while the only base was unbuilt: %v", result.err)
	case <-time.After(100 * time.Millisecond):
	}
	// The reaper must neither wait for nor clean the live, persisted builder.
	reaper := newRuntime()
	if err := reaper.ReapImages(ctx, store); err != nil {
		t.Fatal(err)
	}
	registry, err := reaper.imageRegistry()
	if err != nil || registry.Build == nil || registry.Build.Failure == nil || registry.Build.Failure.LastProbe != "error_kind=not_observed" {
		t.Fatalf("active builder reservation or pre-validation capture requirement lost: registry=%+v err=%v", registry, err)
	}
	release.Do(func() { close(finishBuild) })
	for range grants {
		select {
		case result := <-results:
			if result.err != nil || result.grant.BaseFingerprint != fingerprint || result.image != fingerprint {
				t.Fatalf("prepare failed or selected a different base: grant pin=%s image=%s err=%v", result.grant.BaseFingerprint, result.image, result.err)
			}
		case <-ctx.Done():
			t.Fatal("concurrent requests did not finish")
		}
	}
	// A successful build ends its event stream, attaches no records and reports both stop durations.
	runtimesMu.Lock()
	streamed := 0
	for _, built := range runtimes {
		if built.runner.active.Load() != 0 {
			t.Fatal("event stream outlived its build")
		}
		if built.runner.streams.Load() == 0 {
			continue
		}
		streamed++
		if output := built.stdout.String(); strings.Count(output, "  [ ok ] stopped e2e-base-1 after 0s\n") != 2 || strings.Contains(output, builderEventsSection) {
			t.Fatalf("successful build output:\n%s", output)
		}
	}
	runtimesMu.Unlock()
	if streamed != 1 {
		t.Fatalf("%d builds streamed events, want 1", streamed)
	}
	mu.Lock()
	gotBuilds, gotPublications, gotDeletions := builds, publications, deletions
	mu.Unlock()
	if gotBuilds != 1 || gotPublications != 1 || gotDeletions != 1 {
		t.Fatalf("builds=%d publications=%d builder deletions=%d; want one each", gotBuilds, gotPublications, gotDeletions)
	}
	registry, err = reaper.imageRegistry()
	if err != nil || registry.Build != nil || len(registry.Bases) != 1 || registry.Bases[0].Fingerprint != fingerprint {
		t.Fatalf("unexpected durable image registry: %+v err=%v", registry, err)
	}
	pool, err := store.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	for _, slot := range pool.Slots {
		if slot.State != SlotProvisioning || !slot.Reserved || slot.BaseFingerprint != fingerprint {
			t.Fatalf("lost allocation reservation or base pin for %s: state=%s reserved=%v pin=%s", slot.SlotID, slot.State, slot.Reserved, slot.BaseFingerprint)
		}
	}
	for _, grant := range grants {
		if _, err := store.MarkHeld(grant); err != nil {
			t.Fatal(err)
		}
	}
	for _, phase := range []string{"toolchain-reset", "cloud-init", "tools", "tools-timeout", "registry-write"} {
		t.Run("failed builder "+phase+" preserves current image and held pins", func(t *testing.T) {
			validationFault = phase
			refresh := newRuntime()
			guestLogAttempts = 0
			if phase == "toolchain-reset" {
				clock := now
				refresh.Now = func() time.Time { return clock }
				refresh.Sleep = func(ctx context.Context, delay time.Duration) error {
					clock = clock.Add(delay)
					return ctx.Err()
				}
			}
			if phase == "tools-timeout" {
				// The same budget also covers the in-memory agent and cloud-init
				// waits before validation, so it stays far above a scheduling stall.
				refresh.Config.BootTimeout = time.Second
			}
			refreshErr := refresh.RefreshBase(ctx, store, EnvironmentPair)
			if refreshErr == nil {
				t.Fatal("invalid base published")
			}
			if want := map[string]string{"tools": "error", "tools-timeout": "timeout"}[phase]; want != "" {
				var readiness *readinessFailure
				if !errors.As(refreshErr, &readiness) || readiness.Phase != "base-tools" || failureOutcome(refreshErr) != want {
					t.Errorf("base-tools failure outcome = %s, want %s: %v", failureOutcome(refreshErr), want, refreshErr)
				}
			}
			var events *vmEventsError
			if !errors.As(refreshErr, &events) || events.records != builderStopRecords {
				t.Fatalf("failed build lost its event records: %v", refreshErr)
			}
			if phase != "registry-write" {
				// A manual refresh has no slot incident: the builder incident keeps the records.
				registry, err := refresh.imageRegistry()
				if err != nil || registry.Build == nil || registry.Build.IncidentID == "" {
					t.Fatalf("missing builder incident receipt: %v", err)
				}
				captured, err := refresh.eventRecorder().Export()
				index := slices.IndexFunc(captured.Incidents, func(incident IncidentArtifact) bool {
					return incident.IncidentID == registry.Build.IncidentID
				})
				if err != nil || index < 0 {
					t.Fatalf("builder incident absent from export: %v", err)
				}
				diagnostics := captured.Incidents[index].Diagnostics
				if diagnostics[builderEventsSection] != builderStopRecords ||
					diagnostics["builder_previous_boot_journal"] != "previous boot journal" || diagnostics["builder_apt_term"] != "apt term" {
					t.Fatal("builder incident lost the event records or guest logs")
				}
				if phase == "toolchain-reset" {
					var readiness struct {
						Phase     string `json:"phase"`
						LastProbe string `json:"last_probe"`
					}
					if err := json.Unmarshal([]byte(diagnostics["readiness"]), &readiness); err != nil ||
						readiness.Phase != "guest-toolchain" || !strings.Contains(readiness.LastProbe, "exit_code=255") {
						t.Fatalf("original toolchain failure missing from readiness: %+v, %v", readiness, err)
					}
					output := diagnostics["builder_toolchain_output"]
					if guestLogAttempts != 2 || rebootPolls != 3 || len(output) > 64<<10 ||
						!strings.Contains(output, "apt unpacking package\n\nvsock reset\n\n"+aptNetworkFixture) {
						t.Fatalf("missing bounded install evidence after %d log attempts and %d agent probes (%d output bytes)", guestLogAttempts, rebootPolls, len(output))
					}
					_, network, _ := strings.Cut(output, aptNetworkFixture)
					if aptNetworkProbes != 1 || len(aptNetworkFixture)+len(network) != 3072 ||
						strings.Contains(network, "beyond-limit") {
						t.Fatalf("APT network evidence was not captured once and bounded (%d probes, %d bytes)", aptNetworkProbes, len(aptNetworkFixture)+len(network))
					}
				}
			}
			if phase == "registry-write" && !errors.Is(refreshErr, syscall.ENOTDIR) {
				t.Fatalf("actual registry write failure missing: %v", refreshErr)
			}
			select {
			case <-building:
				if phase == "toolchain-reset" {
					t.Fatal("builder ran the recipe after the toolchain failed")
				}
			default:
				if phase != "toolchain-reset" {
					t.Fatal("builder did not reach recipe execution")
				}
			}
			if phase == "registry-write" {
				archived, err := os.ReadFile(filepath.Join(cfg.StateDir+".saved", "images.json"))
				if err := os.Remove(cfg.StateDir); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(cfg.StateDir+".saved", cfg.StateDir); err != nil {
					t.Fatal(err)
				}
				if err != nil {
					t.Fatal(err)
				}
				var persisted ImageRegistry
				if err := json.Unmarshal(archived, &persisted); err != nil {
					t.Fatal(err)
				}
				if persisted.Build == nil || persisted.Build.Failure == nil || persisted.Build.Failure.Phase != "post-upgrade-boot" || persisted.Build.IncidentID != "" {
					t.Fatalf("write failure lost conservative capture requirement across restart: %+v", persisted.Build)
				}
				restarted := newRuntime()
				recorder := EventRecorder{StateDir: testkit.TempDir(t), Source: cfg.BrokerSource}
				restarted.Events = &recorder
				registry, err := restarted.imageRegistry()
				if err != nil {
					t.Fatal(err)
				}
				// A failed receipt write cannot authorize destruction either.
				originalPath := cfg.StateDir + ".saved"
				if err := os.Rename(cfg.StateDir, originalPath); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, cfg.StateDir, []byte("blocked receipt directory"), 0600)
				cleanupErr := restarted.cleanupImageBuild(ctx, store, &registry)
				stillExists := vmExists
				if err := os.Remove(cfg.StateDir); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(originalPath, cfg.StateDir); err != nil {
					t.Fatal(err)
				}
				captured, err := recorder.Export()
				if err != nil || len(captured.Incidents) != 1 || captured.Incidents[0].Diagnostics["readiness"] == "" || !strings.Contains(captured.Incidents[0].FailureReason, "readiness outcome unavailable") {
					t.Fatalf("missing pre-destruction incident when registry receipt failed: %+v %v", captured, err)
				}
				if !errors.Is(cleanupErr, syscall.ENOTDIR) || !stillExists {
					t.Fatalf("cleanup destroyed builder without image-registry receipt: %v", cleanupErr)
				}
			}
			registry, err := refresh.imageRegistry()
			if err != nil || len(registry.Bases) != 1 || registry.Bases[0].Fingerprint != fingerprint || registry.Build == nil {
				t.Fatalf("failed validation changed previous base or lost builder reservation: %+v %v", registry, err)
			}
			pool, err := store.Inspect()
			if err != nil {
				t.Fatal(err)
			}
			for _, slot := range pool.Slots {
				if slot.State != SlotHeld || slot.BaseFingerprint != fingerprint {
					t.Fatal("failed validation changed held lease")
				}
			}
			if publications != 1 {
				t.Fatal("failed validation published an image")
			}
			validationFault = ""
		})
	}
	t.Run("successful refresh retains old base until both leases drain", func(t *testing.T) {
		refresh := newRuntime()
		refresh.Now = func() time.Time { return now.Add(time.Hour) }
		if err := refresh.RefreshBase(ctx, store, EnvironmentPair); err != nil {
			t.Fatal(err)
		}
		registry, err := refresh.imageRegistry()
		if err != nil || registry.Build != nil || len(registry.Bases) != 2 {
			t.Fatalf("refresh did not commit both generations: %+v err=%v", registry, err)
		}
		current := registry.Bases[1]
		if current.Fingerprint != refreshedFingerprint || !current.CreatedAt.After(registry.Bases[0].CreatedAt) {
			t.Fatalf("refresh did not publish a newer immutable generation: %+v", registry.Bases)
		}
		pool, err := store.Inspect()
		if err != nil {
			t.Fatal(err)
		}
		for _, slot := range pool.Slots {
			if slot.State != SlotHeld || slot.BaseFingerprint != fingerprint {
				t.Fatalf("refresh changed held lease %s: state=%s pin=%s", slot.SlotID, slot.State, slot.BaseFingerprint)
			}
		}
		for drained := 0; drained <= len(grants); drained++ {
			if drained > 0 {
				grant := grants[drained-1]
				if err := store.BeginDrain(grant); err != nil {
					t.Fatal(err)
				}
				if err := store.FinishDrain(grant.SlotID, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := reaper.ReapImages(ctx, store); err != nil {
				t.Fatal(err)
			}
			registry, err := reaper.imageRegistry()
			if err != nil {
				t.Fatal(err)
			}
			wantBases := 2
			if drained == len(grants) {
				wantBases = 1
			}
			if len(registry.Bases) != wantBases || !slices.Contains(registry.Bases, current) {
				t.Fatalf("after %d drains, unexpected retained generations: %+v", drained, registry.Bases)
			}
			mu.Lock()
			_, oldPresent := images[fingerprint]
			_, newPresent := images[refreshedFingerprint]
			deleteCount := len(deletedImages)
			mu.Unlock()
			if oldPresent != (drained < len(grants)) || !newPresent || deleteCount != 2-wantBases {
				t.Fatalf("after %d drains: old=%v current=%v deletions=%d", drained, oldPresent, newPresent, deleteCount)
			}
		}
		mu.Lock()
		gotBuilds, gotPublications, gotDeletions = builds, publications, deletions
		mu.Unlock()
		if gotBuilds != 7 || gotPublications != 2 || gotDeletions != 7 {
			t.Fatalf("refresh totals: builds=%d publications=%d staging deletions=%d; want seven builds/deletions and two publications", gotBuilds, gotPublications, gotDeletions)
		}
	})
	t.Run("later lease retries a deferred upstream refresh", func(t *testing.T) {
		upstream = strings.Repeat("f", 64)
		storageTotal = 40 << 30
		rt := newRuntime()
		rt.Now = func() time.Time { return now.Add(2 * time.Hour) }
		prepareLease := func() LeaseGrant {
			t.Helper()
			grant, err := store.AcquireV3Slot(spec, "client", "SHA256:key", "yard", "Project", "run", "tests", "slot-001")
			if err != nil {
				t.Fatal(err)
			}
			grant, err = rt.prepareEnvironment(ctx, store, grant, rt.slotRuntime(1, ""))
			if err != nil {
				t.Fatal(err)
			}
			return grant
		}
		deferred := prepareLease()
		status := rt.ResourceStatus(ctx, LeasePool{})
		if deferred.BaseFingerprint != refreshedFingerprint || status.BaseRefreshDeferred != "disk" {
			t.Fatalf("expected the cached base and disk deferral, got %q and %q", deferred.BaseFingerprint, status.BaseRefreshDeferred)
		}
		if err := store.AbortProvisioning(deferred); err != nil {
			t.Fatal(err)
		}
		storageTotal = 160 << 30
		retried := prepareLease()
		status = rt.ResourceStatus(ctx, LeasePool{})
		if retried.BaseFingerprint != retriedFingerprint || status.BaseRefreshDeferred != "" || status.LastBuildError != "" {
			t.Fatalf("expected a fresh base and cleared diagnostics, got %q, deferred=%q error=%q", retried.BaseFingerprint, status.BaseRefreshDeferred, status.LastBuildError)
		}
	})
	drainRecipeRuns := func() {
		for len(building) > 0 {
			<-building
		}
	}
	for index, scenario := range []struct {
		name  string
		stuck []int // graceful stops, counted from one, that use their whole budget
		stops int
		fails bool
	}{
		{"before validation", []int{1}, 3, false},
		{"before publication", []int{2}, 4, false},
		{"in both builds", []int{1, 2}, 2, true},
	} {
		t.Run("builder that does not power off "+scenario.name, func(t *testing.T) {
			clock, stops, guestLogs := now.Add(time.Duration(3+index)*time.Hour), 0, guestLogAttempts
			rt := newRuntime()
			rt.Now = func() time.Time { return clock }
			rt.Sleep = func(ctx context.Context, delay time.Duration) error { clock = clock.Add(delay); return ctx.Err() }
			drainRecipeRuns()
			intercept = func(_ context.Context, command string) (bool, string, error) {
				if !strings.HasPrefix(command, "stop e2e-base-1 ") || strings.Contains(command, "--force") {
					return false, "", nil
				}
				drainRecipeRuns()
				stops++
				if !slices.Contains(scenario.stuck, stops) {
					return false, "", nil
				}
				clock = clock.Add(gracefulStopTimeout)
				return true, "", &CommandError{Name: "incus", ExitCode: 1, Message: "Failed shutting down instance"}
			}
			defer func() { intercept = nil }()
			before, err := rt.eventRecorder().Export()
			if err != nil {
				t.Fatal(err)
			}
			beforeBuilds, beforePublications := builds, publications
			started := clock
			err = rt.RefreshBase(ctx, store, EnvironmentPair)
			if (err != nil) != scenario.fails || stops != scenario.stops || builds-beforeBuilds != 2 ||
				(publications == beforePublications) != scenario.fails {
				t.Fatalf("err=%v stops=%d builds=%d publications=%d", err, stops, builds-beforeBuilds, publications-beforePublications)
			}
			if err != nil && (failureOutcome(err) != "timeout" || strings.Contains(err.Error(), "did not become ready") ||
				!strings.Contains(err.Error(), "base builder power-off did not finish within 1m0s")) {
				t.Fatalf("misleading power-off failure: %v", err)
			}
			// The guest is shutting down, so no time goes to waiting for its agent.
			if guestLogAttempts-guestLogs != len(scenario.stuck) || clock.Sub(started) > time.Duration(len(scenario.stuck))*gracefulStopTimeout+10*time.Second {
				t.Fatalf("waited for a stopping guest: %d log reads, %s", guestLogAttempts-guestLogs, clock.Sub(started))
			}
			after, exportErr := rt.eventRecorder().Export()
			if exportErr != nil {
				t.Fatal(exportErr)
			}
			incidents := slices.DeleteFunc(after.Incidents, func(incident IncidentArtifact) bool {
				return slices.ContainsFunc(before.Incidents, func(old IncidentArtifact) bool { return old.IncidentID == incident.IncidentID })
			})
			if len(incidents) != len(scenario.stuck) {
				t.Fatalf("%d incidents, want one per stuck builder", len(incidents))
			}
			for _, incident := range incidents {
				if !strings.Contains(incident.Diagnostics["readiness"], builderPowerOffPhase) || incident.Diagnostics["boot_qemu_process"] == "" ||
					incident.Diagnostics[builderEventsSection] != builderStopRecords {
					t.Fatalf("incident lost the power-off evidence: %v", incident.Diagnostics)
				}
			}
			rebuilds := 0
			for _, event := range after.Events {
				if event.Kind == "base_builder.rebuild" && !slices.ContainsFunc(before.Events, func(old BrokerEvent) bool { return old.EventID == event.EventID }) {
					rebuilds++
					if !slices.ContainsFunc(incidents, func(incident IncidentArtifact) bool { return incident.IncidentID == event.IncidentID }) || event.Outcome != "timeout" {
						t.Fatalf("rebuild event does not name its incident: %+v", event)
					}
				}
			}
			if rebuilds != 1 {
				t.Fatalf("%d rebuild events, want one", rebuilds)
			}
		})
	}
	// A child process stands for a QEMU whose monitor is dead: Incus ends the VM's stop, and
	// answers reads that need QEMU, only once that process is gone.
	for index, scenario := range []struct {
		name string
		// silent: QEMU was dead before Incus began the stop, so Incus cannot read the VM either.
		silent bool
		// exits: QEMU ends on its own after the force stop used its budget, before the kill.
		exits  bool
		reaped bool
	}{
		{name: "after the stop began"},
		{name: "before the stop began", silent: true},
		{name: "and exits before the kill", exits: true},
		{name: "found by the reaper", reaped: true},
	} {
		t.Run("builder with a dead QEMU monitor "+scenario.name, func(t *testing.T) {
			drainRecipeRuns()
			process := exec.Command("sleep", "600")
			if err := process.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			go func() { _ = process.Wait(); close(exited) }()
			defer func() { _ = process.Process.Kill(); <-exited }()
			// Only a missing kill uses the bound, once.
			giveUp, cancelWait := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancelWait()
			awaitExit := func() {
				select {
				case <-exited:
				case <-giveUp.Done():
				}
			}
			scenarioCPU := "CPU " + scenario.name
			root, pid := testkit.TempDir(t), fmt.Sprint(process.Process.Pid)
			pidFile := filepath.Join(root, "run/incus", project+"_e2e-base-1", "qemu.pid")
			for path, body := range map[string]string{
				filepath.Join(root, "proc", pid, "cmdline"): "qemu-system-x86_64\x00-uuid\x00" + bootSnapshotUUID + "\x00",
				filepath.Join(root, "proc", pid, "stat"):    bootSnapshotStat(pid, "qemu-system-x86", 1),
				filepath.Join(root, "proc/cpuinfo"):         "processor\t: 0\nmodel name\t: " + scenarioCPU + "\n",
				pidFile:                                     pid,
			} {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				testkit.WriteFile(t, path, []byte(body), 0o600)
			}
			clock := now.Add(time.Duration(10+index) * time.Hour)
			rt := newRuntime()
			rt.qemuRoot = root
			rt.Now = func() time.Time { return clock }
			if scenario.reaped {
				validationFault = "tools"
				err := rt.RefreshBase(ctx, store, EnvironmentPair)
				validationFault = ""
				if err == nil {
					t.Fatal("invalid base published")
				}
			}
			// The force stop starts Incus's second wait for QEMU; the kill ends it.
			hung, dead := scenario.reaped, scenario.reaped
			var forced time.Time
			rt.Sleep = func(ctx context.Context, delay time.Duration) error {
				if !forced.IsZero() && clock.Sub(forced) >= forceStopBudget {
					awaitExit()
				}
				clock = clock.Add(delay)
				return ctx.Err()
			}
			bounded := func(ctx context.Context, command string, limit time.Duration) {
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > limit {
					t.Errorf("unbounded call for an unresponsive VM: %s", command)
				}
			}
			intercept = func(callCtx context.Context, command string) (bool, string, error) {
				drainRecipeRuns()
				if dead && scenario.silent && strings.HasPrefix(command, "project list ") {
					awaitExit() // The first command after the kill.
				}
				select {
				case <-exited:
					if dead {
						dead, builderRunning = false, false
					}
				default:
				}
				stop, force := strings.HasPrefix(command, "stop e2e-base-1 "), strings.Contains(command, "--force")
				reads := !stop && (strings.Contains(command, "e2e-base-1") || strings.HasPrefix(command, "list --project "))
				if dead && reads {
					limit := 10 * time.Second
					if strings.HasPrefix(command, "exec ") {
						limit = 25 * time.Second // The guest log read.
					}
					bounded(callCtx, command, limit)
				}
				switch {
				case stop && !force && !hung:
					hung, dead = true, true
					bounded(callCtx, command, gracefulStopTimeout+15*time.Second)
					if scenario.silent {
						clock = clock.Add(gracefulStopTimeout + 15*time.Second)
						return true, "", context.DeadlineExceeded
					}
					clock = clock.Add(gracefulStopTimeout)
					return true, "", &CommandError{Name: "incus", ExitCode: 1, Message: "Failed shutting down instance"}
				case dead && scenario.silent && reads:
					return true, "", context.DeadlineExceeded
				case strings.HasPrefix(command, "config get e2e-base-1 volatile.uuid "):
					if scenario.exits && dead && !forced.IsZero() {
						if err := os.Remove(pidFile); err != nil {
							t.Error(err)
						}
						_ = process.Process.Kill()
						awaitExit()
					}
					return true, bootSnapshotUUID, nil
				case dead && stop && force:
					bounded(callCtx, command, 30*time.Second)
					forced = clock
					return true, "", context.DeadlineExceeded
				case dead && !forced.IsZero() && strings.HasPrefix(command, "operation list "):
					return true, `[{"id":"stopping","class":"task","description":"Stopping instance","status_code":103,"resources":{"instances":["/1.0/instances/e2e-base-1"]}}]`, nil
				case scenario.reaped && strings.HasPrefix(command, "delete e2e-base-1 "):
					if deadline, ok := callCtx.Deadline(); ok && time.Until(deadline) < 2*forceStopBudget {
						t.Errorf("the reaper leaves %s for both stop waits", time.Until(deadline))
					}
				}
				return false, "", nil
			}
			defer func() { intercept = nil }()
			beforeBuilds, beforePublications, beforeDeletions := builds, publications, deletions
			if scenario.reaped {
				if err := rt.ReapImages(context.Background(), store); err != nil {
					t.Fatal(err)
				}
				if registry, err := rt.imageRegistry(); err != nil || registry.Build != nil || deletions != beforeDeletions+1 {
					t.Fatalf("reaper kept the builder: %+v %v", registry.Build, err)
				}
				return
			}
			if err := rt.RefreshBase(context.Background(), store, EnvironmentPair); err != nil {
				t.Fatal(err)
			}
			if builds != beforeBuilds+2 || publications != beforePublications+1 || vmExists {
				t.Fatalf("builds=%d publications=%d builder left=%v", builds-beforeBuilds, publications-beforePublications, vmExists)
			}
			batch, err := rt.eventRecorder().Export()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(batch.Incidents, func(incident IncidentArtifact) bool {
				return strings.Contains(incident.Diagnostics["boot_qemu_process"], scenarioCPU)
			}) {
				t.Fatal("incident lost the QEMU process evidence")
			}
		})
	}
}
