package cli

import (
	"maps"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/uninstall"
)

type fullTeardownService = uninstall.RecoveryService

func (service *teardownService) captureCoreServices(current config.Loaded, plan uninstall.RecoveryPlan, owners []string, port int, original uninstall.ProducerEvidence) ([]fullTeardownService, error) {
	if service.ObserveProducers != nil {
		return service.ObserveProducers(current, plan, owners, port)
	}
	environment := maps.Clone(current.Environment)
	environment["SUBYARD_OPERATOR_HOME"] = current.Context.Paths.OperatorHome
	environment["SUBYARD_DISPATCHER_PATH"] = service.DispatcherPath
	return uninstall.CaptureProducers(service.RepositoryRoot, plan, environment, owners, port, original)
}
