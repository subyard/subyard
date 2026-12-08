package testvmsruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/safefs"
)

// The broker admits only the client keys in its grant list. Each line is
// "YARD ssh-ed25519 BLOB"; the facade then attributes leases to YARD. The
// owner host's own client key carries "-" and keeps the attribution it sends.
const (
	GrantsPath         = "/var/lib/subyard/test-vms-grants"
	OwnerGrant         = "-"
	maxGrantLines      = 1024
	maxGrantBytes      = 256 << 10
	yardGrantsFileName = "test-vms-grants"
)

// YardGrantsPath is the yard grant list that the test-vms-client profile derives
// from its per-yard records below the configuration root.
func YardGrantsPath(dataHome string) string {
	return filepath.Join(dataHome, "e2e", yardGrantsFileName)
}

// OwnerIdentityPath is the owner host's default client identity, the one the
// shared client uses without SUBYARD_E2E_STATE_DIR.
func OwnerIdentityPath(dataHome string) string {
	return filepath.Join(dataHome, "e2e", "id_ed25519")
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

// GrantsPayload is the owner host's key followed by the yard grants. A missing
// owner key or yard list contributes nothing; without both, no grant source
// exists on this host and present is false.
func GrantsPayload(dataHome string) (payload string, present bool, err error) {
	if !filepath.IsAbs(dataHome) {
		return "", false, errors.New("test-VM grants require an absolute data home")
	}
	var builder strings.Builder
	owner, err := safefs.ReadRegular(OwnerIdentityPath(dataHome)+".pub", safefs.ReadOptions{MaxBytes: 4096})
	switch {
	case err == nil:
		key, keyErr := normalizedPublicKey(string(owner))
		if keyErr != nil || !strings.HasPrefix(key, "ssh-ed25519 ") {
			return "", false, errors.New("owner client identity is not an Ed25519 public key")
		}
		builder.WriteString(OwnerGrant + " " + key + "\n")
		present = true
	case !errors.Is(err, os.ErrNotExist):
		return "", false, fmt.Errorf("read owner client identity: %w", err)
	}
	yards, err := safefs.ReadRegular(YardGrantsPath(dataHome), safefs.ReadOptions{MaxBytes: maxGrantBytes, DenyPerm: 0o022})
	switch {
	case err == nil:
		builder.Write(yards)
		present = true
	case !errors.Is(err, os.ErrNotExist):
		return "", false, fmt.Errorf("read yard grants: %w", err)
	}
	payload, err = ValidateGrants(builder.String())
	return payload, present, err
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
