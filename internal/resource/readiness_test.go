package resource

import (
	"reflect"
	"strings"
	"testing"
)

func readinessDefinition(t *testing.T, record string) Definition {
	t.Helper()
	spec, err := ParseResource("one", "synthetic", strings.NewReader(
		"COMMAND=demo\nHANDLER=missing.sh\nTITLE=Synthetic\nACTION=up up yard-change reversible\nACTION=down down yard-change reversible\nACTION=sync sync bounded-write not-needed\n"+record))
	if err != nil {
		t.Fatal(err)
	}
	return cloneDefinition(spec.definition)
}

func TestResourceReadinessDeclaration(t *testing.T) {
	if readinessDefinition(t, "").Readiness != "" || readinessDefinition(t, "READINESS=v1\n").Readiness != ReadinessV1 {
		t.Fatal("readiness declaration not parsed")
	}
	base := "HANDLER=missing.sh\nTITLE=Synthetic\nACTION=up up yard-change reversible\nACTION=down down yard-change reversible\n"
	for _, record := range []string{"READINESS=\n", "READINESS=v2\n", "READINESS=yes\n", "READINESS=v1\nREADINESS=v1\n"} {
		if _, err := ParseResource("one", "synthetic", strings.NewReader(base+record)); err == nil {
			t.Errorf("invalid readiness declaration accepted: %q", record)
		}
	}
}

func TestDecodeReadiness(t *testing.T) {
	definition := readinessDefinition(t, "READINESS=v1\n")
	ready, err := definition.DecodeReadiness([]byte(`{"state":"ready"}` + "\n"))
	if err != nil || ready.State != "ready" || ready.Findings != nil || ready.List() != nil {
		t.Fatalf("ready response: %+v %v", ready, err)
	}
	if absent, err := definition.DecodeReadiness([]byte(`{"state":"absent"}`)); err != nil || absent.State != "absent" || absent.List() != nil {
		t.Fatalf("absent response: %+v %v", absent, err)
	}
	one, err := definition.DecodeReadiness([]byte(`{"state":"drift","findings":[{"id":"core","reason":"Core is stopped","repair":"init"}]}`))
	if err != nil || one.State != "drift" || !reflect.DeepEqual(one.List(), []ReadinessFinding{{"core", "Core is stopped", "init"}}) {
		t.Fatalf("single finding: %+v %v", one, err)
	}
	drift, err := definition.DecodeReadiness([]byte(`{"state":"drift","findings":[
		{"id":"timer","reason":"Discovery timer is inactive","repair":"demo up"},
		{"id":"hook","reason":"Project hook is stale","repair":"migrate"},
		{"id":"timer","reason":"Discovery timer is inactive","repair":"demo up"},
		{"id":"registration","reason":"Registration is incomplete","repair":"demo sync"}]}`))
	want := []ReadinessFinding{
		{"hook", "Project hook is stale", "migrate"},
		{"registration", "Registration is incomplete", "demo sync"},
		{"timer", "Discovery timer is inactive", "demo up"},
	}
	if err != nil || drift.State != "drift" || !reflect.DeepEqual(drift.List(), want) {
		t.Fatalf("findings not sorted and deduplicated: %+v %v", drift.List(), err)
	}
	if drift.Findings.Error() != "hook: Project hook is stale; repair: migrate; registration: Registration is incomplete; repair: demo sync; timer: Discovery timer is inactive; repair: demo up" {
		t.Fatalf("collected findings: %v", drift.Findings)
	}

	many := make([]string, 17)
	for index := range many {
		many[index] = `{"id":"f` + string(rune('a'+index)) + `","reason":"Reason","repair":"init"}`
	}
	finding := func(id, reason, repair string) string {
		return `{"state":"drift","findings":[{"id":"` + id + `","reason":"` + reason + `","repair":"` + repair + `"}]}`
	}
	for name, output := range map[string]string{
		"malformed":         `{"state":`,
		"trailing":          `{"state":"ready"} {}`,
		"unknown field":     `{"state":"ready","extra":1}`,
		"unknown state":     `{"state":"starting"}`,
		"ready findings":    `{"state":"ready","findings":[]}`,
		"absent findings":   `{"state":"absent","findings":[]}`,
		"drift no findings": `{"state":"drift","findings":[]}`,
		"too many":          `{"state":"drift","findings":[` + strings.Join(many, ",") + `]}`,
		"bad id":            finding("Bad", "Reason", "init"),
		"bad reason":        finding("a", "Reason with $(command)", "init"),
		"other command":     finding("a", "Reason", "other up"),
		"undeclared verb":   finding("a", "Reason", "demo restart"),
		"conflicting id":    `{"state":"drift","findings":[{"id":"a","reason":"R","repair":"init"},{"id":"a","reason":"S","repair":"init"}]}`,
		"case variant key":  `{"State":"ready"}`,
		"null findings":     `{"state":"drift","findings":null}`,
		"oversized":         `{"state":"ready"}` + strings.Repeat(" ", ReadinessOutputLimit),
	} {
		if result, err := definition.DecodeReadiness([]byte(output)); err == nil {
			t.Errorf("%s response accepted: %+v", name, result)
		}
	}
	if _, err := readinessDefinition(t, "").DecodeReadiness([]byte(`{"state":"ready"}`)); err == nil {
		t.Fatal("undeclared resource readiness accepted")
	}
}
