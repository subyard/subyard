package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerapi"
	"github.com/Subyard/Subyard/internal/rpc"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/yardstate"
)

const resourceListActions = `ACTION="down down runtime-destruction recreatable"
ACTION="sync sync bounded-write not-needed"
ACTION="status status read-only not-needed"
`

// resourceListFixture has one resource for each kind of answer: machine and
// server are selected, boot and plain are not, and network cannot run here for
// two reasons at once.
func resourceListFixture(t *testing.T) (*cliFixture, *rpcHandler, *testkit.Incus, string) {
	t.Helper()
	fixture := newFixture(t)
	proxy := func(name string) string {
		return `PROXY="` + name + ` ` + strings.ToUpper(name) + `_HOST ` + strings.ToUpper(name) + `_PORT tcp:127.0.0.1:6768 owner-metadata-v1 loopback-or-tailscale"` + "\n"
	}
	up := "ACTION=\"up up yard-change reversible\"\n"
	for name, records := range map[string]string{
		"machine": up + "PLAN_VERBS=\"up sync down\"\nYARD_KINDS=container\nCLIENT=\"ssh-machine 32\"\nREADINESS=v1\n",
		"server":  up + proxy("server") + "CLIENT=pairing-link\n",
		"boot":    "ACTION=\"up up bootstrap-change recreatable\"\n" + proxy("boot") + "BOOTSTRAP=profile\n",
		"plain":   up,
		"network": up + "YARD_KINDS=vm\n",
	} {
		directory := "config/profiles/" + name + "/"
		fixture.Write(directory+"resources/"+name+".res", "HANDLER=handler.sh\nTITLE=\"The "+name+"\"\n"+resourceListActions+records, 0o600)
		fixture.Write(directory+"handler.sh", "#!/bin/sh\necho guest-secret\necho guest-secret >&2\n[ \"$1\" = is-up ] || exit 9\n. \"$SUBYARD_REPOSITORY_ROOT/is-up\"\n", 0o700)
	}
	fixture.Write("config/profiles/network/profile.conf", "PROVISION_SCOPE=dedicated\n", 0o600)
	fixture.Write("is-up", "exit 0\n", 0o600)
	fixture.Write(configsync.HostIDPath(fixture.ConfigHome), "Owner-Host\n", 0o600)
	id := writeTestYardID(t, fixture.ConfigHome, "default")
	if err := os.MkdirAll(fixture.DataHome, 0o700); err != nil {
		t.Fatal(err)
	}
	incus := lifecycleIncus()
	program := fixture.New(Options{Incus: incus, Stdout: io.Discard, Stderr: io.Discard})
	program.yardStateRefresh = func(string) bool { return true }
	loaded, err := program.loadContext("default")
	if err != nil {
		t.Fatal(err)
	}
	loaded.Environment["ENVIRONMENT_PROFILES"] = "machine server"
	handler := &rpcHandler{cli: program, loaded: loaded}
	t.Cleanup(handler.closePlans)
	return fixture, handler, incus, id
}

func setInstance(incus *testkit.Incus, status, uuid string) {
	instance := incus.Instances["subyard/yard"]
	instance.Status, instance.Config["volatile.uuid"] = status, uuid
	incus.Instances["subyard/yard"] = instance
}

