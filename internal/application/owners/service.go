package owners

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"time"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/ports"
)

// Routes is what one session learned about owner yards that no registration
// names: the settings of routed yards by "<HostID>/<yard>", and owners found
// through legacy registrations by HostID.
type Routes struct {
	Yards      map[string]config.Loaded
	Discovered map[string]ownerinventory.Connection
}

func NewRoutes() Routes {
	return Routes{Yards: make(map[string]config.Loaded), Discovered: make(map[string]ownerinventory.Connection)}
}

// Clone separates an operation's routes from those of its session.
func (routes Routes) Clone() Routes {
	return Routes{Yards: maps.Clone(routes.Yards), Discovered: maps.Clone(routes.Discovered)}
}

// Service observes the inventories of the local and the registered owners and
// routes yards and projects to them.
type Service struct {
	Clock  ports.Clock
	Routes Routes
	// LoadYard loads a registered yard's settings for the operator of base.
	LoadYard func(name string, base config.Loaded) (config.Loaded, error)
	Remotes  func(config.Loaded) ports.RemoteControl
	SSH      func() ownerinventory.SSH
	// AdmitWrite admits a refresh that stores trusted owner metadata.
	AdmitWrite     func(context.Context, config.Loaded) (func(), error)
	Incus          func() ports.IncusReader
	LocalAddresses func() ([]netip.Addr, error)
	YardID         func(domain.Context) string
	// YardRole is the infrastructure service an instance runs, if any.
	YardRole func(yard domain.Context, uuid string) (role, service, pool string, err error)
	// ServedReadiness is the yard's condensed check for a controller.
	ServedReadiness func(domain.Context, ports.InstanceInfo) *domain.OwnerYardReadiness
	// ExplicitYard reports whether the operator selected this yard by name.
	ExplicitYard func(name string) bool
	Aliases      func(context.Context, config.Loaded) ownerinventory.AliasRegistrations
	WarnAdoption func(message string)
	// WarnSkippedYard reports a registration that a listing leaves out.
	WarnSkippedYard func(name, reason string)
}

func (service Service) now() time.Time {
	if service.Clock != nil {
		return service.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

func (service Service) loadYardContext(name string, base config.Loaded) (domain.Context, error) {
	loaded, err := service.LoadYard(name, base)
	return loaded.Context, err
}

// LoadError renders a configuration load refusal through the single
// config renderer, so inventory warnings never print values or absolute paths.
type LoadError struct {
	Prefix, Home string
	Cause        error
}

func YardLoadError(name, home string, cause error) error {
	label := "a registered yard"
	if domain.SafeName(name) {
		label = fmt.Sprintf("%q", name)
	}
	return LoadError{Prefix: "load yard " + label, Home: home, Cause: cause}
}

func (err LoadError) Error() string {
	return err.Prefix + ": " + config.Diagnose(err.Home, err.Cause).Message("an input is invalid or unavailable")
}

func (err LoadError) Unwrap() error { return err.Cause }
