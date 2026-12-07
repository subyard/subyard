package networkruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/bits"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
	// NFT applies an nft script; it defaults to the host nft.
	NFT func(ctx context.Context, script string) error
	// OwnerUID is the required record owner; it defaults to root.
	OwnerUID *uint32
	// RouteDirectory holds the kernel route tables; it defaults to /proc/net.
	RouteDirectory string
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

// ConnectedPrefixes returns the destinations of the host's up, on-link routes
// on every interface but loopback and bridge: no default, gateway, reject or
// local route. Reading them needs no privilege.
func (firewall EgressFirewall) ConnectedPrefixes(bridge string) ([]netip.Prefix, error) {
	directory := firewall.RouteDirectory
	if directory == "" {
		directory = "/proc/net"
	}
	const up, gateway, reject, local = 0x1, 0x2, 0x200, 0x80000000
	var prefixes []netip.Prefix
	for _, table := range []string{"route", "ipv6_route"} {
		content, err := os.ReadFile(filepath.Join(directory, table))
		if err != nil {
			return nil, fmt.Errorf("read host routes: %w", err)
		}
		for number, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
			fields := strings.Fields(line)
			if table == "route" && number == 0 {
				continue
			}
			prefix, device, flags, err := parseRoute(table, fields)
			if err != nil {
				return nil, fmt.Errorf("parse host route %q: %w", line, err)
			}
			if device == "lo" || device == bridge || flags&up == 0 || flags&(gateway|reject|local) != 0 || prefix.Bits() == 0 {
				continue
			}
			prefixes = append(prefixes, prefix)
		}
	}
	return prefixes, nil
}

// parseRoute reads one /proc/net/route (little-endian IPv4) or
// /proc/net/ipv6_route line.
func parseRoute(table string, fields []string) (netip.Prefix, string, uint64, error) {
	if table == "route" {
		if len(fields) < 8 {
			return netip.Prefix{}, "", 0, errors.New("short IPv4 route")
		}
		destination, err1 := strconv.ParseUint(fields[1], 16, 32)
		flags, err2 := strconv.ParseUint(fields[3], 16, 32)
		mask, err3 := strconv.ParseUint(fields[7], 16, 32)
		if err := errors.Join(err1, err2, err3); err != nil {
			return netip.Prefix{}, "", 0, err
		}
		var address [4]byte
		binary.LittleEndian.PutUint32(address[:], uint32(destination))
		prefix, err := netip.AddrFrom4(address).Prefix(bits.OnesCount32(uint32(mask)))
		return prefix, fields[0], flags, err
	}
	if len(fields) < 10 {
		return netip.Prefix{}, "", 0, errors.New("short IPv6 route")
	}
	raw, err1 := hex.DecodeString(fields[0])
	length, err2 := strconv.ParseUint(fields[1], 16, 8)
	flags, err3 := strconv.ParseUint(fields[8], 16, 32)
	if err := errors.Join(err1, err2, err3); err != nil {
		return netip.Prefix{}, "", 0, err
	}
	address, ok := netip.AddrFromSlice(raw)
	if !ok || !address.Is6() {
		return netip.Prefix{}, "", 0, errors.New("invalid IPv6 destination")
	}
	prefix, err := address.Prefix(int(length))
	return prefix, fields[9], flags, err
}

// ApplyEgress replaces the table in one nft transaction, then records it.
func (firewall EgressFirewall) ApplyEgress(ctx context.Context, script string, record yardnetwork.EgressRecord) error {
	if firewall.NFT == nil && os.Geteuid() != 0 {
		return errors.New("host egress rules require root")
	}
	if err := firewall.nft(ctx, script); err != nil {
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
