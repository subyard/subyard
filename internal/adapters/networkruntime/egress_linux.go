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

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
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
	// NFT runs nft with the script on stdin; it defaults to the host nft.
	NFT func(ctx context.Context, script string, arguments ...string) error
	// OwnerUID is the required record owner and the identity that can list
	// the kernel table; it defaults to root.
	OwnerUID *uint32
}

func (firewall EgressFirewall) path() string {
	directory := firewall.Directory
	if directory == "" {
		directory = hostLockDirectory
	}
	return filepath.Join(directory, egressRecordName)
}

func (firewall EgressFirewall) nft(ctx context.Context, script string, arguments ...string) error {
	if firewall.NFT != nil {
		return firewall.NFT(ctx, script, arguments...)
	}
	path, found := hostruntime.FindNFT()
	if !found {
		return errors.New("nft is required for yard isolation; install nftables and rerun yard init")
	}
	command := exec.CommandContext(ctx, path, arguments...)
	command.Stdin = strings.NewReader(script)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nft: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// ReadEgress returns the applied record, or nil when none was applied. A root
// reader also requires the recorded table in the kernel, so a flushed
// ruleset is drift rather than applied rules.
func (firewall EgressFirewall) ReadEgress(ctx context.Context) (*yardnetwork.EgressRecord, error) {
	owner := uint32(0)
	if firewall.OwnerUID != nil {
		owner = *firewall.OwnerUID
	}
	content, err := safefs.ReadRegular(firewall.path(), safefs.ReadOptions{
		MaxBytes: 64 << 10, OwnerUID: &owner, DenyPerm: 0o022, SingleLink: true})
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
	if record.Bridge != "" && uint32(os.Geteuid()) == owner &&
		firewall.nft(ctx, "", "list", "table", "inet", yardnetwork.EgressTable) != nil {
		return nil, nil
	}
	return &record, nil
}

// ApplyEgress replaces the table in one nft transaction, then records it.
func (firewall EgressFirewall) ApplyEgress(ctx context.Context, script string, record yardnetwork.EgressRecord) error {
	if firewall.NFT == nil && os.Geteuid() != 0 {
		return errors.New("host egress rules require root")
	}
	if err := firewall.nft(ctx, script, "-f", "-"); err != nil {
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
