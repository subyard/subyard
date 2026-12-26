package resources

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

type ingressLock struct{}

func (ingressLock) Acquire(context.Context) (func(), error) { return func() {}, nil }

type ingressHost struct {
	yardnetwork.Host
	snapshot yardnetwork.Snapshot
}

func (host *ingressHost) ReadPolicy(context.Context) (yardnetwork.StoredPolicy, error) {
	return yardnetwork.StoredPolicy{Policy: yardnetwork.Policy{Schema: yardnetwork.SchemaVersion}}, nil
}

func (host *ingressHost) InspectNetwork(context.Context, []yardnetwork.Yard) (yardnetwork.Snapshot, error) {
	content, err := json.Marshal(host.snapshot)
	if err != nil {
		return yardnetwork.Snapshot{}, err
	}
	var snapshot yardnetwork.Snapshot
	err = json.Unmarshal(content, &snapshot)
	return snapshot, err
}

// shutdownFixture is the shutdown of one resource whose handler is script.
func shutdownFixture(t *testing.T, root, script string) (*Service, Action) {
	t.Helper()
	directory := filepath.Join(root, "config/profiles/fixture/resources/demo")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(root, "config/profiles/fixture/profile.conf"), []byte("PROFILE_NAME=fixture\n"), 0o600)
	testkit.WriteFile(t, directory+".res", []byte("COMMAND=demo\nHANDLER=resources/demo/handler.sh\nTITLE=Fixture resource\nACTION=\"run run host-change reversible\"\nACTION=\"purge purge persistent-data-destruction irreversible\"\nBRINGUP=run\nSHUTDOWN=purge\n"), 0o600)
	testkit.WriteFile(t, filepath.Join(directory, "handler.sh"), []byte(script), 0o700)
	registry, err := resource.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	actions, err := application.NewCoreActionRegistry()
	if err == nil {
		actions, err = actions.With(registry.ActionDefinitions())
	}
	if err != nil {
		t.Fatal(err)
	}
	definition, ok := registry.Lookup("demo")
	if !ok {
		t.Fatal("fixture resource unavailable")
	}
	return &Service{Registry: registry, Actions: actions, Processes: hostruntime.Processes{}, WorkingDirectory: root,
		CommandContext: func(config.Loaded) map[string]string { return map[string]string{} },
		HandlerContext: func(string) map[string]string { return map[string]string{"SUBYARD_REPOSITORY_ROOT": root} },
		OwnerBarrier:   func(context.Context, config.Loaded) (*os.File, func(), error) { return nil, func() {}, nil },
	}, Action{Definition: definition, Local: "purge"}
}

func TestResourceIngressCleanupFitsOneNetworkRestart(t *testing.T) {
	_, stop := yardnetwork.NetworkPowerTimeouts("stop")
	_, start := yardnetwork.NetworkPowerTimeouts("start")
	// Observation, policy writes and the host guards need time beyond the two waits.
	if ingressCleanupBudget < stop+start+30*time.Second {
		t.Fatalf("cleanup budget %s cannot fit a clean stop (%s) and start (%s)", ingressCleanupBudget, stop, start)
	}
}

func TestResourceShutdownProbeWaitsForReadOnlyGuestAssessment(t *testing.T) {
	root := testkit.TempDir(t)
	applyLog := filepath.Join(root, "resource-apply.log")
	service, action := shutdownFixture(t, root, `#!/bin/sh
set -eu
[ "${SUBYARD_RESOURCE_MODE:-}" = prepare ] || exit 70
counter="$SUBYARD_REPOSITORY_ROOT/shutdown-probe"
if [ ! -e "$counter" ]; then
  : >"$counter"
  exit 1
fi
printf '{"schema":"yard.resource-action-assessment.v1","action":"purge","changed":false,"consequences":[]}\n'
`)
	if err := (&Ingress{}).probeShutdown(context.Background(), service, action); err != nil {
		t.Fatalf("shutdown probe did not recover after guest became ready: %v", err)
	}
	if _, err := os.Stat(applyLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only retry reached mutation: %v", err)
	}
}

