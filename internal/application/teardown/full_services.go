package teardown

import (
	"maps"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/uninstall"
)

func (service *Service) captureServices(current config.Loaded, plan uninstall.RecoveryPlan, owners []string, port int, original uninstall.ProducerEvidence) ([]uninstall.RecoveryService, error) {
	if service.ObserveProducers != nil {
		return service.ObserveProducers(current, plan, owners, port)
	}
	environment := maps.Clone(current.Environment)
	environment["SUBYARD_OPERATOR_HOME"] = current.Context.Paths.OperatorHome
	environment["SUBYARD_DISPATCHER_PATH"] = service.DispatcherPath
	return uninstall.CaptureProducers(service.RepositoryRoot, plan, environment, owners, port, original)
}
