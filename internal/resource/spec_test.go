package resource

import (
	"strings"
	"testing"
)

func TestBuildRegistryChecksCollisionsWithoutHandlers(t *testing.T) {
	descriptor := "HANDLER=missing.sh\nTITLE=Synthetic\nACTION=up up yard-change reversible\nACTION=down down yard-change reversible\n"
	one, err := ParseResource("one", "synthetic", strings.NewReader(descriptor))
	if err != nil {
		t.Fatal(err)
	}
	two, err := ParseResource("two", "other", strings.NewReader("COMMAND=synthetic\n"+descriptor))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := BuildRegistry([]ResourceSpec{one})
	if err != nil {
		t.Fatal(err)
	}
	definition, ok := registry.Lookup("synthetic")
	if !ok || definition.HandlerPath() != "" {
		t.Fatal("semantic registry created handler binding")
	}
	definition.Verbs[0] = "changed"
	if registry.Definitions()[0].Verbs[0] != "up" {
		t.Fatal("registry aliases consumer metadata")
	}
	if _, err := BuildRegistry([]ResourceSpec{one, two}); err == nil {
		t.Fatal("command collision accepted")
	}
	if _, err := BuildRegistry([]ResourceSpec{{}}); err == nil {
		t.Fatal("zero resource accepted")
	}
	if _, err := ParseResource("one", "synthetic", strings.NewReader(strings.ReplaceAll(descriptor, "missing.sh", "../escape"))); err == nil {
		t.Fatal("escaping handler accepted by parser")
	}
}