func TestResourceShutdownProbeRetainsBoundedFailureHistory(t *testing.T) {
	for _, stop := range []string{"deadline", "cancelled"} {
		t.Run(stop, func(t *testing.T) {
			root := testkit.TempDir(t)
			applyLog := filepath.Join(root, "resource-apply.log")
			service, action := shutdownFixture(t, root, `#!/bin/sh
set -eu
[ "${SUBYARD_RESOURCE_MODE:-}" = prepare ] || exit 70
counter="$SUBYARD_REPOSITORY_ROOT/shutdown-attempts"
if [ ! -e "$counter" ]; then
  printf 'attempt\n' >"$counter"
  printf 'synthetic-private-output\n'
  printf 'synthetic-private-error: prepare timed out or was cancelled\n' >&2
  exit 1
fi
printf 'attempt\n' >>"$counter"
: >"$SUBYARD_REPOSITORY_ROOT/shutdown-blocked"
exec sleep 60
`)
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			started := time.Now()
			done := make(chan error, 1)
			go func() { done <- (&Ingress{}).probeShutdown(ctx, service, action) }()
			if stop == "cancelled" {
				deadline := time.Now().Add(4 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(filepath.Join(root, "shutdown-blocked")); err == nil {
						cancel()
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			var err error
			select {
			case err = <-done:
			case <-time.After(9 * time.Second):
				t.Fatal("shutdown verification did not respect parent cancellation")
			}
			elapsed := time.Since(started).Milliseconds()
			want := context.DeadlineExceeded
			lastClass, stopClass := "prepare_timeout", "parent_deadline"
			if stop == "cancelled" {
				want, lastClass, stopClass = context.Canceled, "prepare_cancelled", "parent_cancelled"
			}
			if !errors.Is(err, want) {
				t.Fatalf("shutdown verification lost parent outcome: %v", err)
			}
			message := err.Error()
			for _, fragment := range []string{"attempts=2", "budget_ms=300000", "first_failure=plan_invalid",
				"last_outcome=" + lastClass, "stop=" + stopClass} {
				if !strings.Contains(message, fragment) {
					t.Errorf("shutdown failure missing %q: %s", fragment, message)
				}
			}
			if strings.Contains(message, "synthetic-private") || len(message) > 512 {
				t.Errorf("shutdown diagnostic exposed or exceeded bounded metadata: %s", message)
			}
			measurement := regexp.MustCompile(`elapsed_ms=([0-9]+) first_attempt_ms=([0-9]+) last_attempt_ms=([0-9]+)`).FindStringSubmatch(message)
			if len(measurement) != 4 {
				t.Errorf("shutdown failure lacks measured durations: %s", message)
			} else {
				reported, _ := strconv.ParseInt(measurement[1], 10, 64)
				if reported < elapsed-1000 || reported > elapsed+1000 {
					t.Errorf("reported elapsed %d differs from measured %d", reported, elapsed)
				}
			}
			if attempts := readAttempts(t, root); attempts != "attempt\nattempt\n" {
				t.Errorf("parent cancellation started another attempt: %q", attempts)
			}
			if _, err := os.Stat(applyLog); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("read-only shutdown verification reached mutation: %v", err)
			}
		})
	}
}

func TestResourceShutdownProbeTerminalRefusalsHideHandlerContents(t *testing.T) {
	for _, test := range []struct {
		name, script, outcome string
		cause                 error
	}{
		{"usage", "printf 'synthetic-private-error\\n' >&2\nexit 2\n", "usage_invalid", resource.ErrResourceUsageInvalid},
		{"assessment", "printf 'synthetic-private-output\\n'\n", "assessment_invalid", resource.ErrResourcePlanInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := testkit.TempDir(t)
			applyLog := filepath.Join(root, "resource-apply.log")
			service, action := shutdownFixture(t, root, "#!/bin/sh\n"+test.script)
			err := (&Ingress{}).probeShutdown(context.Background(), service, action)
			if !errors.Is(err, test.cause) {
				t.Fatalf("shutdown refusal lost native classification: %v", err)
			}
			message := err.Error()
			if !strings.Contains(message, "attempts=1") || !strings.Contains(message, "last_outcome="+test.outcome) ||
				!strings.Contains(message, "stop=refused") || strings.Contains(message, "synthetic-private") {
				t.Fatalf("shutdown refusal metadata is missing or exposed handler contents: %s", message)
			}
			if _, err := os.Stat(applyLog); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("shutdown refusal reached mutation: %v", err)
			}
		})
	}
}