func listedResources(t *testing.T, handler *rpcHandler) (ownerapi.ResourceList, map[string]ownerapi.Resource) {
	t.Helper()
	list, err := handler.resourceList(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(list)
	if err != nil || strings.Contains(string(payload), "guest-secret") {
		t.Fatalf("the list carries text of a handler: %s, %v", payload, err)
	}
	byName := map[string]ownerapi.Resource{}
	for _, entry := range list.Resources {
		byName[entry.Name] = entry
	}
	return list, byName
}

func TestResourceListShowsEveryAppAndOnlyPlannableVerbs(t *testing.T) {
	_, handler, incus, _ := resourceListFixture(t)
	setInstance(incus, "Running", "uuid-1")
	list, byName := listedResources(t, handler)
	if len(list.Resources) != 5 || !list.Running || list.YardName != "default" {
		t.Fatalf("list=%+v", list)
	}
	for name, want := range map[string]struct {
		selected  bool
		state     string
		plannable []string
	}{
		"machine": {true, "up", []string{"up", "sync", "down"}},
		"server":  {true, "up", []string{"down", "up"}},
		"boot":    {false, "", []string{"up"}},
		"plain":   {false, "", []string{}},
		"network": {false, "", []string{}},
	} {
		entry := byName[name]
		if entry.Selected != want.selected || entry.State != want.state || !slices.Equal(entry.Plannable, want.plannable) || entry.Title != "The "+name {
			t.Errorf("%s: %+v", name, entry)
		}
		// Whatever a plan needs besides, operation.plan accepts each listed form.
		for _, verb := range entry.Plannable {
			if _, fault := planRepair(handler, name+"-"+verb, &rpc.Repair{Command: name, Arguments: []string{verb}}); fault != nil && fault.Code != rpc.CodePlanFailed {
				t.Errorf("%s %s: operation.plan refuses the listed form: %v", name, verb, fault)
			}
		}
	}
	if _, fault := planRepair(handler, "server-sync", &rpc.Repair{Command: "server", Arguments: []string{"sync"}}); fault == nil || fault.Code != rpc.CodeInteractiveOrPayloadCommand {
		t.Errorf("unlisted verb: %v", fault)
	}
	var codes []string
	for _, refusal := range byName["network"].Unsupported {
		if refusal.Text == "" {
			t.Errorf("%s has no text", refusal.Code)
		}
		codes = append(codes, refusal.Code)
	}
	if !slices.Equal(codes, []string{"yard-kind", "dedicated-role-required"}) {
		t.Errorf("unsupported=%v", codes)
	}
	// A selected app that cannot run here offers nothing and is not probed.
	handler.loaded.Context.YardKind = domain.YardVM
	if _, byName = listedResources(t, handler); len(byName["machine"].Unsupported) != 1 || byName["machine"].State != "" || len(byName["machine"].Plannable) != 0 {
		t.Errorf("machine in a VM: %+v", byName["machine"])
	}
}

func TestResourceListState(t *testing.T) {
	fixture, handler, incus, id := resourceListFixture(t)
	state := func(want string) {
		t.Helper()
		if _, byName := listedResources(t, handler); byName["machine"].State != want {
			t.Fatalf("state %q, want %q", byName["machine"].State, want)
		}
	}
	state("unknown") // The fixture's yard is stopped.
	setInstance(incus, "Running", "uuid-1")
	state("up")
	fixture.Write("is-up", "exit 1\n", 0o600)
	state("down")
	store := yardstate.Store{Root: filepath.Join(fixture.DataHome, yardstate.Directory)}
	if err := store.Write(id, yardstate.Snapshot{Schema: yardstate.Schema, ObservedAt: time.Now(),
		Inputs:  yardstate.Inputs{Engine: Version, Boot: yardstate.BootID(), Instance: "uuid-1", Running: true, Change: store.Change(id)},
		Records: []yardstate.Record{{Source: "resource/machine.machine", State: yardstate.StateAbsent}}}); err != nil {
		t.Fatal(err)
	}
	state("absent")
	// The record of an earlier instance says nothing about this one.
	setInstance(incus, "Running", "uuid-2")
	state("down")
	setInstance(incus, "Running", "uuid-1")
	fixture.Write("is-up", "exit 0\n", 0o600)
	state("up")
	fixture.Write("is-up", "exec sleep 10\n", 0o600)
	state("unknown")
}

func TestResourceListClientData(t *testing.T) {
	fixture, handler, _, _ := resourceListFixture(t)
	for hostID, want := range map[string]string{
		"Owner-Host": "owner-host-default", strings.Repeat("h", 24): strings.Repeat("h", 24) + "-default", strings.Repeat("h", 25): "", "host:one": "",
	} {
		fixture.Write(configsync.HostIDPath(fixture.ConfigHome), hostID+"\n", 0o600)
		if _, byName := listedResources(t, handler); byName["machine"].Client == nil || byName["machine"].Client.Kind != "ssh-machine" || byName["machine"].Client.Name != want {
			t.Errorf("host %s: client=%+v", hostID, byName["machine"].Client)
		}
	}
	for _, test := range []struct{ host, port, route string }{
		{"100.64.0.10", "6768", "tailscale"}, {"127.0.0.1", "6768", "loopback"},
		{"", "", ""}, {"100.64.0.10", "", ""}, {"100.64.0.10", "0", ""}, {"0.0.0.0", "6768", ""}, {"owner.example", "6768", ""},
	} {
		handler.loaded.Environment["SERVER_HOST"], handler.loaded.Environment["SERVER_PORT"] = test.host, test.port
		_, byName := listedResources(t, handler)
		client := byName["server"].Client
		if client == nil || client.Kind != "pairing-link" || (client.Endpoint != nil) != (test.route != "") ||
			client.Endpoint != nil && *client.Endpoint != (ownerapi.ResourceEndpoint{Host: test.host, Port: 6768, Route: test.route}) {
			t.Errorf("%+v: client=%+v", test, client)
		}
	}
	if _, byName := listedResources(t, handler); byName["plain"].Client != nil {
		t.Error("a resource without a client contract has client data")
	}
}

func TestResourceListRefusals(t *testing.T) {
	_, handler, incus, _ := resourceListFixture(t)
	if value, fault := rpcCall(handler, rpc.MethodResourceList, "list", struct{}{}); fault != nil || len(value.(ownerapi.ResourceList).Resources) != 5 {
		t.Fatalf("list=%+v, %v", value, fault)
	}
	if _, fault := rpcCall(handler, rpc.MethodResourceList, "params", map[string]any{"yard": "other"}); fault == nil || fault.Code != rpc.CodeInvalidParams {
		t.Fatalf("unknown params: %v", fault)
	}
	delete(incus.Instances, "subyard/yard")
	if list, _ := listedResources(t, handler); list.Running {
		t.Fatal("a yard without an instance runs")
	}
	incus.Err = errors.New("fixture outage")
	if _, fault := rpcCall(handler, rpc.MethodResourceList, "outage", struct{}{}); fault == nil || fault.Code != rpc.CodeIncusDisconnected {
		t.Fatalf("outage: %v", fault)
	}
	handler.loaded.Context.AccessKind = domain.AccessRemote
	if _, fault := rpcCall(handler, rpc.MethodResourceList, "remote", struct{}{}); fault == nil || fault.Code != rpc.CodeRemoteOwnerRequired {
		t.Fatalf("remote: %v", fault)
	}
}