func TestResourceContextEnvironmentIsExplicitAndProtected(t *testing.T) {
	base := "HANDLER=missing.sh\nTITLE=Synthetic\nACTION=up up yard-change reversible\nACTION=down down yard-change reversible\n"
	for _, names := range []string{"FIXTURE_RUN FIXTURE_DATA", ""} {
		spec, err := ParseResource("one", "synthetic", strings.NewReader(base+"CONTEXT_ENV="+names+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		definition := cloneDefinition(spec.definition)
		if len(definition.ContextEnvironment) != len(strings.Fields(names)) {
			t.Fatal("context declaration lost")
		}
		if len(definition.ContextEnvironment) != 0 {
			definition.ContextEnvironment[0] = "MUTATED"
			if cloneDefinition(spec.definition).ContextEnvironment[0] != "FIXTURE_RUN" {
				t.Fatal("context declaration aliases registry")
			}
		}
	}
	for _, names := range []string{"FIXTURE FIXTURE", "bad-name", "1FIXTURE", "PATH", "HOME", "IFS", "BASH_ENV",
		"LD_PRELOAD", "PYTHONPATH", "SSH_AUTH_SOCK", "SUBYARD_RESOURCE_SESSION_TRANSPORT", "SUBYARD_CONFIG_HOME",
		"SUBYARD_ENGINE_CONTEXT", "INCUS_PROJECT", "YARD_INSTANCE_NAME", strings.Repeat("A", 65),
		"A B C D E F G H I J K L M N O P Q"} {
		if _, err := ParseResource("one", "synthetic", strings.NewReader(base+"CONTEXT_ENV="+names+"\n")); err == nil {
			t.Errorf("unsafe context declaration accepted: %q", names)
		}
	}
}

func TestResourceClientDescription(t *testing.T) {
	base := `COMMAND=demo
HANDLER=missing.sh
TITLE=Synthetic
ACTION="up up yard-change reversible"
ACTION="down down runtime-destruction recreatable"
ACTION="sync sync bounded-write not-needed"
ACTION="pair pair external-change reversible"
ACTION="list keys read-only not-needed"
ACTION="add keys security-change reversible"
ACTION="view view session not-needed"
`
	proxy := "PROXY=\"demo-server DEMO_HOST DEMO_PORT tcp:127.0.0.1:6768 owner-metadata-v1 loopback-or-tailscale\"\n"
	ingress := "PROXY=\"demo-server DEMO_HOST DEMO_PORT DEMO_INTERFACE tcp:guest:22 owner-metadata-v1 owner-ipv4-tcp\"\n"
	parse := func(records string) (Definition, error) {
		spec, err := ParseResource("one", "synthetic", strings.NewReader(base+records))
		return cloneDefinition(spec.definition), err
	}
	for records, verbs := range map[string]string{"": "up down", "PLAN_VERBS=none\n": "", "PLAN_VERBS=\"sync down\"\n": "sync down"} {
		if definition, err := parse(records); err != nil || strings.Join(definition.PlanVerbs, " ") != verbs {
			t.Errorf("%q: plan verbs %q, %v", records, definition.PlanVerbs, err)
		}
	}
	definition, err := parse(proxy + "YARD_KINDS=\"container vm\"\nCLIENT=pairing-link\n")
	if err != nil || len(definition.Kinds) != 2 || definition.Client == nil || definition.Client.Kind != ClientPairingLink {
		t.Fatalf("pairing link client: %+v, %v", definition, err)
	}
	definition, err = parse(proxy + "PLAN_VERBS=\"up pair\"\nCLIENT=\"pairing-link pair\"\n")
	if err != nil || strings.Join(definition.PlanVerbs, " ") != "up pair" || *definition.Client != (ClientContract{Kind: ClientPairingLink, Verb: "pair"}) {
		t.Fatalf("pairing link verb: %+v, %v", definition, err)
	}
	if definition, err = parse("CLIENT=\"ssh-machine 32\"\n"); err != nil || *definition.Client != (ClientContract{Kind: ClientSSHMachine, NameLimit: 32}) {
		t.Fatalf("SSH machine client: %+v, %v", definition.Client, err)
	}
	for _, records := range []string{
		"PLAN_VERBS=\n", "PLAN_VERBS=other\n", "PLAN_VERBS=\"up up\"\n", "PLAN_VERBS=pair\n", "PLAN_VERBS=keys\n", "PLAN_VERBS=view\n", "PLAN_VERBS=\"up none\"\n",
		"YARD_KINDS=\n", "YARD_KINDS=host\n", "YARD_KINDS=\"vm vm\"\n",
		"CLIENT=\n", "CLIENT=other\n", "CLIENT=pairing-link\n", ingress + "CLIENT=pairing-link\n", "CLIENT=ssh-machine\n",
		// Only the link verb may have external-system impact, and it needs a plan.
		proxy + "PLAN_VERBS=\"up pair\"\nCLIENT=pairing-link\n", proxy + "PLAN_VERBS=\"up pair\"\nCLIENT=\"pairing-link up\"\n",
		proxy + "CLIENT=\"pairing-link pair\"\n", proxy + "PLAN_VERBS=up\nCLIENT=\"pairing-link pair\"\n",
		proxy + "CLIENT=\"pairing-link other\"\n", proxy + "CLIENT=\"pairing-link up down\"\n", "PLAN_VERBS=pair\nCLIENT=\"pairing-link pair\"\n",
		"CLIENT=\"ssh-machine 0\"\n", "CLIENT=\"ssh-machine 65\"\n", "CLIENT=\"ssh-machine 032\"\n", "CLIENT=\"ssh-machine 32 {host}\"\n",
	} {
		if _, err := parse(records); err == nil {
			t.Errorf("invalid client description accepted: %q", records)
		}
	}
	public := strings.ReplaceAll(strings.ReplaceAll(base, "yard-change reversible", "public-ingress-change reversible"), "runtime-destruction recreatable", "public-ingress-change reversible")
	for records, valid := range map[string]bool{"PLAN_VERBS=\"up down\"\n": true, "PLAN_VERBS=up\n": false, "PLAN_VERBS=none\n": false} {
		if _, err := ParseResource("one", "synthetic", strings.NewReader(public+ingress+records)); (err == nil) != valid {
			t.Errorf("public ingress with %q: %v", records, err)
		}
	}
}
