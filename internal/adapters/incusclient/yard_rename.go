package incusclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/Subyard/Subyard/internal/domain"
)

// yardMarkerObjects are the yard's project and instance as one read sees
// them; an absent object has nothing to relabel.
type yardMarkerObjects struct {
	project      *api.Project
	projectETag  string
	instance     *api.Instance
	instanceETag string
	projectName  string
}

func (client *Client) readYardMarkers(ctx context.Context, project, instance string) (incus.InstanceServer, yardMarkerObjects, error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return nil, yardMarkerObjects{}, err
	}
	if err := client.validateServerExtensions(server); err != nil {
		return nil, yardMarkerObjects{}, err
	}
	objects := yardMarkerObjects{projectName: project}
	objects.project, objects.projectETag, err = server.GetProject(project)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return server, objects, nil
	}
	if err != nil {
		return nil, objects, normalizeError("read yard project markers", err)
	}
	objects.instance, objects.instanceETag, err = server.UseProject(project).GetInstance(instance)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		objects.instance = nil
		return server, objects, nil
	}
	if err != nil {
		return nil, objects, normalizeError("read yard instance marker", err)
	}
	return server, objects, nil
}

// refusals are every marker the relabel cannot move, collected
// independently: a foreign project or instance owner and an invalid or
// foreign installation context.
func (objects yardMarkerObjects) refusals(instance, old, renamed string) error {
	var refusals []error
	if objects.project != nil {
		changed, err := renameProjectMarkers(maps.Clone(objects.project.Config), old, renamed)
		if err != nil {
			refusals = append(refusals, fmt.Errorf("project %s: %w", objects.projectName, err))
		} else if changed && objects.projectETag == "" {
			refusals = append(refusals, fmt.Errorf("project %s has no ETag; its markers cannot be updated safely", objects.projectName))
		}
	}
	if objects.instance != nil {
		switch name := objects.instance.Config["user.subyard.name"]; name {
		case renamed:
		case old:
			if objects.instanceETag == "" {
				refusals = append(refusals, fmt.Errorf("instance %s/%s has no ETag; its marker cannot be updated safely", objects.projectName, instance))
			}
		default:
			refusals = append(refusals, fmt.Errorf("instance %s/%s belongs to yard %s (user.subyard.name)", objects.projectName, instance, domain.MigrationDiagnosticValue(name)))
		}
	}
	return domain.CollectRefusals(refusals...)
}

// InspectYardMarkers is the rename preflight of RenameYardMarkers: it reports
// whether the project or instance exists and every refusal the relabel would
// meet, without writing.
func (client *Client) InspectYardMarkers(ctx context.Context, project, instance, old, renamed string) (bool, error) {
	_, objects, err := client.readYardMarkers(ctx, project, instance)
	if err != nil {
		return false, err
	}
	return objects.project != nil || objects.instance != nil, objects.refusals(instance, old, renamed)
}

// RenameYardMarkers moves the Incus ownership markers of a renamed yard from
// old to renamed under each object's ETag. A marker that already names the
// renamed yard is kept and an object that no longer exists has nothing to
// move, so a resumed rename converges; a foreign owner, which the preflight
// refused, still refuses.
func (client *Client) RenameYardMarkers(ctx context.Context, project, instance, old, renamed string) error {
	server, objects, err := client.readYardMarkers(ctx, project, instance)
	if err != nil {
		return err
	}
	if err := objects.refusals(instance, old, renamed); err != nil {
		return err
	}
	if objects.project != nil {
		updated := maps.Clone(objects.project.Config)
		changed, err := renameProjectMarkers(updated, old, renamed)
		if err != nil {
			return fmt.Errorf("project %s: %w", project, err)
		}
		if changed {
			if objects.projectETag == "" {
				return errors.New("yard project marker update requires an ETag")
			}
			request := objects.project.Writable()
			request.Config = updated
			if err := server.UpdateProject(project, request, objects.projectETag); err != nil {
				return normalizeError("rename yard project markers", err)
			}
		}
	}
	if objects.instance == nil || objects.instance.Config["user.subyard.name"] == renamed {
		return nil
	}
	if objects.instanceETag == "" {
		return errors.New("yard instance marker update requires an ETag")
	}
	request := objects.instance.Writable()
	request.Config = maps.Clone(objects.instance.Config)
	request.Config["user.subyard.name"] = renamed
	operation, err := server.UseProject(project).UpdateInstance(instance, request, objects.instanceETag)
	if err != nil {
		return normalizeError("rename yard instance marker", err)
	}
	return operation.Wait()
}

