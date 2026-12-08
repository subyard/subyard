package testvmsruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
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

func TestGrantsPayloadJoinsOwnerKeyAndYardGrants(t *testing.T) {
	data := testkit.TempDir(t)
	if payload, present, err := GrantsPayload(data); err != nil || present || payload != "" {
		t.Fatalf("empty host payload = %q, %v, %v", payload, present, err)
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
	alpha := fixturePublicKey(t)
	testkit.WriteFile(t, YardGrantsPath(data), []byte("alpha "+alpha+"\n"), 0o644)
	payload, present, err := GrantsPayload(data)
	key := strings.Join(strings.Fields(string(owner))[:2], " ")
	if err != nil || !present || payload != "- "+key+"\nalpha "+alpha+"\n" {
		t.Fatalf("payload = %q, %v, %v", payload, present, err)
	}
	// A yard grant list others may write is not trusted.
	if err := os.Chmod(YardGrantsPath(data), 0o666); err != nil {
		t.Fatal(err)
	}
	if _, _, err := GrantsPayload(data); err == nil {
		t.Fatal("a writable yard grant list was trusted")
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

func TestHostSinkDeliversGrantsToRunningBrokers(t *testing.T) {
	data := testkit.TempDir(t)
	alpha := fixturePublicKey(t)
	if err := os.MkdirAll(filepath.Dir(YardGrantsPath(data)), 0o755); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, YardGrantsPath(data), []byte("alpha "+alpha+"\n"), 0o644)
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
		return nil, nil, errors.New("unexpected host sink call: " + joined)
	}}
	if err := (&HostSink{DataHome: data, Runner: runner, OperatorGID: -1}).Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 1 || delivered["current"] != "alpha "+alpha+"\n" {
		t.Fatalf("delivered grants = %v", delivered)
	}
}
