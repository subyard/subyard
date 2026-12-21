package resource

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestExplicitOwnerIPv4(t *testing.T) {
	for _, test := range []struct {
		address string
		want    bool
	}{
		{"203.0.113.10", true}, {"10.20.30.40", true},
		{"0.0.0.0", false}, {"127.0.0.1", false},
		{"169.254.1.1", false}, {"224.0.0.1", false}, {"::1", false},
	} {
		if got := ExplicitOwnerIPv4(netip.MustParseAddr(test.address)); got != test.want {
			t.Fatalf("%s: got %t want %t", test.address, got, test.want)
		}
	}
}

func TestAssessPrepareResultCombinesTrustedMetadataWithValidatedDelta(t *testing.T) {
	registry, actions := testActionRegistry(t)

	assessment, err := registry.AssessPrepareResult(actions, "svc", "destroy", []byte(
		`{"schema":"yard.resource-action-assessment.v1","action":"destroy-purge","changed":true,"consequences":["wipe persistent service data"]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	want := domain.ActionAssessment{
		Action:       "resource.sample.service.destroy-purge",
		Effect:       domain.ActionDestruction,
		Changed:      true,
		Impacts:      []domain.ActionImpact{domain.ImpactPersistentData},
		Recovery:     domain.RecoveryIrreversible,
		Consequences: []string{"wipe persistent service data"},
	}
	if !reflect.DeepEqual(assessment, want) {
		t.Fatalf("assessment = %#v, want %#v", assessment, want)
	}

	assessment.Consequences[0] = "tampered"
	second, err := registry.AssessPrepareResult(actions, "service", "destroy", []byte(
		`{"schema":"yard.resource-action-assessment.v1","action":"destroy","changed":true,"consequences":["remove runtime"]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	if second.Action != "resource.sample.service.destroy" || second.Recovery != domain.RecoveryRecreatable ||
		!reflect.DeepEqual(second.Impacts, []domain.ActionImpact{domain.ImpactYardRuntime}) {
		t.Fatalf("runtime destroy assessment = %#v", second)
	}

	unchanged, err := registry.AssessPrepareResult(actions, "svc", "status", []byte(
		`{"schema":"yard.resource-action-assessment.v1","action":"status","changed":false,"consequences":[]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Action != "resource.sample.service.status" || unchanged.Effect != domain.ActionRead ||
		unchanged.Changed || unchanged.Recovery != domain.RecoveryNotNeeded || len(unchanged.Consequences) != 0 {
		t.Fatalf("unchanged assessment = %#v", unchanged)
	}
}

func TestVerbReadOnlyRequiresEveryDeclaredActionToBeReadOnly(t *testing.T) {
	spec, parseErr := ParseResource("sample", "service", strings.NewReader(`
COMMAND=svc
HANDLER=resources/service/handler.sh
TITLE="Sample service"
ACTION="status status read-only not-needed"
ACTION="read mixed read-only not-needed"
ACTION="write mixed bounded-write not-needed"
ACTION="terminal terminal session not-needed"
ACTION="inspect inspect bounded-write not-needed"
ACTION="up up yard-change reversible"
ACTION="destroy destroy runtime-destruction recreatable"
BRINGUP=up
SHUTDOWN=destroy
`))
	registry, err := BuildRegistry([]ResourceSpec{spec})
	if parseErr != nil {
		err = parseErr
	}
	if err != nil {
		t.Fatal(err)
	}

	if !registry.VerbReadOnly("svc", "status") {
		t.Fatal("status verb was not recognized as read-only")
	}
	for _, verb := range []string{"up", "destroy", "mixed", "inspect", "terminal", "unknown"} {
		if registry.VerbReadOnly("svc", verb) {
			t.Errorf("verb %q was incorrectly recognized as read-only", verb)
		}
	}
	if registry.VerbReadOnly("unknown", "status") {
		t.Fatal("unknown resource was recognized as read-only")
	}
}

func TestAssessPrepareResultRejectsMalformedOrSensitiveOutput(t *testing.T) {
	registry, actions := testActionRegistry(t)
	validPrefix := `{"schema":"yard.resource-action-assessment.v1","action":"destroy","changed":true,"consequences":`
	consequenceList := func(values ...string) string {
		quoted := make([]string, len(values))
		for index, value := range values {
			quoted[index] = fmt.Sprintf("%q", value)
		}
		return validPrefix + "[" + strings.Join(quoted, ",") + "]}"
	}
	manyConsequences := make([]string, 65)
	for index := range manyConsequences {
		manyConsequences[index] = fmt.Sprintf("change %d", index)
	}
	tests := []struct {
		name   string
		output string
	}{
		{name: "empty", output: ""},
		{name: "malformed", output: "{"},
		{name: "wrong schema", output: `{"schema":"other","action":"destroy","changed":true,"consequences":["remove runtime"]}`},
		{name: "missing schema", output: `{"action":"destroy","changed":true,"consequences":["remove runtime"]}`},
		{name: "missing action", output: `{"schema":"yard.resource-action-assessment.v1","changed":true,"consequences":["remove runtime"]}`},
		{name: "missing changed", output: `{"schema":"yard.resource-action-assessment.v1","action":"destroy","consequences":["remove runtime"]}`},
		{name: "missing consequences", output: `{"schema":"yard.resource-action-assessment.v1","action":"destroy","changed":true}`},
		{name: "trailing document", output: consequenceList("remove runtime") + `{}`},
		{name: "trailing garbage", output: consequenceList("remove runtime") + ` trailing`},
		{name: "duplicate field", output: `{"schema":"yard.resource-action-assessment.v1","action":"destroy","action":"status","changed":false,"consequences":[]}`},
		{name: "case variant field", output: `{"Schema":"yard.resource-action-assessment.v1","action":"destroy","changed":false,"consequences":[]}`},
		{name: "case insensitive duplicate field", output: `{"schema":"yard.resource-action-assessment.v1","Schema":"yard.resource-action-assessment.v1","action":"destroy","changed":false,"consequences":[]}`},
		{name: "too many consequences", output: consequenceList(manyConsequences...)},
		{name: "empty consequence", output: consequenceList("")},
		{name: "whitespace consequence", output: consequenceList("  ")},
		{name: "untrimmed consequence", output: consequenceList(" remove runtime ")},
		{name: "long consequence", output: consequenceList(strings.Repeat("a", 513))},
		{name: "control character", output: consequenceList("remove\nruntime")},
		{name: "private key", output: consequenceList("-----BEGIN OPENSSH PRIVATE KEY-----")},
		{name: "named secret", output: consequenceList("api_token=ghp_abcdefghijklmnopqrstuvwxyz0123456789")},
		{name: "github token", output: consequenceList("rotate ghp_abcdefghijklmnopqrstuvwxyz0123456789")},
		{name: "openai token", output: consequenceList("rotate sk-proj-abcdefghijklmnopqrstuvwxyz0123456789")},
		{name: "slack token", output: consequenceList("rotate " + "xox" + "b-fixture")},
		{name: "jwt", output: consequenceList("replace eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature")},
		{name: "opaque token", output: consequenceList("replace Abcdefghijklmnopqrstuvwxyz0123456789")},
		{name: "opaque token beside fingerprint", output: consequenceList("record SHA256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef fingerprint and replace Abcdefghijklmnopqrstuvwxyz0123456789")},
		{name: "opaque token labeled fingerprint", output: consequenceList("record fingerprint Abcdefghijklmnopqrstuvwxyz0123456789")},
		{name: "opaque token prefixed sha256", output: consequenceList("record sha256:Abcdefghijklmnopqrstuvwxyz0123456789")},
		{name: "ssh protected path", output: consequenceList("remove /home/dev/.ssh/id_ed25519")},
		{name: "runtime secret path", output: consequenceList("remove /run/secrets/service-token")},
		{name: "changed mutation without consequence", output: consequenceList()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := registry.AssessPrepareResult(actions, "svc", "destroy", []byte(test.output))
			if !errors.Is(err, ErrResourcePlanInvalid) || ResourceErrorClass(err) != ResourcePlanInvalid {
				t.Fatalf("error = %v, class = %q", err, ResourceErrorClass(err))
			}
		})
	}

	oversized := make([]byte, MaxPrepareOutputBytes+1)
	_, err := registry.AssessPrepareResult(actions, "svc", "destroy", oversized)
	if !errors.Is(err, ErrResourcePlanInvalid) || ResourceErrorClass(err) != ResourcePlanInvalid {
		t.Fatalf("oversized error = %v, class = %q", err, ResourceErrorClass(err))
	}
	_, err = registry.AssessPrepareResult(actions, "svc", "destroy", []byte{'{', 0xff, '}'})
	if !errors.Is(err, ErrResourcePlanInvalid) {
		t.Fatalf("invalid UTF-8 error = %v", err)
	}
}

func TestAssessPrepareResultRejectsHandlerOwnedPolicyMetadata(t *testing.T) {
	registry, actions := testActionRegistry(t)
	for _, field := range []string{
		`"effect":"read"`,
		`"impacts":[]`,
		`"recovery":"not-needed"`,
		`"policy":"never"`,
		`"summary":"safe"`,
	} {
		output := `{"schema":"yard.resource-action-assessment.v1","action":"destroy-purge","changed":true,"consequences":["wipe data"],` + field + `}`
		_, err := registry.AssessPrepareResult(actions, "svc", "destroy", []byte(output))
		if !errors.Is(err, ErrResourcePlanInvalid) {
			t.Fatalf("handler metadata %s: error = %v", field, err)
		}
	}
}

func TestAssessPrepareResultRejectsUnknownOrVerbMismatchedActions(t *testing.T) {
	registry, actions := testActionRegistry(t)
	tests := []struct {
		resource string
		verb     string
		action   string
	}{
		{resource: "unknown", verb: "destroy", action: "destroy"},
		{resource: "svc", verb: "status", action: "destroy"},
		{resource: "svc", verb: "destroy", action: "status"},
		{resource: "svc", verb: "destroy", action: "undeclared"},
	}
	for _, test := range tests {
		output := fmt.Sprintf(`{"schema":"yard.resource-action-assessment.v1","action":%q,"changed":false,"consequences":[]}`, test.action)
		_, err := registry.AssessPrepareResult(actions, test.resource, test.verb, []byte(output))
		if !errors.Is(err, ErrResourceActionUnknown) || ResourceErrorClass(err) != ResourceActionUnknown {
			t.Fatalf("%s/%s/%s: error = %v, class = %q", test.resource, test.verb, test.action, err, ResourceErrorClass(err))
		}
	}
}

func TestAssessPrepareResultAllowsRedactedAndDigestConsequences(t *testing.T) {
	registry, actions := testActionRegistry(t)
	tests := []struct {
		name        string
		consequence string
	}{
		{name: "redacted", consequence: "rotate token [REDACTED]"},
		{name: "sha256", consequence: "record SHA256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef fingerprint"},
		{name: "fingerprint label", consequence: "record fingerprint 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		{name: "checksum label", consequence: "record checksum 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		{name: "digest label", consequence: "record digest 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output := []byte(fmt.Sprintf(
				`{"schema":"yard.resource-action-assessment.v1","action":"destroy","changed":true,"consequences":[%q]}`,
				test.consequence,
			))
			if _, err := registry.AssessPrepareResult(actions, "svc", "destroy", output); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBuildRegistryDerivesTypedActionsAndBoundsLookup(t *testing.T) {
	spec, err := ParseResource("sample", "service", strings.NewReader(`
COMMAND=svc
HANDLER=resources/service/handler.sh
TITLE="Sample service"
ACTION="status status read-only not-needed"
ACTION="terminal shell session not-needed"
ACTION="inspect inspect bounded-write not-needed"
ACTION="up up yard-change reversible"
ACTION="host host host-change reversible"
ACTION="publish publish external-change reversible"
ACTION="authorize authorize security-change reversible"
ACTION="share share shared-workload-change reversible"
ACTION="destroy destroy runtime-destruction recreatable"
ACTION="destroy-purge destroy persistent-data-destruction irreversible"
BRINGUP=up
SHUTDOWN=destroy
`))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := BuildRegistry([]ResourceSpec{spec})
	if err != nil {
		t.Fatal(err)
	}
	definition, ok := registry.Lookup("svc")
	if !ok {
		t.Fatal("resource command is not indexed")
	}
	wantVerbs := []string{"status", "shell", "inspect", "up", "host", "publish", "authorize", "share", "destroy"}
	if !slices.Equal(definition.Verbs, wantVerbs) {
		t.Fatalf("derived verbs = %#v, want %#v", definition.Verbs, wantVerbs)
	}

	wantDefinitions := []domain.ActionDefinition{
		{Action: "resource.sample.service.status", Summary: "Sample service: status", Effect: domain.ActionRead, Recovery: domain.RecoveryNotNeeded},
		{Action: "resource.sample.service.terminal", Summary: "Sample service: terminal", Effect: domain.ActionSession, Recovery: domain.RecoveryNotNeeded},
		{Action: "resource.sample.service.inspect", Summary: "Sample service: inspect", Effect: domain.ActionBoundedWrite, Recovery: domain.RecoveryNotNeeded},
		{Action: "resource.sample.service.up", Summary: "Sample service: up", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactYardRuntime}, Recovery: domain.RecoveryReversible},
		{Action: "resource.sample.service.host", Summary: "Sample service: host", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactHostOS}, Recovery: domain.RecoveryReversible},
		{Action: "resource.sample.service.publish", Summary: "Sample service: publish", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactExternalSystem}, Recovery: domain.RecoveryReversible},
		{Action: "resource.sample.service.authorize", Summary: "Sample service: authorize", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactAccess, domain.ImpactSecurity, domain.ImpactTrust}, Recovery: domain.RecoveryReversible},
		{Action: "resource.sample.service.share", Summary: "Sample service: share", Effect: domain.ActionMutation, Impacts: []domain.ActionImpact{domain.ImpactSharedWorkload}, Recovery: domain.RecoveryReversible},
		{Action: "resource.sample.service.destroy", Summary: "Sample service: destroy", Effect: domain.ActionDestruction, Impacts: []domain.ActionImpact{domain.ImpactYardRuntime}, Recovery: domain.RecoveryRecreatable},
		{Action: "resource.sample.service.destroy-purge", Summary: "Sample service: destroy-purge", Effect: domain.ActionDestruction, Impacts: []domain.ActionImpact{domain.ImpactPersistentData}, Recovery: domain.RecoveryIrreversible},
	}
	if got := registry.ActionDefinitions(); !reflect.DeepEqual(got, wantDefinitions) {
		t.Fatalf("action definitions = %#v, want %#v", got, wantDefinitions)
	}

	for _, localID := range []string{"destroy", "destroy-purge"} {
		qualified, found := registry.LookupAction("svc", "destroy", localID)
		if !found || qualified != domain.ActionID("resource.sample.service."+localID) {
			t.Fatalf("lookup %q = %q, %t", localID, qualified, found)
		}
	}
	if _, found := registry.LookupAction("svc", "status", "destroy"); found {
		t.Fatal("verb-mismatched action was reachable")
	}
	if _, found := registry.LookupAction("unknown", "destroy", "destroy"); found {
		t.Fatal("action was reachable through an unknown resource")
	}

	definitions := registry.ActionDefinitions()
	definitions[0].Action = "tampered"
	if got := registry.ActionDefinitions()[0].Action; got != "resource.sample.service.status" {
		t.Fatalf("action definition mutation leaked into registry: %q", got)
	}
	definitions[6].Impacts[0] = domain.ImpactPersistentData
	if got := registry.ActionDefinitions()[6].Impacts[0]; got != domain.ImpactAccess {
		t.Fatalf("action impacts mutation leaked into registry: %q", got)
	}
}

func TestBuildRegistryDerivesOwnedProxyContract(t *testing.T) {
	spec, err := ParseResource("sample", "dashboard", strings.NewReader(`
COMMAND=dashboard
HANDLER=resources/dashboard/handler.sh
TITLE="Sample dashboard"
PROXY="sample-dashboard SAMPLE_ADVERTISE_HOST SAMPLE_HOST_PORT tcp:127.0.0.1:9119 owner-metadata-v1 tailscale-only"
ACTION="up up security-change reversible"
ACTION="status status read-only not-needed"
ACTION="down down security-change reversible"
BRINGUP=up
SHUTDOWN=down
`))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := BuildRegistry([]ResourceSpec{spec})
	if err != nil {
		t.Fatal(err)
	}
	want := []ProxyContract{{
		Profile: "sample", Resource: "dashboard", Device: "sample-dashboard",
		AdvertiseHostSetting: "SAMPLE_ADVERTISE_HOST", HostPortSetting: "SAMPLE_HOST_PORT",
		Connect: "tcp:127.0.0.1:9119", AddressPolicy: ProxyAddressTailscaleOnly,
		OwnershipMetadata: true,
	}}
	if got := registry.ProxyContracts([]string{"sample"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("proxy contracts = %#v, want %#v", got, want)
	}
	if got := registry.ProxyContracts([]string{"other"}); len(got) != 0 {
		t.Fatalf("inactive profile proxy contracts = %#v", got)
	}
	if got := registry.ProxyContracts(nil); len(got) != 0 {
		t.Fatalf("empty active profile set enabled proxy contracts = %#v", got)
	}
	device := map[string]string{
		"type": "proxy", "listen": "tcp:100.64.1.20:19119",
		"connect": "tcp:127.0.0.1:9119", "bind": "host",
	}
	if got := want[0].OwnershipKey(); got != "user.subyard.resource.sample-dashboard" {
		t.Fatalf("proxy ownership key = %q", got)
	}
	if got := want[0].OwnershipValue(device); got != "v1:d839b683e89c7f8706a2e0131fe0c5fd421031a09781e01b0ffede6239c54f26" {
		t.Fatalf("proxy ownership value = %q", got)
	}
}

func TestResourcePublicUDPContractIsValidatedGenerically(t *testing.T) {
	for _, test := range []struct {
		profile, name, record string
		valid                 bool
	}{
		{"sample", "relay", "sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE udp:guest:41999 owner-metadata-v1 owner-ipv4-udp", true},
		{"sample", "relay", "sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE tcp:guest:22 owner-metadata-v1 owner-ipv4-tcp", true},
		{"sample", "relay", "sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE tcp:guest:host-port owner-metadata-v1 owner-ipv4-tcp", true},
		{"sample", "relay", "sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE udp:guest:host-port owner-metadata-v1 owner-ipv4-udp", true},
		{"sample", "relay", "sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE udp:guest:22 owner-metadata-v1 owner-ipv4-tcp", false},
		{"sample", "relay", "sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE tcp:guest:022 owner-metadata-v1 owner-ipv4-tcp", false},
		{"other", "relay", "other-relay OTHER_IPV4 OTHER_PORT OTHER_INTERFACE udp:guest:51821 owner-metadata-v1 owner-ipv4-udp", true},
		{"sample", "relay", "../relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE udp:guest:41999 owner-metadata-v1 owner-ipv4-udp", false},
		{"sample", "relay", "sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE udp:guest:0 owner-metadata-v1 owner-ipv4-udp", false},
		{"sample", "relay", "sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE udp:guest:041999 owner-metadata-v1 owner-ipv4-udp", false},
		{"sample", "relay", "sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE udp:guest:41999 owner-ipv4-udp", false},
		{"sample", "relay", "sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE tcp:127.0.0.1:41999 owner-metadata-v1 owner-ipv4-udp", false},
	} {
		spec, err := ParseResource(test.profile, test.name, strings.NewReader(fmt.Sprintf(`
HANDLER=resources/%s/handler.sh
TITLE="VPN"
PROXY=%q
ACTION="up up security-change reversible"
ACTION="down down security-change reversible"
`, test.name, test.record)))
		var registry Registry
		if err == nil {
			registry, err = BuildRegistry([]ResourceSpec{spec})
		}
		if test.valid && err != nil || !test.valid && err == nil {
			t.Fatalf("record %q valid=%t: %v", test.record, test.valid, err)
		}
		if test.valid {
			contract := registry.ProxyContracts([]string{test.profile})[0]
			if !contract.IsOwnerIPv4Ingress() || contract.OwnerInterfaceSetting == "" || !contract.OwnershipMetadata {
				t.Fatalf("unexpected UDP contract: %+v", contract)
			}
			if _, port, valid := contract.GuestEndpoint(42000); !valid || port < 1 {
				t.Fatalf("invalid guest UDP port: %+v", contract)
			}
		}
	}
	spec, err := ParseResource("sample", "relay", strings.NewReader(`
HANDLER=resources/relay/handler.sh
TITLE="Relay"
PROXY="sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE udp:guest:41999 owner-metadata-v1 owner-ipv4-udp"
BOOTSTRAP=profile
ACTION="up up public-ingress-change reversible"
ACTION="down down public-ingress-change reversible"
`))
	if err == nil {
		_, err = BuildRegistry([]ResourceSpec{spec})
	}
	if err == nil {
		t.Fatal("public UDP ingress accepted profile bootstrap that could nest the yard lock")
	}
}

func TestPublicIngressLifecycleRequiresExactMutation(t *testing.T) {
	for _, test := range []struct{ name, up, down string }{
		{"exact", "public-ingress-change reversible", "runtime-destruction reversible"},
		{"session-up", "session not-needed", "public-ingress-change reversible"},
		{"external-down", "public-ingress-change reversible", "external-change reversible"},
		{"read-only-up", "read-only not-needed", "public-ingress-change reversible"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := ParseResource("sample", "relay", strings.NewReader(`
COMMAND=relay
HANDLER=resources/relay/handler.sh
TITLE="Relay"
PROXY="sample-relay SAMPLE_IPV4 SAMPLE_PORT SAMPLE_INTERFACE tcp:guest:22 owner-metadata-v1 owner-ipv4-tcp"
ACTION="up up `+test.up+`"
ACTION="down down `+test.down+`"
ACTION="status status read-only not-needed"
BRINGUP=up
SHUTDOWN=down
`))
			if test.name == "exact" {
				if err != nil {
					t.Fatalf("exact ingress lifecycle rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "public ingress bring-up and shutdown must be mutations without external-system impact") {
				t.Fatalf("non-exact ingress lifecycle accepted: %v", err)
			}
		})
	}
}

func TestBuildRegistryDerivesExplicitDashboardContract(t *testing.T) {
	spec, err := ParseResource("sample", "dashboard", strings.NewReader(`
COMMAND=dashboard
HANDLER=resources/dashboard/handler.sh
TITLE="Sample dashboard"
DASHBOARD="http SAMPLE_ADVERTISE_HOST SAMPLE_HOST_PORT /ui/"
ACTION="up up security-change reversible"
ACTION="down down security-change reversible"
`))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := BuildRegistry([]ResourceSpec{spec})
	if err != nil {
		t.Fatal(err)
	}
	definition, ok := registry.Lookup("dashboard")
	if !ok || definition.Dashboard == nil {
		t.Fatalf("dashboard metadata missing: %#v", definition)
	}
	want := DashboardContract{
		Scheme: "http", HostSetting: "SAMPLE_ADVERTISE_HOST",
		PortSetting: "SAMPLE_HOST_PORT", Path: "/ui/",
	}
	if got := *definition.Dashboard; !reflect.DeepEqual(got, want) {
		t.Fatalf("dashboard = %#v, want %#v", got, want)
	}
}

func TestLoadRejectsInvalidDashboardContract(t *testing.T) {
	for _, record := range []string{
		"http HOST PORT",
		"ftp HOST PORT /",
		"http bad-name PORT /",
		"http HOST bad-port /",
		"http HOST PORT relative",
		"http HOST PORT //authority",
	} {
		t.Run(strings.ReplaceAll(record, " ", "_"), func(t *testing.T) {
			_, parseErr := ParseResource("sample", "dashboard", strings.NewReader(fmt.Sprintf(`
COMMAND=dashboard
HANDLER=resources/dashboard/handler.sh
TITLE="Sample dashboard"
DASHBOARD=%q
ACTION="up up security-change reversible"
ACTION="down down security-change reversible"
`, record)))
			if parseErr == nil {
				t.Fatalf("invalid DASHBOARD record %q was accepted", record)
			}
		})
	}
}

func TestLoadRejectsInvalidOwnedProxyContract(t *testing.T) {
	tests := []string{
		"too-few HOST PORT",
		"device HOST PORT tcp:127.0.0.1:9119",
		"../device HOST PORT tcp:127.0.0.1:9119 tailscale-only",
		"device bad-name PORT tcp:127.0.0.1:9119 tailscale-only",
		"device HOST bad-port tcp:127.0.0.1:9119 tailscale-only",
		"device HOST PORT tcp:0.0.0.0:9119 tailscale-only",
		"device HOST PORT tcp:127.0.0.1:0 tailscale-only",
		"device HOST PORT udp:127.0.0.1:9119 tailscale-only",
		"device HOST PORT tcp:127.0.0.1:9119 unknown-mode",
		"device HOST PORT tcp:127.0.0.1:9119 owner-metadata-v1 extra",
		"device HOST PORT tcp:127.0.0.1:9119 owner-metadata-v1 owner-metadata-v1",
		"device HOST PORT tcp:127.0.0.1:9119 tailscale-only loopback-or-tailscale",
		"device HOST PORT tcp:127.0.0.1:9119 owner-metadata-v1 tailscale-only extra",
	}
	for _, record := range tests {
		t.Run(strings.ReplaceAll(record, " ", "_"), func(t *testing.T) {
			_, parseErr := ParseResource("sample", "dashboard", strings.NewReader(fmt.Sprintf(`
COMMAND=dashboard
HANDLER=resources/dashboard/handler.sh
TITLE="Sample dashboard"
PROXY=%q
ACTION="up up security-change reversible"
ACTION="down down security-change reversible"
`, record)))
			if parseErr == nil {
				t.Fatalf("invalid PROXY record %q was accepted", record)
			}
		})
	}
}

func TestLoadRejectsInvalidActionDescriptors(t *testing.T) {
	tests := []struct {
		name   string
		record string
	}{
		{name: "legacy verbs", record: "VERBS=up down\nACTION=\"up up yard-change reversible\"\nACTION=\"down down yard-change reversible\""},
		{name: "missing action", record: ""},
		{name: "malformed action", record: "ACTION=\"up up yard-change\""},
		{name: "invalid local ID", record: "ACTION=\"../up up yard-change reversible\""},
		{name: "invalid public verb", record: "ACTION=\"up ../up yard-change reversible\""},
		{name: "duplicate local ID", record: "ACTION=\"same up yard-change reversible\"\nACTION=\"same down yard-change reversible\""},
		{name: "duplicate identical record", record: "ACTION=\"same up yard-change reversible\"\nACTION=\"same up yard-change reversible\""},
		{name: "unknown class", record: "ACTION=\"up up invisible reversible\""},
		{name: "unknown recovery", record: "ACTION=\"up up yard-change repaired\""},
		{name: "read recovery contradiction", record: "ACTION=\"up up read-only reversible\""},
		{name: "mutation recovery contradiction", record: "ACTION=\"up up yard-change not-needed\""},
		{name: "missing bringup", record: "ACTION=\"down down yard-change reversible\""},
		{name: "missing shutdown", record: "ACTION=\"up up yard-change reversible\""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, parseErr := ParseResource("sample", "service", strings.NewReader("HANDLER=resources/service/handler.sh\nTITLE=Sample\n"+test.record+"\n"))
			if parseErr == nil {
				t.Fatal("invalid descriptor was accepted")
			}
		})
	}
}

func TestLoadIndexesSyntheticResource(t *testing.T) {
	root := testkit.TempDir(t)
	writeTestResource(t, root, "sample", "service", `
COMMAND=svc
HANDLER=resources/service/handler.sh
TITLE="Sample service"
ACTION="status status read-only not-needed"
ACTION="up up yard-change reversible"
ACTION="down down host-change reversible"
`)
	registry, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	definitions := registry.Definitions()
	if len(definitions) != 1 {
		t.Fatalf("synthetic resource count = %d, want 1", len(definitions))
	}
	definition := definitions[0]
	if byCommand, ok := registry.Lookup("svc"); !ok || byCommand.HandlerPath() != definition.HandlerPath() {
		t.Fatalf("resource command is not indexed: %s", definition.Command)
	}
	if byName, ok := registry.Lookup("service"); !ok || byName.HandlerPath() != definition.HandlerPath() {
		t.Fatalf("resource name and command differ: %s", definition.Name)
	}
}

func TestLoadRejectsHandlerThroughEscapingIntermediateSymlink(t *testing.T) {
	root := t.TempDir()
	resources := filepath.Join(root, "config", "profiles", "profile", "resources")
	if err := os.MkdirAll(resources, 0o700); err != nil {
		t.Fatal(err)
	}
	external := t.TempDir()
	if err := os.WriteFile(filepath.Join(external, "handler.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(resources, "service")); err != nil {
		t.Fatal(err)
	}
	content := "COMMAND=svc\nHANDLER=resources/service/handler.sh\nTITLE=Service\nACTION=\"up up yard-change reversible\"\nACTION=\"down down yard-change reversible\"\n"
	if err := os.WriteFile(filepath.Join(resources, "service.res"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Load(root); err == nil {
		t.Fatal("handler escaping through an intermediate symlink was accepted")
	}
}

func TestLoadAllowsHandlerThroughInProfileIntermediateSymlink(t *testing.T) {
	root := t.TempDir()
	resources := filepath.Join(root, "config", "profiles", "profile", "resources")
	actualDirectory := filepath.Join(resources, "actual-service")
	if err := os.MkdirAll(actualDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	actualHandler := filepath.Join(actualDirectory, "handler.sh")
	if err := os.WriteFile(actualHandler, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("actual-service", filepath.Join(resources, "service")); err != nil {
		t.Fatal(err)
	}
	content := "COMMAND=svc\nHANDLER=resources/service/handler.sh\nTITLE=Service\nACTION=\"up up yard-change reversible\"\nACTION=\"down down yard-change reversible\"\n"
	if err := os.WriteFile(filepath.Join(resources, "service.res"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	registry, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	definition, ok := registry.Lookup("svc")
	if !ok || definition.HandlerPath() != actualHandler {
		t.Fatalf("resolved handler = %q, found %t; want %q", definition.HandlerPath(), ok, actualHandler)
	}
}

func TestLoadRejectsInvalidFinalHandler(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T, string)
	}{
		{
			name: "hardlink",
			setup: func(t *testing.T, handler string) {
				t.Helper()
				actual := filepath.Join(filepath.Dir(handler), "actual.sh")
				testkit.WriteFile(t, actual, []byte("#!/bin/sh\nexit 0\n"), 0o700)
				if err := os.Link(actual, handler); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink",
			setup: func(t *testing.T, handler string) {
				t.Helper()
				actual := filepath.Join(filepath.Dir(handler), "actual.sh")
				if err := os.WriteFile(actual, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("actual.sh", handler); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "directory",
			setup: func(t *testing.T, handler string) {
				t.Helper()
				if err := os.Mkdir(handler, 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "non executable",
			setup: func(t *testing.T, handler string) {
				t.Helper()
				if err := os.WriteFile(handler, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			resources := filepath.Join(root, "config", "profiles", "profile", "resources")
			directory := filepath.Join(resources, "service")
			if err := os.MkdirAll(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			test.setup(t, filepath.Join(directory, "handler.sh"))
			content := "COMMAND=svc\nHANDLER=resources/service/handler.sh\nTITLE=Service\nACTION=\"up up yard-change reversible\"\nACTION=\"down down yard-change reversible\"\n"
			if err := os.WriteFile(filepath.Join(resources, "service.res"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}

			if _, err := Load(root); err == nil {
				t.Fatal("invalid final handler was accepted")
			}
		})
	}
}

func TestEndpointDefaultsAndProfileBootstrap(t *testing.T) {
	spec, parseErr := ParseResource("sample", "service", strings.NewReader(`
COMMAND=svc
HANDLER=resources/service/handler.sh
TITLE="Sample service"
PROXY="sample-proxy SAMPLE_HOST SAMPLE_PORT tcp:127.0.0.1:9119 tailscale-only"
ENDPOINT_DEFAULTS="tailscale-self 6768"
BOOTSTRAP=profile
ACTION="up up bootstrap-change recreatable"
ACTION="down down host-change reversible"
`))
	registry, err := BuildRegistry([]ResourceSpec{spec})
	if parseErr != nil {
		err = parseErr
	}
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	definition, ok := registry.Lookup("svc")
	if !ok || definition.Endpoint == nil || definition.Endpoint.HostMode != "tailscale-self" ||
		definition.Endpoint.PreferredPort != 6768 || !definition.Bootstrap {
		t.Fatalf("definition = %#v, found=%v", definition, ok)
	}
}

func TestEndpointMetadataValidation(t *testing.T) {
	for _, metadata := range []string{
		`ENDPOINT_DEFAULTS="unknown 6768"`,
		`ENDPOINT_DEFAULTS="tailscale-self 0"`,
		`ENDPOINT_DEFAULTS="tailscale-self 65536"`,
		`ENDPOINT_DEFAULTS="tailscale-self 6768 required"`,
		`BOOTSTRAP=yard`,
	} {
		t.Run(metadata, func(t *testing.T) {
			_, parseErr := ParseResource("sample", "service", strings.NewReader(`
COMMAND=svc
HANDLER=resources/service/handler.sh
TITLE="Sample service"
PROXY="sample-proxy SAMPLE_HOST SAMPLE_PORT tcp:127.0.0.1:9119 tailscale-only"
`+metadata+`
ACTION="up up host-change recreatable"
ACTION="down down host-change reversible"
`))
			if parseErr == nil {
				t.Fatalf("invalid endpoint metadata was accepted: %s", metadata)
			}
		})
	}
}

func TestEndpointMetadataRequiresProxy(t *testing.T) {
	_, parseErr := ParseResource("sample", "service", strings.NewReader(`
COMMAND=svc
HANDLER=resources/service/handler.sh
TITLE="Sample service"
ENDPOINT_DEFAULTS="tailscale-self 6768"
ACTION="up up host-change recreatable"
ACTION="down down host-change reversible"
`))
	if parseErr == nil {
		t.Fatal("endpoint defaults without proxy were accepted")
	}
}

func TestProfileBootstrapRequiresConservativeBringUpAssessment(t *testing.T) {
	_, parseErr := ParseResource("sample", "service", strings.NewReader(`
COMMAND=svc
HANDLER=resources/service/handler.sh
TITLE="Sample service"
PROXY="sample-proxy SAMPLE_HOST SAMPLE_PORT tcp:127.0.0.1:9119 tailscale-only"
BOOTSTRAP=profile
ACTION="up up host-change recreatable"
ACTION="down down host-change reversible"
`))
	if parseErr == nil {
		t.Fatal("profile bootstrap with narrow bring-up assessment was accepted")
	}
}

func writeTestResource(t *testing.T, root, profile, name, descriptor string) {
	t.Helper()
	directory := filepath.Join(root, "config", "profiles", profile, "resources")
	if err := os.MkdirAll(filepath.Join(directory, name), 0o700); err != nil {
		t.Fatal(err)
	}
	handler := filepath.Join(directory, name, "handler.sh")
	testkit.WriteFile(t, handler, []byte("#!/bin/sh\nexit 0\n"), 0o700)
	testkit.WriteFile(t, filepath.Join(directory, name+".res"), []byte(strings.TrimSpace(descriptor)+"\n"), 0o600)
}

func testActionRegistry(t *testing.T) (Registry, *domain.ActionRegistry) {
	t.Helper()
	spec, err := ParseResource("sample", "service", strings.NewReader(`
COMMAND=svc
HANDLER=resources/service/handler.sh
TITLE="Sample service"
ACTION="status status read-only not-needed"
ACTION="up up yard-change reversible"
ACTION="down down yard-change reversible"
ACTION="destroy destroy runtime-destruction recreatable"
ACTION="destroy-purge destroy persistent-data-destruction irreversible"
BRINGUP=up
SHUTDOWN=down
`))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := BuildRegistry([]ResourceSpec{spec})
	if err != nil {
		t.Fatal(err)
	}
	actions, err := domain.NewActionRegistry(registry.ActionDefinitions())
	if err != nil {
		t.Fatal(err)
	}
	return registry, actions
}

func TestManagementContractKeepsNativeApplicationMetadataBounded(t *testing.T) {
	valid := "SampleVPN SAMPLE_IPV4 SAMPLE_ADMIN_PORT sample"
	contract, err := parseManagementContract(valid, "synthetic.res")
	if err != nil || contract.Application != "SampleVPN" || contract.User != "sample" {
		t.Fatalf("contract=%+v err=%v", contract, err)
	}
	spec, parseErr := ParseResource("sample", "relay", strings.NewReader(`
HANDLER=resources/relay/handler.sh
TITLE="Sample relay"
MANAGEMENT="SampleVPN SAMPLE_IPV4 SAMPLE_ADMIN_PORT sample"
ACTION="up up public-ingress-change reversible"
ACTION="down down public-ingress-change reversible"
`))
	registry, err := BuildRegistry([]ResourceSpec{spec})
	if parseErr != nil {
		err = parseErr
	}
	if err != nil {
		t.Fatal(err)
	}
	definition := registry.Definitions()[0]
	if !reflect.DeepEqual(definition.Management, contract) {
		t.Fatalf("loaded metadata=%+v", definition.Management)
	}
	definition.Management.Application = "changed"
	if registry.Definitions()[0].Management.Application != "SampleVPN" {
		t.Fatal("management metadata aliases registry storage")
	}
	for _, record := range []string{"SampleVPN SAMPLE_IPV4 SAMPLE_ADMIN_PORT", "SampleVPN SAMPLE_IPV4 SAMPLE_ADMIN_PORT sample extra", "https://sample SAMPLE_IPV4 SAMPLE_ADMIN_PORT sample", "SampleVPN sample SAMPLE_ADMIN_PORT sample", "SampleVPN SAMPLE_IPV4 SAMPLE_ADMIN_PORT -user", "ghp_secret SAMPLE_IPV4 SAMPLE_ADMIN_PORT sample"} {
		if _, err := parseManagementContract(record, "synthetic.res"); err == nil {
			t.Fatalf("unsafe metadata accepted: %q", record)
		}
	}
}

func TestControllerSessionDeclarationRequiresOnlySessionActions(t *testing.T) {
	for _, test := range []struct {
		record string
		valid  bool
	}{
		{"", true}, {"CONTROLLER_SESSION=view", true}, {"CONTROLLER_SESSION=status", false},
		{"CONTROLLER_SESSION=missing", false}, {`CONTROLLER_SESSION="view view"`, false},
		{"CONTROLLER_SESSION=mixed", false},
	} {
		t.Run(test.record, func(t *testing.T) {
			spec, parseErr := ParseResource("sample", "service", strings.NewReader(`
COMMAND=demo
HANDLER=resources/service/handler.sh
TITLE="Sample viewer"
ACTION="status status read-only not-needed"
ACTION="view view session not-needed"
ACTION="mixed-session mixed session not-needed"
ACTION="mixed-write mixed bounded-write not-needed"
BRINGUP=status
SHUTDOWN=status
`+test.record))
			registry, err := BuildRegistry([]ResourceSpec{spec})
			if parseErr != nil {
				err = parseErr
			}
			if !test.valid {
				if err == nil {
					t.Fatal("invalid controller session accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			definition := registry.Definitions()[0]
			want := domain.RemoteOnOwner
			if test.record != "" {
				want = domain.RemoteOnController
			}
			if definition.RemotePolicy("view") != want || definition.RemotePolicy("status") != domain.RemoteOnOwner {
				t.Fatal("incorrect per-verb routing")
			}
		})
	}
}