// renameProjectMarkers rewrites the project owner markers in place.
func renameProjectMarkers(config map[string]string, old, renamed string) (bool, error) {
	changed := false
	var refusals []error
	if name, present := config["user.subyard.yard_name"]; present {
		switch name {
		case renamed:
		case old:
			config["user.subyard.yard_name"] = renamed
			changed = true
		default:
			refusals = append(refusals, fmt.Errorf("project belongs to yard %s (user.subyard.yard_name)", domain.MigrationDiagnosticValue(name)))
		}
	}
	if raw := config["user.subyard.context"]; raw != "" {
		var owner domain.Context
		switch err := json.Unmarshal([]byte(raw), &owner); {
		case err != nil:
			refusals = append(refusals, errors.New("invalid installation context marker"))
		case owner.YardName == renamed:
		case owner.YardName != old:
			refusals = append(refusals, fmt.Errorf("installation context belongs to yard %s", domain.MigrationDiagnosticValue(owner.YardName)))
		default:
			owner.YardName = renamed
			if owner.Paths.ConfigHome != "" && owner.Paths.StateDir == filepath.Join(owner.Paths.ConfigHome, "yards", old, "projects") {
				owner.Paths.StateDir = filepath.Join(owner.Paths.ConfigHome, "yards", renamed, "projects")
			}
			encoded, err := json.Marshal(owner)
			if err != nil {
				return false, err
			}
			config["user.subyard.context"] = string(encoded)
			changed = true
		}
	}
	if err := domain.CollectRefusals(refusals...); err != nil {
		return false, err
	}
	return changed, nil
}

const networkACLYardKey = "user.subyard.yard"

// aclOwnerRefusal reports an ACL whose owner label is neither name.
func aclOwnerRefusal(name, label, old, renamed string) error {
	if label == old || label == renamed {
		return nil
	}
	return fmt.Errorf("network ACL %s belongs to yard %s (%s)", name, domain.MigrationDiagnosticValue(label), networkACLYardKey)
}

// InspectNetworkACLOwner is the rename preflight of RelabelNetworkACLOwner.
func (client *Client) InspectNetworkACLOwner(ctx context.Context, name, old, renamed string) error {
	server, err := client.networkServer(ctx)
	if err != nil {
		return err
	}
	acl, etag, err := server.UseProject(defaultProject).GetNetworkACL(name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return normalizeError("read network ACL "+name, err)
	}
	if err := aclOwnerRefusal(name, acl.Config[networkACLYardKey], old, renamed); err != nil {
		return err
	}
	if acl.Config[networkACLYardKey] == old && etag == "" {
		return fmt.Errorf("network ACL %s has no ETag; its owner label cannot be updated safely", name)
	}
	return nil
}

// RelabelNetworkACLOwner moves the owner label of a renamed yard's network
// ACL under its ETag; an absent ACL or one that already names the renamed
// yard is done.
func (client *Client) RelabelNetworkACLOwner(ctx context.Context, name, old, renamed string) error {
	server, err := client.networkServer(ctx)
	if err != nil {
		return err
	}
	projectServer := server.UseProject(defaultProject)
	acl, etag, err := projectServer.GetNetworkACL(name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return normalizeError("read network ACL "+name, err)
	}
	label := acl.Config[networkACLYardKey]
	if err := aclOwnerRefusal(name, label, old, renamed); err != nil || label == renamed {
		return err
	}
	if etag == "" {
		return errors.New("network ACL owner label update requires an ETag")
	}
	request := acl.Writable()
	request.Config = maps.Clone(acl.Config)
	request.Config[networkACLYardKey] = renamed
	if err := projectServer.UpdateNetworkACL(name, request, etag); err != nil {
		return normalizeError("relabel network ACL "+name, err)
	}
	return nil
}
