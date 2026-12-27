package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/profile"
)

// YardDeclaration is one selected profile's evaluated profile.conf.
type YardDeclaration struct {
	Path   string
	Values map[string]string
}

// SelectedYardDeclarations evaluates the own profile.conf of each profile in
// ENVIRONMENT_PROFILES, the only source of YARD_MOUNTS, YARD_CAPS and
// YARD_DEVICES: operator values for them never reach the evaluation. A
// resource-only profile declares nothing. resolve finds a package by name.
// Every independent refusal is returned, in selection order.
func SelectedYardDeclarations(environment map[string]string, resolve func(string) (profile.Package, error)) ([]YardDeclaration, []error) {
	base := make(map[string]string, len(environment))
	for key, value := range environment {
		base[key] = value
	}
	for _, name := range []string{"YARD_MOUNTS", "YARD_CAPS", "YARD_DEVICES"} {
		delete(base, name)
	}
	var declarations []YardDeclaration
	var refusals []error
	for _, name := range strings.Fields(base["ENVIRONMENT_PROFILES"]) {
		if !domain.SafeName(name) {
			refusals = append(refusals, fmt.Errorf("invalid ENVIRONMENT_PROFILES entry %q", name))
			continue
		}
		pkg, err := resolve(name)
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		if pkg.Config == nil && len(pkg.Resources) != 0 {
			continue
		}
		if pkg.Config == nil {
			refusals = append(refusals, fmt.Errorf("profile %q configuration is missing", name))
			continue
		}
		values, err := ProfileValues(pkg.Config, base)
		if err != nil {
			refusals = append(refusals, err)
			continue
		}
		declarations = append(declarations, YardDeclaration{Path: pkg.Config.Path, Values: values})
	}
	return declarations, refusals
}

// ProfileValues uses the existing assignment evaluator on a bound shipped file.
func ProfileValues(source *profile.Source, base map[string]string) (map[string]string, error) {
	if source == nil {
		return nil, nil
	}
	data, err := source.Read()
	if err != nil {
		return nil, err
	}
	return EvaluateAssignments(bytes.NewReader(data), source.Path, base)
}

func ProfileProvisionBinding(pkg profile.Package, base map[string]string) (profile.ProvisionBinding, error) {
	binding, err := pkg.BindProvision()
	if err != nil {
		return profile.ProvisionBinding{}, err
	}
	// Current provision hooks consume the shared static-delivery and download helpers. Bind
	// them with the resolved package before assessment; older source roots omit them.
	root := filepath.Join(pkg.Root, "..", "..", "..")
	for _, helper := range [][2]string{
		{"agent-skills.py", filepath.Join(root, "config", "skills", "deliver.py")},
		{"download.sh", filepath.Join(root, "scripts", "lib", "download.sh")},
	} {
		if _, err := os.Lstat(helper[1]); err == nil {
			if err := binding.AddSource(helper[0], helper[1]); err != nil {
				return profile.ProvisionBinding{}, err
			}
		} else if !os.IsNotExist(err) {
			return profile.ProvisionBinding{}, err
		}
	}
	declared, err := ProfileValues(pkg.Config, nil)
	if err != nil {
		return profile.ProvisionBinding{}, err
	}
	values, err := ProfileValues(pkg.Config, base)
	if err != nil {
		return profile.ProvisionBinding{}, err
	}
	binding.Environment = make(map[string]string, len(declared))
	for name := range declared {
		binding.Environment[name] = values[name]
	}
	return binding, binding.Check()
}
