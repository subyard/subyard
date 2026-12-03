package incusclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"

	"github.com/Subyard/Subyard/internal/domain"
)

// RenameYardMarkers moves the Incus ownership markers of a renamed yard from
// old to renamed under each object's ETag. A marker that already names the
// renamed yard is kept, so a resumed rename converges; any other value is a
// foreign owner and refuses.
func (client *Client) RenameYardMarkers(ctx context.Context, project, instance, old, renamed string) error {
	server, err := client.connect(ctx, true)
	if err != nil {
		return err
	}
	if err := client.validateServerExtensions(server); err != nil {
		return err
	}
	policy, projectETag, err := server.GetProject(project)
	if err != nil {
		return normalizeError("read yard project markers", err)
	}
	if policy != nil {
		updated := maps.Clone(policy.Config)
		changed, err := renameProjectMarkers(updated, old, renamed)
		if err != nil {
			return fmt.Errorf("project %s: %w", project, err)
		}
		if changed {
			if projectETag == "" {
				return errors.New("yard project marker update requires an ETag")
			}
			request := policy.Writable()
			request.Config = updated
			if err := server.UpdateProject(project, request, projectETag); err != nil {
				return normalizeError("rename yard project markers", err)
			}
		}
	}
	native := server.UseProject(project)
	actual, etag, err := native.GetInstance(instance)
	if err != nil {
		return normalizeError("read yard instance marker", err)
	}
	switch actual.Config["user.subyard.name"] {
	case renamed:
		return nil
	case old:
	default:
		return fmt.Errorf("instance %s/%s belongs to yard %s (user.subyard.name)", project, instance, domain.MigrationDiagnosticValue(actual.Config["user.subyard.name"]))
	}
	if etag == "" {
		return errors.New("yard instance marker update requires an ETag")
	}
	request := actual.Writable()
	request.Config = maps.Clone(actual.Config)
	request.Config["user.subyard.name"] = renamed
	operation, err := native.UpdateInstance(instance, request, etag)
	if err != nil {
		return normalizeError("rename yard instance marker", err)
	}
	return operation.Wait()
}

// renameProjectMarkers rewrites the project owner markers in place.
func renameProjectMarkers(config map[string]string, old, renamed string) (bool, error) {
	changed := false
	if name, present := config["user.subyard.yard_name"]; present {
		switch name {
		case renamed:
		case old:
			config["user.subyard.yard_name"] = renamed
			changed = true
		default:
			return false, fmt.Errorf("project belongs to yard %s (user.subyard.yard_name)", domain.MigrationDiagnosticValue(name))
		}
	}
	if raw := config["user.subyard.context"]; raw != "" {
		var owner domain.Context
		if err := json.Unmarshal([]byte(raw), &owner); err != nil {
			return false, errors.New("invalid installation context marker")
		}
		switch owner.YardName {
		case renamed:
			return changed, nil
		case old:
		default:
			return false, fmt.Errorf("installation context belongs to yard %s", domain.MigrationDiagnosticValue(owner.YardName))
		}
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
	return changed, nil
}
