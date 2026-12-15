package networkruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/adapters/hostruntime"
	"github.com/Subyard/Subyard/internal/safefs"
	"github.com/Subyard/Subyard/internal/yardnetwork"
)

var errNFTMissing = errors.New("nft is required for yard isolation; install nftables and rerun yard init")

const egressRecordName = "egress.json"

// EgressFirewall applies the host egress table with nft and records what it
// applied next to the host network lock. The kernel table and the record both
// live until reboot; the boot reconciler applies them again before any start.
type EgressFirewall struct {
	// Directory defaults to the host network lock directory.
	Directory string
	// NFT applies an nft script; it defaults to the host nft.
	NFT func(ctx context.Context, script string) error
	// OwnerUID is the required record owner; it defaults to root.
	OwnerUID *uint32
	// Interfaces lists the host interfaces; it defaults to the kernel's.
	Interfaces func() []HostInterface
}

// Available reports whether nft is installed to apply the rules.
func (firewall EgressFirewall) Available() error {
	if firewall.NFT != nil {
		return nil
	}
	if _, found := hostruntime.FindNFT(); !found {
		return errors.New("nft is not installed; install nftables")
	}
	return nil
}

func (firewall EgressFirewall) path() string {
	directory := firewall.Directory
	if directory == "" {
		directory = hostLockDirectory
	}
	return filepath.Join(directory, egressRecordName)
}

func (firewall EgressFirewall) nft(ctx context.Context, script string) error {
	if firewall.NFT != nil {
		return firewall.NFT(ctx, script)
	}
	path, found := hostruntime.FindNFT()
	if !found {
		return errNFTMissing
	}
	command := exec.CommandContext(ctx, path, "-f", "-")
	command.Stdin = strings.NewReader(script)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nft: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// nothingToRemove reports a removal on a host without nft whose previous
// record names no bridge: no table can exist there.
func nothingToRemove(nftErr error, record yardnetwork.EgressRecord, previous *yardnetwork.EgressRecord, readErr error) bool {
	return record.Bridge == "" && errors.Is(nftErr, errNFTMissing) && readErr == nil && (previous == nil || previous.Bridge == "")
}

// ReadEgress returns the applied record, or nil when none was applied.
func (firewall EgressFirewall) ReadEgress() (*yardnetwork.EgressRecord, error) {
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
	return &record, nil
}

// ConnectedPrefixes returns the prefixes of the host's addresses on every up
// interface but loopback and bridge. An interface address, unlike a route,
// never covers the Internet through a tunnel; the render floor drops short ones.
func (firewall EgressFirewall) ConnectedPrefixes(bridge string) ([]netip.Prefix, error) {
	if firewall.Interfaces != nil {
		return interfacePrefixes(firewall.Interfaces(), bridge), nil
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("read host interfaces: %w", err)
	}
	host := make([]HostInterface, 0, len(interfaces))
	for _, link := range interfaces {
		addresses, err := link.Addrs()
		if err != nil {
			return nil, fmt.Errorf("read addresses of %s: %w", link.Name, err)
		}
		host = append(host, HostInterface{Name: link.Name, Flags: link.Flags, Addresses: addresses})
	}
	return interfacePrefixes(host, bridge), nil
}

// HostInterface is one host interface and its addresses.
type HostInterface struct {
	Name      string
	Flags     net.Flags
	Addresses []net.Addr
}

func interfacePrefixes(interfaces []HostInterface, bridge string) []netip.Prefix {
	var prefixes []netip.Prefix
	for _, link := range interfaces {
		if link.Name == bridge || link.Flags&net.FlagLoopback != 0 || link.Flags&net.FlagUp == 0 {
			continue
		}
		for _, address := range link.Addresses {
			network, ok := address.(*net.IPNet)
			if !ok {
				continue
			}
			ip, valid := netip.AddrFromSlice(network.IP)
			ones, _ := network.Mask.Size()
			if ip = ip.Unmap(); !valid || ip.IsLinkLocalUnicast() || ip.IsLoopback() {
				continue
			}
			if ip.Is4() && ones > 32 {
				ones -= 96
			}
			if prefix, err := ip.Prefix(ones); err == nil {
				prefixes = append(prefixes, prefix)
			}
		}
	}
	return prefixes
}

// ApplyEgress replaces the table in one nft transaction, then records it.
func (firewall EgressFirewall) ApplyEgress(ctx context.Context, script string, record yardnetwork.EgressRecord) error {
	if firewall.NFT == nil && os.Geteuid() != 0 {
		return errors.New("host egress rules require root")
	}
	previous, readErr := firewall.ReadEgress()
	// Until the transaction and its record complete, the record names the
	// bridge without digests: every target, including a later one equal to
	// the previous record, sees drift, so an interrupted apply runs again.
	pending := record.Bridge
	if pending == "" && readErr == nil && previous != nil {
		pending = previous.Bridge
	}
	if pending != "" {
		if err := firewall.writeRecord(yardnetwork.EgressRecord{Bridge: pending}); err != nil {
			return err
		}
	}
	if err := firewall.nft(ctx, script); err != nil && !nothingToRemove(err, record, previous, readErr) {
		return fmt.Errorf("apply host egress rules: %w", err)
	}
	return firewall.writeRecord(record)
}

// MarkEgressPending records bridge without digests: no target matches it.
func (firewall EgressFirewall) MarkEgressPending(bridge string) error {
	return firewall.writeRecord(yardnetwork.EgressRecord{Bridge: bridge})
}

func (firewall EgressFirewall) writeRecord(record yardnetwork.EgressRecord) error {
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