func TestResourceShutdownProbeRejectsRemainingRuntime(t *testing.T) {
	root := testkit.TempDir(t)
	service, action := shutdownFixture(t, root, `#!/bin/sh
set -eu
printf '{"schema":"yard.resource-action-assessment.v1","action":"purge","changed":true,"consequences":["fixture remains enabled"]}\n'
`)
	if err := (&Ingress{}).probeShutdown(context.Background(), service, action); err == nil || !strings.Contains(err.Error(), "did not converge") {
		t.Fatalf("remaining enabled resource passed shutdown verification: %v", err)
	}
}

func TestResourceIngressClearsOnlySelectedVerifiedUDPRoute(t *testing.T) {
	yard := yardnetwork.Yard{Name: "private", Project: "subyard-private", Instance: "yard-private", Network: "incusbr0"}
	device := func(port string) map[string]string {
		return map[string]string{"type": "proxy", "listen": "udp:10.20.30.40:" + port,
			"connect": "udp:10.80.0.10:41999", "bind": "host", "nat": "true"}
	}
	selected, other := device("42000"), device("42001")
	marker := resource.ProxyContract{}
	instance := ports.InstanceInfo{Type: domain.YardVM, Status: "Running",
		LocalDevices: map[string]map[string]string{"selected": maps.Clone(selected), "other": maps.Clone(other)},
		Devices: map[string]map[string]string{"selected": maps.Clone(selected), "other": maps.Clone(other),
			"eth0": {"type": "nic", "ipv4.address": "10.80.0.10"}},
		LocalConfig: map[string]string{"user.subyard.resource.selected": marker.OwnershipValue(selected),
			"user.subyard.resource.other": marker.OwnershipValue(other)}}
	host := &ingressHost{snapshot: yardnetwork.Snapshot{Yards: []yardnetwork.ObservedYard{{
		Yard: yard, InstanceFound: true, InstanceInfo: instance,
	}}}}
	var cleared []netip.AddrPort
	service := &yardnetwork.Service{Host: host, Lock: ingressLock{},
		ClearStaleUDP: func(_ context.Context, endpoint netip.AddrPort) error {
			cleared = append(cleared, endpoint)
			return nil
		}}
	ingress := &Ingress{Network: service, Preview: yardnetwork.IngressPreview{Target: yard, Protocol: "udp"},
		Address: "10.20.30.40", Port: 42000}
	if err := ingress.clearStaleUDP(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cleared) != 1 || cleared[0] != netip.MustParseAddrPort("10.20.30.40:42000") {
		t.Fatalf("cleanup escaped selected endpoint: %v", cleared)
	}
	cleared = nil
	ingress.Port = 42002
	if err := ingress.clearStaleUDP(context.Background()); err == nil || !strings.Contains(err.Error(), "not found") || len(cleared) != 0 {
		t.Fatalf("missing selected endpoint passed recovery: cleaned=%v err=%v", cleared, err)
	}
	for _, invalid := range []struct {
		address string
		port    int
	}{{"owner", 42000}, {"0.0.0.0", 42000}, {"10.20.30.40", 0}, {"10.20.30.40", 65536}} {
		ingress.Address, ingress.Port = invalid.address, invalid.port
		if err := ingress.clearStaleUDP(context.Background()); err == nil || err.Error() != "public UDP resource endpoint is invalid" || len(cleared) != 0 {
			t.Fatalf("endpoint %+v passed recovery: cleaned=%v err=%v", invalid, cleared, err)
		}
	}
	ingress.Address, ingress.Port = "10.20.30.40", 42000
	host.snapshot.Yards[0].InstanceInfo.Devices["other"]["nat"] = "false"
	if err := ingress.clearStaleUDP(context.Background()); err == nil || len(cleared) != 0 {
		t.Fatalf("drifted owned route passed recovery: cleaned=%v err=%v", cleared, err)
	}
	host.snapshot.Yards[0].InstanceInfo.Devices["other"]["nat"] = "true"
	failure := errors.New("cleanup failed")
	service.ClearStaleUDP = func(context.Context, netip.AddrPort) error { return failure }
	if err := ingress.clearStaleUDP(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("cleanup failure did not block activation: %v", err)
	}
	service.ClearStaleUDP = nil
	if err := ingress.clearStaleUDP(context.Background()); err == nil || err.Error() != "public UDP conntrack cleaner is unavailable" {
		t.Fatalf("missing cleaner did not block activation: %v", err)
	}
}

