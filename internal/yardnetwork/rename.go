package yardnetwork

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// RenameNetwork is what a yard rename must do with the host network policy
// before its commit point.
type RenameNetwork struct {
	// Keyed reports that the policy or the yard's ACL still names the yard
	// by name; the rename keys them by its stable ID.
	Keyed bool
	// Refusals are the independent reasons the rename cannot key them.
	Refusals []error
}

// RenameReadiness reports whether the policy and the network ACL of yard y
// still name it by name, and refuses what a rename could not key by ID
// before its commit point: a yard whose identity record and instance marker
// differ, and a running yard whose ACL carries its name, which Incus keeps
// unchanged until the yard restarts.
func (s Service) RenameReadiness(ctx context.Context, y Yard) (RenameNetwork, error) {
	keyed, ok := s.Host.(IDKeyedHost)
	if !ok || keyed.Writable == nil {
		return RenameNetwork{}, errors.New("yard rename requires the stable-ID network policy host")
	}
	raw, err := keyed.Host.ReadPolicy(ctx)
	if err != nil {
		return RenameNetwork{}, err
	}
	label, running, err := keyed.ACLLabel(ctx, y)
	if err != nil {
		return RenameNetwork{}, err
	}
	result := RenameNetwork{Keyed: slices.Contains(policyKeys(raw.Policy), y.Name) || label == y.Name}
	if !result.Keyed {
		return result, nil
	}
	writable, err := keyed.Writable(ctx)
	if err != nil {
		return RenameNetwork{}, fmt.Errorf("read stable yard IDs for the network policy: %w", err)
	}
	if writable[y.Name] == "" {
		result.Refusals = append(result.Refusals, fmt.Errorf("the network policy names yard %s, whose instance does not carry its stable yard ID; run yard -Y %s init, then retry", y.Name, y.Name))
	}
	if label == y.Name && running {
		result.Refusals = append(result.Refusals, fmt.Errorf("the network ACL of running isolated yard %s carries its name, which Incus keeps until the yard restarts; restart it with yard -Y %s stop and yard -Y %s start, then retry", y.Name, y.Name, y.Name))
	}
	return result, nil
}

// KeyYardByID writes the policy keyed by stable yard ID and labels the
// stopped yard's network ACL with its ID. Both stay valid for the yard under
// its old name, so a rename can run it before its commit point.
func (s Service) KeyYardByID(ctx context.Context, y Yard) error {
	keyed, ok := s.Host.(IDKeyedHost)
	if !ok || keyed.Writable == nil {
		return errors.New("yard rename requires the stable-ID network policy host")
	}
	if s.Lock == nil {
		return errors.New("host network policy lock is required")
	}
	release, err := s.Lock.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	raw, err := keyed.Host.ReadPolicy(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(policyKeys(raw.Policy), y.Name) {
		stored, err := keyed.ReadPolicy(ctx)
		if err != nil {
			return err
		}
		if _, err := keyed.WritePolicy(ctx, stored, stored.Policy); err != nil {
			return err
		}
	}
	return keyed.RelabelStopped(ctx, y, s.Guard)
}
