package testvmsruntime

import (
	"bytes"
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

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

// The broker admits only the client keys in its grant list. Each line is
// "YARD ssh-ed25519 BLOB"; the facade then attributes leases to YARD. The
// owner host's own client key carries "-" and keeps the attribution it sends.
const (
	GrantsPath      = "/var/lib/subyard/test-vms-grants"
	OwnerGrant      = "-"
	GrantRecordName = "test-vms-grant.json"
	maxGrantLines   = 1024
	maxGrantBytes   = 256 << 10
)

// OwnerIdentityPath is the owner host's default client identity, the one the
// shared client uses without SUBYARD_E2E_STATE_DIR.
func OwnerIdentityPath(dataHome string) string {
	return filepath.Join(dataHome, "e2e", "id_ed25519")
}

// GrantList is the broker grant list built from the owner key and the yard
// grant records. Skipped names each left-out record or key; it never blocks
// the others.
type GrantList struct {
	Payload string
	Skipped []string
}

// ValidateGrants returns the canonical grant list or every invalid line.
func ValidateGrants(payload string) (string, error) {
	if len(payload) > maxGrantBytes {
		return "", errors.New("grant list exceeds the size limit")
	}
	var lines []string
	var refusals []error
	seen := map[string]bool{}
	for index, line := range strings.Split(payload, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 || (fields[0] != OwnerGrant && !domain.SafeName(fields[0])) || fields[1] != "ssh-ed25519" {
			refusals = append(refusals, fmt.Errorf("grant line %d is invalid", index+1))
			continue
		}
		key, err := normalizedPublicKey(fields[1] + " " + fields[2])
		if err != nil || key != fields[1]+" "+fields[2] {
			refusals = append(refusals, fmt.Errorf("grant line %d has an invalid Ed25519 key", index+1))
			continue
		}
		// The first grant of a key decides its attribution.
		if seen[key] {
			continue
		}
		seen[key] = true
		lines = append(lines, strings.Join(fields, " "))
	}
	if len(lines) > maxGrantLines {
		refusals = append(refusals, errors.New("grant list has too many keys"))
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "", nil
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// ApplyGrants replaces the broker grant list when it differs.
func ApplyGrants(path, payload string) error {
	canonical, err := ValidateGrants(payload)
	if err != nil {
		return err
	}
	current, err := os.ReadFile(path)
	if err == nil && string(current) == canonical {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return safefs.WriteFile(path, []byte(canonical), safefs.Options{Mode: 0o644, ExactMode: true})
}

// BuildGrants reads the owner host's key and every yard's grant record,
// yards/NAME/test-vms-grant.json below the configuration root. The record
// directory names the yard, so a renamed yard keeps its grant. An invalid
// entry, and every holder of a shared key, is skipped and reported; only an
// unreadable yard directory fails the build.
func BuildGrants(configHome, dataHome string) (GrantList, error) {
	if !filepath.IsAbs(configHome) || !filepath.IsAbs(dataHome) {
		return GrantList{}, errors.New("test-VM grants require absolute configuration and data homes")
	}
	type grant struct{ grantee, label, key string }
	var list GrantList
	var grants []grant
	holders := map[string][]string{}
	add := func(grantee, label, key string) {
		grants = append(grants, grant{grantee, label, key})
		holders[key] = append(holders[key], label)
	}
	owner, err := safefs.ReadRegular(OwnerIdentityPath(dataHome)+".pub", safefs.ReadOptions{MaxBytes: 4096})
	switch {
	case err == nil:
		if key, ok := ed25519Grant(string(owner)); ok {
			add(OwnerGrant, "the owner host", key)
		} else {
			list.Skipped = append(list.Skipped, "owner host: its client identity is not an Ed25519 public key")
		}
	case !errors.Is(err, os.ErrNotExist):
		list.Skipped = append(list.Skipped, "owner host: its client identity cannot be read")
	}
	entries, err := os.ReadDir(filepath.Join(configHome, "yards"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return GrantList{}, fmt.Errorf("read yard grant records: %w", err)
	}
	for _, entry := range entries {
		yard := entry.Name()
		if !entry.IsDir() || !domain.SafeName(yard) {
			continue
		}
		key, err := readGrantRecord(filepath.Join(configHome, "yards", yard, GrantRecordName))
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			list.Skipped = append(list.Skipped, fmt.Sprintf("yard %s: %v", yard, err))
		default:
			add(yard, "yard "+yard, key)
		}
	}
	// A key that several holders share attributes to none of them.
	var lines []string
	for _, grant := range grants {
		if shared := holders[grant.key]; len(shared) > 1 {
			list.Skipped = append(list.Skipped, fmt.Sprintf("%s: its client key is shared with %s", grant.label,
				strings.Join(slices.DeleteFunc(slices.Clone(shared), func(label string) bool { return label == grant.label }), ", ")))
			continue
		}
		if len(lines) == maxGrantLines {
			list.Skipped = append(list.Skipped, grant.label+": the grant list is full")
			continue
		}
		lines = append(lines, grant.grantee+" "+grant.key)
	}
	if len(lines) != 0 {
		list.Payload = strings.Join(lines, "\n") + "\n"
	}
	return list, nil
}

func readGrantRecord(path string) (string, error) {
	payload, err := safefs.ReadRegular(path, safefs.ReadOptions{MaxBytes: 8192, DenyPerm: 0o022})
	if errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err != nil {
		return "", errors.New("its grant record cannot be read")
	}
	var record struct {
		SchemaVersion int    `json:"schema_version"`
		Key           string `json:"key"`
		Types         string `json:"types"`
	}
	if json.Unmarshal(payload, &record) != nil || record.SchemaVersion != 1 || record.Types != "*" {
		return "", errors.New("its grant record is invalid")
	}
	key, ok := ed25519Grant(record.Key)
	if !ok {
		return "", errors.New("its grant record has no valid Ed25519 key")
	}
	return key, nil
}

func ed25519Grant(value string) (string, bool) {
	key, err := normalizedPublicKey(value)
	return key, err == nil && strings.HasPrefix(key, "ssh-ed25519 ")
}

// EnsureOwnerIdentity creates the owner host's client identity as the calling
// operator, so the broker can admit host-side clients from its first start.
func EnsureOwnerIdentity(ctx context.Context, dataHome string) error {
	if !filepath.IsAbs(dataHome) {
		return errors.New("test-VM owner identity requires an absolute data home")
	}
	path := OwnerIdentityPath(dataHome)
	if _, err := os.Lstat(path + ".pub"); err == nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	output, err := exec.CommandContext(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "subyard-e2e-agent", "-f", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("create owner client identity: %w: %s", err, bytes.TrimSpace(output))
	}
	return nil
}

// PushGrants replaces the grant list of one running broker. A broker from an
// earlier release has no grant list and admits keys as before.
func PushGrants(ctx context.Context, runner CommandRunner, incus, project, instance, payload string) error {
	_, _, err := runner.Run(ctx, incus, []string{
		"exec", instance, "--project", project, "--mode=non-interactive",
		"--", DefaultInstalledPath, "_test-vms-worker", "grants-apply", "--yes",
	}, nil, strings.NewReader(payload))
	var commandError *CommandError
	if errors.As(err, &commandError) && strings.Contains(commandError.Message, `unknown test-vms worker command "grants-apply"`) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("deliver test-VM grants to %s/%s: %w", project, instance, err)
	}
	return nil
}

// disabledRefusal starts a worker's answer while its test VMs are disabled.
// Released workers from before grant lists give it to grants-apply too.
const disabledRefusal = "nested E2E VMs are disabled"

// deliverGrants replaces the grant list of one yard. yard init installs the
// worker in every yard, so a yard that published disabled test VMs gets the
// list too, and only its refusal for that reason is expected. Any other failure
// counts: the broker may run although its enabling did not finish.
func (instance outerBrokerInstance) deliverGrants(ctx context.Context, runner CommandRunner, incus, payload string) error {
	err := PushGrants(ctx, runner, incus, instance.Project, instance.Name, payload)
	var commandError *CommandError
	if instance.testVMsDisabled() && errors.As(err, &commandError) && strings.Contains(commandError.Message, disabledRefusal) {
		return nil
	}
	return err
}

// DeliverGrants pushes the grant list to every running test-VM broker on this
// host. The owner hook runs it after a grant change; the host sink repeats it
// every minute, so a failed delivery is retried.
func DeliverGrants(ctx context.Context, runner CommandRunner, incus, configHome, dataHome string, warnings io.Writer) error {
	list, err := BuildGrants(configHome, dataHome)
	if err != nil {
		return err
	}
	for _, skipped := range list.Skipped {
		fmt.Fprintf(warnings, "test-VM grant skipped: %s\n", skipped)
	}
	payload, _, err := runner.Run(ctx, incus, []string{"list", "--all-projects", "--format=json"}, nil, nil)
	if err != nil {
		return fmt.Errorf("list broker yards: %w", err)
	}
	var instances []outerBrokerInstance
	if err := json.Unmarshal(payload, &instances); err != nil {
		return fmt.Errorf("decode broker yard inventory: %w", err)
	}
	var result error
	for _, instance := range instances {
		if strings.EqualFold(instance.Status, "running") && supportedBrokerSpoolSchema(instance.testVMSpoolSchema()) {
			result = errors.Join(result, instance.deliverGrants(ctx, runner, incus, list.Payload))
		}
	}
	return result
}