func TestResourceIngressNoOpUpHasNoUDPRecoveryEffect(t *testing.T) {
	ingress := &Ingress{Up: true}
	assessment := domain.ActionAssessment{Changed: false}
	got := ingress.Augment(assessment)
	if got.Changed || len(got.Consequences) != 0 {
		t.Fatalf("no-op up unexpectedly requested UDP cleanup: %+v", got)
	}
}

func TestTCPIngressSkipsUDPRecoveryAndDescribesExactACL(t *testing.T) {
	contract := resource.ProxyContract{AddressPolicy: resource.ProxyAddressOwnerIPv4TCP, Connect: "tcp:guest:22"}
	ingress := &Ingress{Up: true, Contract: contract, Network: &yardnetwork.Service{},
		Preview: yardnetwork.IngressPreview{Protocol: "tcp", GuestPort: 22, Target: yardnetwork.Yard{Name: "private"}, After: yardnetwork.Plan{Changed: true}}}
	if err := ingress.clearStaleUDP(context.Background()); err != nil {
		t.Fatalf("TCP used UDP cleaner: %v", err)
	}
	assessment := ingress.Augment(domain.ActionAssessment{Changed: true})
	if len(assessment.Consequences) != 1 || !strings.Contains(assessment.Consequences[0], "TCP/22") {
		t.Fatalf("wrong transport confirmation: %v", assessment.Consequences)
	}
}

func TestOrphanClosureResolvesDynamicPortFromOwnedDevice(t *testing.T) {
	for _, protocol := range []string{"udp", "tcp"} {
		contract := resource.ProxyContract{AddressPolicy: resource.ProxyAddressPolicy("owner-ipv4-" + protocol), Connect: protocol + ":guest:host-port"}
		device := map[string]string{"type": "proxy", "listen": protocol + ":10.20.30.40:42000", "connect": protocol + ":10.80.0.10:42000", "bind": "host", "nat": "true"}
		if !validOrphanPublicIngressDevice(device, contract) {
			t.Fatalf("valid %s closure refused", protocol)
		}
		device["connect"] = protocol + ":10.80.0.10:42001"
		if validOrphanPublicIngressDevice(device, contract) {
			t.Fatalf("wrong %s guest port accepted", protocol)
		}
	}
}

