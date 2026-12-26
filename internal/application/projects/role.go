package projects

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

// RequireRole refuses a yard whose role keeps work projects out.
func RequireRole(loaded config.Loaded) error {
	if loaded.Environment["ALLOWS_PROJECTS"] == "false" {
		return errors.New("selected yard role does not accept work projects")
	}
	return nil
}

// ValidateTarget refuses a project target that the yard does not offer.
func ValidateTarget(root string, loaded config.Loaded, target string) error {
	if target == "yard" {
		return nil
	}
	if !domain.SafeName(target) {
		return fmt.Errorf("invalid project target %q", target)
	}
	// Remote plans validate selection and package availability on the owner.
	// Inventory routes carry controller configuration, not owner profile state.
	if loaded.Context.AccessKind == domain.AccessRemote {
		return nil
	}
	if loaded.Catalog.RetiredProfile(target) {
		return fmt.Errorf("the profile of project target %q was removed from Subyard, so its environment can only be stopped or removed; to work in the yard itself, add the project again without --target", target)
	}
	if !slices.Contains(strings.Fields(loaded.Environment["ENVIRONMENT_PROFILES"]), target) {
		return fmt.Errorf("project target %q is not active on yard %q", target, loaded.Context.YardName)
	}
	pkg, err := profile.ResolvePackage(root, target)
	if err != nil || pkg.Config == nil {
		return fmt.Errorf("unknown project target %q", target)
	}
	return nil
}
