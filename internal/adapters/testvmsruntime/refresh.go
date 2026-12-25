package testvmsruntime

import (
	"context"
	"errors"
)

// RefreshBase builds a new immutable generation without acquiring or replacing a
// lease. Publication is serialized with allocation and GC; existing base pins
// and the prior current base survive failure.
func (rt *Runtime) RefreshBase(ctx context.Context, store LeaseStore, name string, images ...string) error {
	rt.prepareDefaults()
	image := ""
	if len(images) > 1 {
		return errors.New("refresh accepts one image")
	}
	if len(images) == 1 {
		image = images[0]
	}
	if err := ValidateImage(image); err != nil {
		return err
	}
	spec, err := rt.Config.EnvironmentSpec(name)
	if err != nil {
		return err
	}
	if name == EnvironmentAndroid && imageArchitecture() != "x86_64" {
		return errors.New("android-test requires x86_64")
	}
	selected := *rt
	selected.Config, err = rt.Config.withImage(image)
	if err != nil {
		return err
	}
	rt = &selected
	spec.Image = image
	ctx, cancel := context.WithTimeout(ctx, ProvisioningTTL-provisioningSafetyMargin)
	defer cancel()
	return imageBuildLock(ctx, rt.imageRegistryPath()+".lock", func() error {
		pinned, err := rt.pinnedRecipeRuntime()
		if err != nil {
			return err
		}
		rt = pinned
		registry, err := rt.imageRegistry()
		if err != nil {
			return err
		}
		if rt.Now().Before(registry.RetryAfter) {
			return errors.New("builder cleanup retry is scheduled")
		}
		if err := writeJSONAtomic(rt.imageRegistryPath(), registry); err != nil {
			return err
		}
		if registry.Build != nil {
			if err := rt.cleanupImageBuild(ctx, store, &registry); err != nil {
				return rt.deferBuilderCleanup(&registry, err)
			}
		}
		recipe, err := rt.recipeDigest(name)
		if err != nil {
			return err
		}
		previous := append([]BaseImage(nil), registry.Bases...)
		built, err := rt.buildBase(ctx, store, LeaseGrant{Environment: &spec}, &registry, recipe)
		if err != nil {
			if errors.Is(err, errPublishedBuilderCleanup) {
				return err
			}
			registry.Bases = previous
			registry.LastError = "base_build_failed"
			var capacity *CapacityError
			if errors.As(err, &capacity) && (capacity.Resource == "memory" || capacity.Resource == "disk") {
				registry.LastError = "capacity_" + capacity.Resource
			}
			if capacity == nil {
				registry.deferBuild(recipe, rt.Now())
			}
			return errors.Join(err, writeJSONAtomic(rt.imageRegistryPath(), registry))
		}
		registry.Bases = append(registry.Bases, built)
		registry.LastError = ""
		delete(registry.BuildRetries, recipe)
		return writeJSONAtomic(rt.imageRegistryPath(), registry)
	})
}
