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

const (
	egressRecordName = "egress.json"
	// egressEpochName binds a record digest to the host firewall service
	// epoch it was applied in. It is a separate file because earlier
	// releases decode the record strictly.
	egressEpochName = "egress-epoch.json"
)

// egressEpoch is the content of the epoch file.
type egressEpoch struct {
	Digest string `json:"digest"`
	Epoch  string `json:"epoch"`
}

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
	// Epoch returns the host firewall service epoch; it defaults to the
	// state change time of nftables.service, which changes whenever that
	// service starts, reloads or stops and so flushes the ruleset.
	Epoch func() (string, error)
}

func (firewall EgressFirewall) path() string { return firewall.file(egressRecordName) }

func (firewall EgressFirewall) file(name string) string {
	directory := firewall.Directory
	if directory == "" {
		directory = hostLockDirectory
	}
	return filepath.Join(directory, name)
}

// EgressEpoch returns the current host firewall service epoch. A host not
// booted with systemd has none, and its records carry none. On a systemd
// host a failed read is an error: an apply retries, a check refuses.
func (firewall EgressFirewall) EgressEpoch() (string, error) {
	if firewall.Epoch != nil {
		return firewall.Epoch()
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return "", nil
	}
	output, err := exec.Command("systemctl", "show", "nftables.service", "--property=StateChangeTimestampMonotonic", "--value").Output()
	if err != nil {
		return "", fmt.Errorf("read the nftables.service state: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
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

// nothingToRemove reports a removal on a host without nft whose record names
// no bridge: no table can exist there.
func (firewall EgressFirewall) nothingToRemove(nftErr error, record yardnetwork.EgressRecord) bool {
	if record.Bridge != "" || !errors.Is(nftErr, errNFTMissing) {
		return false
	}
	previous, err := firewall.ReadEgress()
	return err == nil && (previous == nil || previous.Bridge == "")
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
	// An epoch of another digest belongs to an apply an earlier release
	// replaced; that record has no known epoch.
	content, err = safefs.ReadRegular(firewall.file(egressEpochName), safefs.ReadOptions{
		MaxBytes: 4 << 10, OwnerUID: &owner, DenyPerm: 0o022, SingleLink: true})
	if errors.Is(err, fs.ErrNotExist) {
		return &record, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read applied host egress epoch: %w", err)
	}
	var epoch egressEpoch
	if err := json.Unmarshal(content, &epoch); err != nil {
		return nil, fmt.Errorf("decode applied host egress epoch: %w", err)
	}
	if epoch.Digest == record.Digest {
		record.Epoch = epoch.Epoch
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
	// Read before the transaction: a flush after it changes the epoch.
	epoch, err := firewall.EgressEpoch()
	if err != nil {
		return err
	}
	if err := firewall.nft(ctx, script); err != nil && !firewall.nothingToRemove(err, record) {
		return fmt.Errorf("apply host egress rules: %w", err)
	}
	content, err := json.Marshal(egressEpoch{Digest: record.Digest, Epoch: epoch})
	if err != nil {
		return err
	}
	if err := safefs.WriteFile(firewall.file(egressEpochName), append(content, '\n'), safefs.Options{
		Mode: 0o644, ExactMode: true, Durability: safefs.BestEffort}); err != nil {
		return fmt.Errorf("record applied host egress epoch: %w", err)
	}
	content, err = json.Marshal(record)
	if err != nil {
		return err
	}
	if err := safefs.WriteFile(firewall.path(), append(content, '\n'), safefs.Options{
		Mode: 0o644, ExactMode: true, Durability: safefs.BestEffort}); err != nil {
		return fmt.Errorf("record applied host egress rules: %w", err)
	}
	return nil
}
