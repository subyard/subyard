package projects

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/application"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

var environmentControlKeys = map[string]struct{}{
	"PROFILE_NAME": {}, "PROJECT_ENV_BASE_IMAGE": {}, "CACHES": {}, "DEVICES": {}, "OPTIONAL_FEATURES": {},
	"IMAGE_DOCKERFILE": {}, "IMAGE_CONTEXT": {}, "IMAGE_TAG": {}, "ENV_MOUNTS": {},
	"YARD_MOUNTS": {}, "YARD_CAPS": {}, "YARD_DEVICES": {},
}

// LoadEnvironmentProfile reads the project environment a profile declares and
// the path of its protected operator input, if there is one.
func LoadEnvironmentProfile(
	root string,
	name string,
	base map[string]string,
) (application.ProjectEnvironmentProfile, string, error) {
	if !domain.SafeName(name) {
		return application.ProjectEnvironmentProfile{}, "", fmt.Errorf("invalid project profile %q", name)
	}
	pkg, err := profile.ResolvePackage(root, name)
	if err != nil {
		return application.ProjectEnvironmentProfile{}, "", err
	}
	if pkg.Config == nil {
		return application.ProjectEnvironmentProfile{}, "", fmt.Errorf("unknown project profile %q", name)
	}
	declared, err := config.ProfileValues(pkg.Config, nil)
	if err != nil {
		return application.ProjectEnvironmentProfile{}, "", err
	}
	values, err := config.ProfileValues(pkg.Config, base)
	if err != nil {
		return application.ProjectEnvironmentProfile{}, "", err
	}
	public := make(map[string]string)
	for key := range declared {
		if _, control := environmentControlKeys[key]; !control {
			public[key] = values[key]
		}
	}
	profile := application.ProjectEnvironmentProfile{
		BaseImage: values["PROJECT_ENV_BASE_IMAGE"], Dockerfile: values["IMAGE_DOCKERFILE"],
		Context: values["IMAGE_CONTEXT"], Image: values["IMAGE_TAG"],
		Caches: strings.Fields(values["CACHES"]), Features: strings.Fields(values["OPTIONAL_FEATURES"]),
		Devices: strings.Fields(values["DEVICES"]), Mounts: strings.Fields(values["ENV_MOUNTS"]),
		Environment: public,
	}
	if profile.Dockerfile != "" && profile.Context == "" {
		profile.Context = filepath.Dir(profile.Dockerfile)
	}
	secretsRoot := base["SUBYARD_CONFIG_SECRETS_DIR"]
	if secretsRoot == "" {
		return application.ProjectEnvironmentProfile{}, "",
			errors.New("operator secret directory is required")
	}
	secret := filepath.Join(secretsRoot, "profiles", name, "profile.env")
	info, statErr := os.Lstat(secret)
	if errors.Is(statErr, os.ErrNotExist) {
		secret = ""
	} else if statErr != nil {
		return application.ProjectEnvironmentProfile{}, "", statErr
	} else if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return application.ProjectEnvironmentProfile{}, "", errors.New("profile.env must be a regular non-symlink file")
	}
	return profile, secret, nil
}
