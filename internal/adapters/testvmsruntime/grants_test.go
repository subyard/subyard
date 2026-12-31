package testvmsruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestGrantListAdmitsOnlyValidEd25519Grants(t *testing.T) {
	alpha, owner := fixturePublicKey(t), fixturePublicKey(t)
	canonical, err := ValidateGrants("- " + owner + "\n\nalpha  " + alpha + "\nbeta " + alpha + "\n")
	if err != nil || canonical != "- "+owner+"\nalpha "+alpha+"\n" {
		t.Fatalf("canonical grants = %q, %v", canonical, err)
	}
	// Every invalid line is reported, in order.
	_, err = ValidateGrants("Bad " + alpha + "\nalpha ssh-rsa AAAA\nalpha ssh-ed25519 AAAA\nalpha\n")
	if err == nil {
		t.Fatal("invalid grants were accepted")
	}
	for _, line := range []string{"line 1 is invalid", "line 2 is invalid", "line 3 has an invalid", "line 4 is invalid"} {
		if !strings.Contains(err.Error(), line) {
			t.Errorf("refusal lacks %q: %v", line, err)
		}
	}

	path := filepath.Join(testkit.TempDir(t), "grants")
	if err := ApplyGrants(path, "alpha "+alpha+"\n"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("grant list mode = %v, %v", info, err)
	}
	if err := ApplyGrants(path, "alpha ssh-ed25519 AAAA\n"); err == nil {
		t.Fatal("an invalid grant list replaced the current one")
	}
	if body, _ := os.ReadFile(path); string(body) != "alpha "+alpha+"\n" {
		t.Fatalf("grant list = %q", body)
	}
	if err := ApplyGrants(path, ""); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(path); len(body) != 0 {
		t.Fatalf("revoked grant list = %q", body)
	}
}

func writeGrantRecord(t *testing.T, configHome, yard, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(configHome, "yards", yard), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, filepath.Join(configHome, "yards", yard, GrantRecordName), []byte(body), 0o600)
}

func grantRecord(key string) string {
	return `{"schema_version":1,"key":"` + key + `","types":"*"}` + "\n"
}

