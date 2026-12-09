package reconcileruntime

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/testkit"
)

// A synthetic service and client profile: the client's SERVICE_ROUTES selects
// the service's read-only route registry, and only selecting yards mount it.
func TestInstanceProbeMountsDeclaredServiceRoutes(t *testing.T) {
	repository := testkit.TempDir(t)
	if err := os.MkdirAll(filepath.Join(repository, "config", "profiles", "client"), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(repository, "config", "profiles", "client", "profile.conf"),
		[]byte("SERVICE_ROUTES=\"pool\"\n"), 0o644)
	bin := testkit.TempDir(t)
	testkit.WriteFile(t, filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o700)
	route := map[string]string{"type": "disk", "source": "/data/pool/routes", "path": "/var/lib/subyard/pool-routes", "readonly": "true"}
	incus := &testkit.Incus{
		ServerInfo: ports.ServerInfo{Environment: "incus"},
		Reconcile: ports.ReconcileState{
			InstanceFound: true, VolumeFound: true,
			Instance: ports.InstanceInfo{
				Status: "Running", Config: map[string]string{},
				LocalConfig: map[string]string{"security.nesting": "true"},
				LocalDevices: map[string]map[string]string{
					"srv": {"source": "yard-srv", "path": "/srv", "pool": "default"},
				},
			},
		},
	}
	runtime := Runtime{Incus: incus, HostDeviceRoot: testkit.TempDir(t), RepositoryRoot: repository,
		Profiles:    []profile.Definition{{Name: "service", InfrastructureService: &profile.InfrastructureService{ID: "pool", RouteRoot: "pool/routes"}}},
		Environment: []string{"PATH=" + bin, "ENVIRONMENT_PROFILES=client"},
		Yard:        domain.Context{YardKind: domain.YardContainer, Paths: domain.RuntimePaths{DataHome: "/data"}},
	}
	routes, err := runtime.serviceRouteMounts()
	if err != nil || len(routes) != 1 || routes["subyard-pool-routes"]["source"] != route["source"] {
		t.Fatalf("declared routes = %v, %v", routes, err)
	}
	assertStageConverged(t, runtime, false, "missing declared route")
	incus.Reconcile.Instance.LocalDevices["subyard-pool-routes"] = route
	assertStageConverged(t, runtime, true, "declared route")
	route["path"] = "/run/subyard/pool-routes"
	assertStageConverged(t, runtime, false, "boot-hidden route mount")
	route["path"] = "/var/lib/subyard/pool-routes"

	// A yard that no longer selects the client keeps the route until the
	// instance stage removes it; another operator disk is not a route.
	runtime.Environment = []string{"PATH=" + bin, "ENVIRONMENT_PROFILES="}
	assertStageConverged(t, runtime, false, "undeclared route remains")
	if removed, err := runtime.RouteMountsRemoved(context.Background()); err != nil || !slices.Equal(removed, []string{"subyard-pool-routes"}) {
		t.Fatalf("removed routes = %v, %v", removed, err)
	}
	route["source"] = "/elsewhere/routes"
	assertStageConverged(t, runtime, true, "foreign disk named like a route")

	runtime.Environment = []string{"PATH=" + bin, "ENVIRONMENT_PROFILES=client"}
	runtime.Profiles = nil
	if _, err := runtime.serviceRouteMounts(); err == nil || !strings.Contains(err.Error(), "unknown infrastructure service pool") {
		t.Fatalf("an unknown service was accepted: %v", err)
	}
	if converged, err := runtime.CheckStage(context.Background(), ports.ReconcileStageInstance); converged || err == nil {
		t.Fatalf("unknown service route: converged=%v err=%v", converged, err)
	}
}
