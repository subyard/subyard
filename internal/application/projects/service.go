// Package projects holds the use cases of the projects registered in yards:
// selection, preparation, admission, copy, export and removal.
package projects

import (
	"github.com/Subyard/Subyard/internal/application/owners"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
)

// Service resolves and changes the projects of the selected operator.
type Service struct {
	RepositoryRoot string
	// WorkingDir resolves a relative host path; empty leaves it to the process.
	WorkingDir string
	Owners     owners.Service
	// ExplicitYard reports whether the operator selected the yard by name.
	ExplicitYard func() bool
}

func (service Service) loadYardContext(name string, base config.Loaded) (domain.Context, error) {
	loaded, err := service.Owners.LoadYard(name, base)
	return loaded.Context, err
}