func TestBuildGrantsSkipsInvalidRecordsWithoutBlockingOthers(t *testing.T) {
	config, data := testkit.TempDir(t), testkit.TempDir(t)
	if list, err := BuildGrants(config, data); err != nil || list.Payload != "" || len(list.Skipped) != 0 {
		t.Fatalf("empty host grants = %+v, %v", list, err)
	}
	if err := EnsureOwnerIdentity(context.Background(), data); err != nil {
		t.Fatal(err)
	}
	owner, err := os.ReadFile(OwnerIdentityPath(data) + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureOwnerIdentity(context.Background(), data); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(OwnerIdentityPath(data) + ".pub"); !bytes.Equal(again, owner) {
		t.Fatal("an existing owner identity was replaced")
	}
	alpha, gamma := fixturePublicKey(t), fixturePublicKey(t)
	writeGrantRecord(t, config, "alpha", grantRecord(alpha))
	writeGrantRecord(t, config, "beta", grantRecord("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIInvalid"))
	writeGrantRecord(t, config, "delta", grantRecord(alpha))
	writeGrantRecord(t, config, "epsilon", `{"schema_version":2}`)
	writeGrantRecord(t, config, "gamma", grantRecord(gamma))
	if err := os.MkdirAll(filepath.Join(config, "yards", "zeta"), 0o700); err != nil {
		t.Fatal(err)
	}
	list, err := BuildGrants(config, data)
	key := strings.Join(strings.Fields(string(owner))[:2], " ")
	if err != nil || list.Payload != "- "+key+"\ngamma "+gamma+"\n" {
		t.Fatalf("grants = %q, %v", list.Payload, err)
	}
	want := []string{
		"yard beta: its grant record has no valid Ed25519 key",
		"yard epsilon: its grant record is invalid",
		"yard alpha: its client key is shared with yard delta",
		"yard delta: its client key is shared with yard alpha",
	}
	if !slices.Equal(list.Skipped, want) {
		t.Fatalf("skipped = %q", list.Skipped)
	}
	if _, err := ValidateGrants(list.Payload); err != nil {
		t.Fatalf("the broker refuses the built list: %v", err)
	}
	// The record directory names the yard, so a renamed yard keeps its grant.
	if err := os.Rename(filepath.Join(config, "yards", "gamma"), filepath.Join(config, "yards", "omega")); err != nil {
		t.Fatal(err)
	}
	if list, err := BuildGrants(config, data); err != nil || !strings.Contains(list.Payload, "omega "+gamma) || strings.Contains(list.Payload, "gamma ") {
		t.Fatalf("renamed grants = %q, %v", list.Payload, err)
	}
	// Without the second holder the key attributes again.
	if err := os.Remove(filepath.Join(config, "yards", "delta", GrantRecordName)); err != nil {
		t.Fatal(err)
	}
	if list, err := BuildGrants(config, data); err != nil || !strings.Contains(list.Payload, "alpha "+alpha) {
		t.Fatalf("single holder grants = %q, %v", list.Payload, err)
	}
	// A record others may write is skipped, not trusted.
	if err := os.Chmod(filepath.Join(config, "yards", "alpha", GrantRecordName), 0o666); err != nil {
		t.Fatal(err)
	}
	if list, err := BuildGrants(config, data); err != nil || strings.Contains(list.Payload, "alpha ") ||
		!slices.Contains(list.Skipped, "yard alpha: its grant record cannot be read") {
		t.Fatalf("writable record = %+v, %v", list, err)
	}
}

func TestWorkerAppliesGrantListFromInput(t *testing.T) {
	path := filepath.Join(testkit.TempDir(t), "grants")
	alpha := fixturePublicKey(t)
	runtime := &Runtime{GrantsPath: path, Stdin: strings.NewReader("alpha " + alpha + "\n")}
	if err := runtime.Run(context.Background(), []string{"grants-apply"}, nil); err == nil {
		t.Fatal("grant delivery ran without confirmation")
	}
	if err := runtime.Run(context.Background(), []string{"grants-apply", "--yes"}, nil); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(path); string(body) != "alpha "+alpha+"\n" {
		t.Fatalf("grant list = %q", body)
	}
}

func TestFacadeAttributesLeaseToGrantedYard(t *testing.T) {
	for _, test := range []struct {
		arguments []string
		grantee   string
		valid     bool
	}{{nil, "", true}, {[]string{"-"}, "", true}, {[]string{"alpha"}, "alpha", true},
		{[]string{"Alpha"}, "", false}, {[]string{"alpha", "beta"}, "", false}} {
		grantee, err := FacadeGrantee(test.arguments)
		if grantee != test.grantee || (err == nil) != test.valid {
			t.Errorf("grantee %v = %q, %v", test.arguments, grantee, err)
		}
	}
	store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 1}
	var output bytes.Buffer
	key := strings.Fields(fixturePublicKey(t))
	command := "acquire-v3 subyard-pair client SHA256:key claimed Subyard-2 run-a tests " + key[0] + " " + key[1] + " slot-001"
	if err := (Facade{Store: store, Output: &output, Grantee: "alpha"}).Run(command); err != nil {
		t.Fatal(err)
	}
	var acquired facadeResponse
	if err := json.Unmarshal(output.Bytes(), &acquired); err != nil || acquired.Grant == nil ||
		acquired.Grant.Context == nil || acquired.Grant.Context.Yard != "alpha" {
		t.Fatalf("granted yard was not attributed: %s, %v", output.Bytes(), err)
	}
}

func TestGrantDeliveryReachesRunningBrokers(t *testing.T) {
	config, data := testkit.TempDir(t), testkit.TempDir(t)
	alpha := fixturePublicKey(t)
	writeGrantRecord(t, config, "alpha", grantRecord(alpha))
	writeGrantRecord(t, config, "beta", "{")
	delivered := map[string]string{}
	runner := &fakeRunner{handler: func(name string, arguments, _ []string, stdin io.Reader) ([]byte, []byte, error) {
		joined := strings.Join(arguments, " ")
		switch {
		case joined == "list --all-projects --format=json":
			return []byte(`[{"name":"current","project":"p","status":"Running","expanded_config":{"user.subyard.test_vms_spool_schema":"1"}},
				{"name":"earlier","project":"p","status":"Running","expanded_config":{"user.subyard.test_vms_spool_schema":"1"}},
				{"name":"stopped","project":"p","status":"Stopped","expanded_config":{"user.subyard.test_vms_spool_schema":"1"}},
				{"name":"ordinary","project":"p","status":"Running"}]`), nil, nil
		case strings.HasSuffix(joined, "_test-vms-worker grants-apply --yes"):
			if arguments[1] == "earlier" {
				return nil, nil, &CommandError{Name: name, Args: arguments, ExitCode: 1, Message: `test-vms: unknown test-vms worker command "grants-apply"`}
			}
			payload, _ := io.ReadAll(stdin)
			delivered[arguments[1]] = string(payload)
			return nil, nil, nil
		case strings.Contains(joined, "spool-export"):
			return []byte(`{"schema_version":1}`), nil, nil
		}
		return nil, nil, errors.New("unexpected grant delivery call: " + joined)
	}}
	// The owner hook's delivery reports the skipped record and still delivers.
	var warnings bytes.Buffer
	if err := DeliverGrants(context.Background(), runner, "incus", config, data, &warnings); err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 1 || delivered["current"] != "alpha "+alpha+"\n" || !strings.Contains(warnings.String(), "yard beta: its grant record is invalid") {
		t.Fatalf("delivered grants = %v, warnings = %q", delivered, warnings.String())
	}
	// The host sink repeats it, also after the last grant is revoked.
	if err := os.Remove(filepath.Join(config, "yards", "alpha", GrantRecordName)); err != nil {
		t.Fatal(err)
	}
	delete(delivered, "current")
	if err := (&HostSink{DataHome: data, ConfigHome: config, Runner: runner, OperatorGID: -1}).Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if payload, ok := delivered["current"]; len(delivered) != 1 || !ok || payload != "" {
		t.Fatalf("revoked grants = %v", delivered)
	}
}

