package incusclient

import (
	"context"
	"maps"
	"net/netip"

	"github.com/Subyard/Subyard/internal/ownerpublication"
	"github.com/Subyard/Subyard/internal/ports"
)

// ReconcilePublications atomically changes only validated optional publications.
// It does not change power, and a failed restore leaves the durable receipt intact.
func (client *Client) ReconcilePublications(ctx context.Context, project, name string, contracts []ownerpublication.Contract, addresses []netip.Addr, beforeWrite ...func() error) ([]string, error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return nil, err
	}
	if err = client.validateServerExtensions(server); err != nil {
		return nil, err
	}
	server = server.UseProject(project)
	instance, etag, err := server.GetInstance(name)
	if err != nil {
		return nil, normalizeError("get publication instance", err)
	}
	config, devices, waiting, err := ownerpublication.Plan(instanceInfo(project, instance), contracts, addresses)
	if err != nil {
		return nil, err
	}
	if maps.Equal(config, instance.Config) && maps.EqualFunc(devices, instance.Devices, func(left, right map[string]string) bool {
		return maps.Equal(left, right)
	}) {
		return waiting, nil
	}
	for _, check := range beforeWrite {
		if err := check(); err != nil {
			return nil, err
		}
	}
	instance.Config, instance.Devices = config, devices
	operation, err := server.UpdateInstance(name, instance.Writable(), etag)
	if err != nil {
		return nil, normalizeError("update optional publication", err)
	}
	if err = operation.Wait(); err != nil {
		return nil, normalizeOperationError("wait for optional publication update", operation.Get(), err)
	}
	return waiting, nil
}

// RemoveInstanceEntries deletes only the entries chosen from the instance read
// it writes against, so a concurrent change fails the ETag instead of widening it.
func (client *Client) RemoveInstanceEntries(ctx context.Context, project, name string, selectEntries func(ports.InstanceInfo) ([]string, []string, error)) error {
	server, err := client.connect(ctx, true)
	if err != nil {
		return err
	}
	if err = client.validateServerExtensions(server); err != nil {
		return err
	}
	server = server.UseProject(project)
	instance, etag, err := server.GetInstance(name)
	if err != nil {
		return normalizeError("get instance", err)
	}
	keys, devices, err := selectEntries(instanceInfo(project, instance))
	if err != nil || len(keys)+len(devices) == 0 {
		return err
	}
	instance.Config, instance.Devices = maps.Clone(instance.Config), maps.Clone(instance.Devices)
	for _, key := range keys {
		delete(instance.Config, key)
	}
	for _, device := range devices {
		delete(instance.Devices, device)
	}
	operation, err := server.UpdateInstance(name, instance.Writable(), etag)
	if err != nil {
		return normalizeError("remove instance entries", err)
	}
	if err = operation.Wait(); err != nil {
		return normalizeOperationError("wait for instance entry removal", operation.Get(), err)
	}
	return nil
}
