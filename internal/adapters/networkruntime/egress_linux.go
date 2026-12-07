package networkruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

const egressRecordName = "egress.json"

// EgressFirewall applies the host egress table with nft and records what it
// applied next to the host network lock. The kernel table and the record both
// live until reboot; the boot reconciler applies them again before any start.
type EgressFirewall struct {
	// Directory defaults to the host network lock directory.
	Directory string
	// Run applies an nft script; it defaults to nft -f - as root.
	Run func(ctx context.Context, script string) error
	// OwnerUID is the required record owner; it defaults to root.
	OwnerUID *uint32
}

func (firewall EgressFirewall) path() string {
	directory := firewall.Directory
	if directory == "" {
		directory = hostLockDirectory
	}
	return filepath.Join(directory, egressRecordName)
}

// ReadEgress returns the applied record, or nil when none was applied.
func (firewall EgressFirewall) ReadEgress() (*yardnetwork.EgressRecord, error) {
	owner := firewall.OwnerUID
	if owner == nil {
		root := uint32(0)
		owner = &root
	}
	content, err := safefs.ReadRegular(firewall.path(), safefs.ReadOptions{
		MaxBytes: 64 << 10, OwnerUID: owner, DenyPerm: 0o022, SingleLink: true})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read applied host egress rules: %w", err)
	}
	var record yardnetwork.EgressRecord
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return nil, fmt.Errorf("decode applied host egress rules: %w", err)
	}
	return &record, nil
}

// ApplyEgress replaces the table in one nft transaction, then records it.
func (firewall EgressFirewall) ApplyEgress(ctx context.Context, script string, record yardnetwork.EgressRecord) error {
	run := firewall.Run
	if run == nil {
		run = runNFT
	}
	if err := run(ctx, script); err != nil {
		return fmt.Errorf("apply host egress rules: %w", err)
	}
	content, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := safefs.WriteFile(firewall.path(), append(content, '\n'), safefs.Options{
		Mode: 0o644, ExactMode: true, Durability: safefs.BestEffort}); err != nil {
		return fmt.Errorf("record applied host egress rules: %w", err)
	}
	return nil
}

func runNFT(ctx context.Context, script string) error {
	if os.Geteuid() != 0 {
		return errors.New("host egress rules require root")
	}
	path, err := exec.LookPath("nft")
	if err != nil {
		for _, candidate := range []string{"/usr/sbin/nft", "/sbin/nft"} {
			if _, statErr := os.Stat(candidate); statErr == nil {
				path, err = candidate, nil
				break
			}
		}
	}
	if err != nil {
		return errors.New("nft is required for yard isolation; install nftables and rerun yard init")
	}
	command := exec.CommandContext(ctx, path, "-f", "-")
	command.Stdin = strings.NewReader(script)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nft: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}