func TestGrantDeliveryToYardsWithDisabledTestVMs(t *testing.T) {
	published := func(enabled string) map[string]string {
		backend := fixtureBackend(t)
		backend.Environment["NESTED_E2E_VMS"] = enabled
		state, err := backend.state()
		if err != nil {
			t.Fatal(err)
		}
		return map[string]string{"user.subyard.test_vms_spool_schema": "1", "user.subyard.test_vms_revision": state.marker}
	}
	instances := func(refusing string) (instances []map[string]any) {
		for _, yard := range []struct{ name, enabled string }{
			{"disabled-old", "0"}, {"disabled-current", "0"}, {"refusing", refusing}, {"working", "1"},
		} {
			instances = append(instances, map[string]any{"name": yard.name, "project": "p-" + yard.name, "status": "Running",
				"expanded_config": published(yard.enabled)})
		}
		return instances
	}
	const disabled = "test-vms: nested E2E VMs are disabled; enable test-vms and run yard init"
	for _, test := range []struct{ enabled, refusal string }{
		{"1", ""},
		{"1", "Error: Failed to connect"},
		{"1", disabled},
		// The broker runs, but its enabling stopped before the revision.
		{"0", "test-vms: write grant list: no space left on device"},
	} {
		refusal, inventory := test.refusal, instances(test.enabled)
		for _, path := range []string{"owner hook", "host sink"} {
			t.Run(path+"/"+refusal, func(t *testing.T) {
				config, data, guest := testkit.TempDir(t), testkit.TempDir(t), testkit.TempDir(t)
				alpha := fixturePublicKey(t)
				writeGrantRecord(t, config, "alpha", grantRecord(alpha))
				runner := &fakeRunner{handler: func(name string, arguments, _ []string, stdin io.Reader) ([]byte, []byte, error) {
					switch {
					case arguments[0] == "list":
						payload, err := json.Marshal(inventory)
						return payload, nil, err
					case arguments[len(arguments)-1] == "spool-export":
						return []byte(`{"schema_version":1}`), nil, nil
					case arguments[1] == "disabled-old":
						return nil, nil, &CommandError{Name: name, Args: arguments, ExitCode: 1,
							Message: disabled}
					case arguments[1] == "refusing" && refusal != "":
						return nil, nil, &CommandError{Name: name, Args: arguments, ExitCode: 1, Message: refusal}
					}
					worker := &Runtime{GrantsPath: filepath.Join(guest, arguments[1]), Stdin: stdin}
					return nil, nil, worker.Run(context.Background(), []string{"grants-apply", "--yes"}, nil)
				}}
				var output bytes.Buffer
				deliver := func(want string) {
					t.Helper()
					var err error
					if path == "owner hook" {
						err = DeliverGrants(context.Background(), runner, "incus", config, data, &output)
					} else {
						err = (&HostSink{DataHome: data, ConfigHome: config, Runner: runner, Output: &output, OperatorGID: -1}).Sync(context.Background())
					}
					switch {
					case refusal == "" && err != nil:
						t.Fatal(err)
					case refusal != "" && (err == nil || !strings.Contains(err.Error(), "p-refusing/refusing") || strings.Contains(err.Error(), "p-disabled-old")):
						t.Fatalf("refused delivery = %v", err)
					case output.Len() != 0:
						t.Fatalf("delivery printed %q", output.String())
					}
					for _, yard := range []string{"disabled-current", "working"} {
						if list, err := os.ReadFile(filepath.Join(guest, yard)); err != nil || string(list) != want {
							t.Fatalf("grant list of %s = %q, %v, want %q", yard, list, err, want)
						}
					}
				}
				deliver("alpha " + alpha + "\n")
				// A revoked key leaves the disabled yard as well.
				if err := os.Remove(filepath.Join(config, "yards", "alpha", GrantRecordName)); err != nil {
					t.Fatal(err)
				}
				deliver("")
			})
		}
	}
}