func TestOrphanIngressPlanClosesOnlyDeselectedOwnedRoute(t *testing.T) {
	yard := yardnetwork.Yard{Name: "private", Project: "subyard-private", Instance: "yard-private", Network: "incusbr0"}
	contract := resource.ProxyContract{Profile: "sample", Resource: "relay", Device: "sample-relay",
		Connect: "udp:guest:41999", AddressPolicy: resource.ProxyAddressOwnerIPv4UDP, OwnershipMetadata: true}
	definitions := []resource.Definition{{Profile: "sample", Name: "relay", Command: "relay", Shutdown: "down", Proxy: &contract}}
	device := map[string]string{"type": "proxy", "listen": "udp:10.20.30.40:42000",
		"connect": "udp:10.80.0.10:41999", "bind": "host", "nat": "true"}
	instance := ports.InstanceInfo{Type: domain.YardVM,
		LocalDevices: map[string]map[string]string{contract.Device: device},
		Devices:      map[string]map[string]string{contract.Device: device},
		LocalConfig:  map[string]string{contract.OwnershipKey(): contract.OwnershipValue(device)}}
	plan, err := planOrphanIngress(yard, &instance, nil, "", definitions)
	if err != nil || plan == nil || len(plan.Entries) != 1 || plan.Entries[0].Contract != contract {
		t.Fatalf("owned route was not planned for closure: %+v, %v", plan, err)
	}
	if got := plan.Consequences(); len(got) != 2 || !strings.Contains(got[0], contract.Device) {
		t.Fatalf("public route closure consequence = %v", got)
	}
	if selected, err := planOrphanIngress(yard, &instance, []string{"sample"}, "sample", definitions); err != nil || selected != nil {
		t.Fatalf("selected route was treated as orphan: %+v, %v", selected, err)
	}
	instance.LocalConfig[contract.OwnershipKey()] = "foreign"
	if _, err := planOrphanIngress(yard, &instance, nil, "", definitions); err == nil {
		t.Fatal("foreign device ownership was accepted")
	}
	instance.LocalConfig[contract.OwnershipKey()] = contract.OwnershipValue(device)
	device["nat"] = "false"
	instance.LocalConfig[contract.OwnershipKey()] = contract.OwnershipValue(device)
	if _, err := planOrphanIngress(yard, &instance, nil, "", definitions); err == nil {
		t.Fatal("nonconforming proxy with matching metadata was accepted")
	}
	device["nat"] = "true"
	instance.LocalConfig[contract.OwnershipKey()] = contract.OwnershipValue(device)
	delete(instance.LocalDevices, contract.Device)
	if _, err := planOrphanIngress(yard, &instance, nil, "", definitions); err == nil {
		t.Fatal("inherited route was accepted")
	}
	delete(instance.LocalConfig, contract.OwnershipKey())
	if _, err := planOrphanIngress(yard, &instance, nil, "", definitions); err == nil || !strings.HasSuffix(err.Error(), "is inherited or unowned") {
		t.Fatalf("unowned route was accepted: %v", err)
	}
	delete(instance.Devices, contract.Device)
	instance.LocalConfig[contract.OwnershipKey()] = "v1:pending:" + strings.Repeat("a", 64)
	pending, err := planOrphanIngress(yard, &instance, nil, "", definitions)
	if err != nil || pending == nil || len(pending.Entries[0].device) != 0 {
		t.Fatalf("pending marker could not be closed: %+v, %v", pending, err)
	}
}

func TestOrphanIngressRejectsUnsafeDeclaredShutdown(t *testing.T) {
	definition := resource.Definition{Profile: "sample", Name: "relay", Command: "relay", Shutdown: "down"}
	for _, test := range []struct {
		name       string
		assessment domain.ActionAssessment
		allowed    bool
	}{
		{"reversible closure", domain.ActionAssessment{Action: "resource.sample.relay.down", Effect: domain.ActionMutation,
			Changed: true, Recovery: domain.RecoveryReversible, Impacts: []domain.ActionImpact{domain.ImpactHostNetwork}}, true},
		{"read-only no-op", domain.ActionAssessment{Action: "resource.sample.relay.down", Effect: domain.ActionRead,
			Recovery: domain.RecoveryNotNeeded}, true},
		{"destructive", domain.ActionAssessment{Action: "resource.sample.relay.down", Effect: domain.ActionDestruction,
			Changed: true, Recovery: domain.RecoveryIrreversible}, false},
		{"persistent data", domain.ActionAssessment{Action: "resource.sample.relay.down", Effect: domain.ActionMutation,
			Changed: true, Recovery: domain.RecoveryReversible, Impacts: []domain.ActionImpact{domain.ImpactPersistentData}}, false},
		{"nonreversible", domain.ActionAssessment{Action: "resource.sample.relay.down", Effect: domain.ActionMutation,
			Changed: true, Recovery: domain.RecoveryRecreatable}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := CheckShutdown(definition, test.assessment); (err == nil) != test.allowed {
				t.Fatalf("shutdown policy allowed=%v, want=%v: %v", err == nil, test.allowed, err)
			}
		})
	}
}

func readAttempts(t *testing.T, root string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, "shutdown-attempts"))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}
