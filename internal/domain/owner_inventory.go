package domain

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

const OwnerInventorySchema = 1

type OwnerProject struct {
	ProjectID       string `json:"projectId"`
	IdentityVersion int    `json:"identityVersion,omitempty"`
	Name            string `json:"name"`
	Mode            string `json:"mode"`
	Target          string `json:"target"`
	SourceKey       string `json:"sourceKey,omitempty"`
}

type OwnerYard struct {
	// ID is the optional stable yard identity; it survives a rename, so a
	// controller can follow the yard to its new name.
	ID                   string            `json:"id,omitempty"`
	Role                 string            `json:"role,omitempty"`
	Service              string            `json:"service,omitempty"`
	Pool                 string            `json:"pool,omitempty"`
	Name                 string            `json:"name"`
	Kind                 string            `json:"kind"`
	Instance             string            `json:"instance"`
	State                string            `json:"state"`
	StartState           StartState        `json:"startState,omitempty"`
	WaitingForAddresses  []string          `json:"waitingForAddresses,omitempty"`
	DeferredPublications []string          `json:"deferredPublications,omitempty"`
	SSHPort              int               `json:"sshPort"`
	DevUser              string            `json:"devUser"`
	YardImageRef         YardImageRef      `json:"yardImageRef,omitempty"`
	ResolvedYardImage    ResolvedYardImage `json:"resolvedYardImage,omitempty"`
	Projects             []OwnerProject    `json:"projects"`
	// Readiness is the owner's last check of the yard, served under
	// capability yard-readiness-v1; reasons stay in the yard's own status.
	Readiness *OwnerYardReadiness `json:"readiness,omitempty"`
}

// OwnerYardReadiness counts what the owner's last check of a yard found. Its
// freshness is the owner's view; the digest changes when the findings do.
type OwnerYardReadiness struct {
	Freshness    string     `json:"freshness"`
	ObservedAt   *time.Time `json:"observedAt,omitempty"`
	Findings     int        `json:"findings"`
	Unknown      int        `json:"unknown"`
	SecurityFail bool       `json:"securityFail,omitempty"`
	Digest       string     `json:"digest,omitempty"`
}

// Freshness values of an owner's yard check.
const (
	ReadinessAbsent   = "absent"
	ReadinessOutdated = "outdated"
	ReadinessStale    = "stale"
	ReadinessCurrent  = "current"
)

// Validate checks the shape a controller trusts.
func (readiness OwnerYardReadiness) Validate() error {
	checked := readiness.ObservedAt != nil && !readiness.ObservedAt.IsZero() && len(readiness.Digest) == 64 &&
		strings.Trim(readiness.Digest, "0123456789abcdef") == ""
	switch {
	case readiness.Findings < 0 || readiness.Findings > 1<<16 || readiness.Unknown < 0 || readiness.Unknown > 1<<16:
		return errors.New("readiness counts are out of range")
	case readiness.Freshness == ReadinessAbsent:
		if readiness != (OwnerYardReadiness{Freshness: ReadinessAbsent}) {
			return errors.New("an absent check carries no results")
		}
	case readiness.Freshness != ReadinessOutdated && readiness.Freshness != ReadinessStale && readiness.Freshness != ReadinessCurrent:
		return fmt.Errorf("unknown readiness freshness %q", readiness.Freshness)
	case !checked:
		return errors.New("a readiness check needs observedAt and a digest")
	}
	return nil
}

type OwnerInventory struct {
	Schema     int         `json:"schema"`
	HostID     string      `json:"hostId"`
	ObservedAt time.Time   `json:"observedAt"`
	Yards      []OwnerYard `json:"yards"`
}

func (inventory OwnerInventory) Validate() error {
	if inventory.Schema != OwnerInventorySchema {
		return fmt.Errorf("unsupported owner inventory schema %d", inventory.Schema)
	}
	if !SafeID(inventory.HostID) || strings.ContainsAny(inventory.HostID, `/\`) {
		return fmt.Errorf("invalid owner HostID %q", inventory.HostID)
	}
	if inventory.ObservedAt.IsZero() {
		return errors.New("owner inventory observedAt is required")
	}
	if len(inventory.Yards) > 1024 {
		return errors.New("owner inventory has too many yards")
	}
	yards := make(map[string]struct{}, len(inventory.Yards))
	projects := make(map[string]struct{})
	for _, yard := range inventory.Yards {
		if yard.Role != "" && yard.Role != "infrastructure-service" || (yard.Role == "infrastructure-service") != (yard.Service != "" && yard.Pool != "") || yard.Service != "" && !SafeName(yard.Service) || yard.Pool != "" && !SafeName(yard.Pool) {
			return errors.New("invalid owner yard service role")
		}

		if (yard.StartState != "" && yard.StartState != StartWaitingForAddress) ||
			(yard.StartState == StartWaitingForAddress) != (len(yard.WaitingForAddresses) != 0) ||
			len(yard.WaitingForAddresses) > 1024 {
			return fmt.Errorf("invalid start readiness for owner yard %q", yard.Name)
		}
		for _, address := range yard.WaitingForAddresses {
			if _, err := netip.ParseAddr(address); err != nil {
				return fmt.Errorf("invalid waiting address for owner yard %q", yard.Name)
			}
		}
		if !SafeName(yard.Name) {
			return fmt.Errorf("invalid owner yard name %q", yard.Name)
		}
		if _, duplicate := yards[yard.Name]; duplicate {
			return fmt.Errorf("duplicate owner yard %q", yard.Name)
		}
		yards[yard.Name] = struct{}{}
		if yard.ID != "" && !OwnerYardIDShape(yard.ID) {
			return fmt.Errorf("invalid ID for owner yard %q", yard.Name)
		}
		if yard.Readiness != nil {
			if err := yard.Readiness.Validate(); err != nil {
				return fmt.Errorf("invalid readiness for owner yard %q: %w", yard.Name, err)
			}
		}
		if yard.Kind != string(YardContainer) && yard.Kind != string(YardVM) {
			return fmt.Errorf("invalid kind for owner yard %q", yard.Name)
		}
		if !SafeName(yard.Instance) || !SafeName(yard.DevUser) ||
			yard.SSHPort < 1 || yard.SSHPort > 65535 {
			return fmt.Errorf("invalid runtime facts for owner yard %q", yard.Name)
		}
		if len(yard.Projects) > 100000 {
			return fmt.Errorf("owner yard %q has too many projects", yard.Name)
		}
		projectIDs := make(map[string][]string, len(yard.Projects))
		projectNames := make(map[string]string, len(yard.Projects))
		for _, project := range yard.Projects {
			if !SafeID(project.ProjectID) || !SafeProjectName(project.Name) {
				return fmt.Errorf("invalid project identity in owner yard %q", yard.Name)
			}
			if project.IdentityVersion != 0 && project.IdentityVersion != 2 {
				return fmt.Errorf("invalid project identity version in owner yard %q", yard.Name)
			}
			if project.IdentityVersion == 2 && project.ProjectID != project.Name {
				return fmt.Errorf("invalid canonical project identity in owner yard %q", yard.Name)
			}
			if project.SourceKey != "" {
				if len(project.SourceKey) != 64 ||
					strings.Trim(project.SourceKey, "0123456789abcdef") != "" {
					return fmt.Errorf("invalid project source key in owner yard %q", yard.Name)
				}
			}
			key := yard.Name + "\x00" + project.ProjectID
			if _, duplicate := projects[key]; duplicate {
				return fmt.Errorf("duplicate project %q in owner yard %q", project.ProjectID, yard.Name)
			}
			projects[key] = struct{}{}
			idKey := ProjectNameKey(project.ProjectID)
			projectIDs[idKey] = append(projectIDs[idKey], project.ProjectID)
			if project.Mode == "" || strings.ContainsAny(project.Mode, "\r\n\t") ||
				strings.ContainsAny(project.Target, "\r\n\t") {
				return fmt.Errorf("invalid project fields in owner yard %q", yard.Name)
			}
		}
		for _, project := range yard.Projects {
			nameKey := ProjectNameKey(project.Name)
			if owner, duplicate := projectNames[nameKey]; duplicate && owner != project.ProjectID {
				return fmt.Errorf(
					"duplicate project name %q in owner yard %q",
					project.Name, yard.Name,
				)
			}
			projectNames[nameKey] = project.ProjectID
			for _, owner := range projectIDs[nameKey] {
				if owner != project.ProjectID {
					return fmt.Errorf(
						"project name %q shadows project %q in owner yard %q",
						project.Name, owner, yard.Name,
					)
				}
			}
		}
	}
	return nil
}

var ownerYardIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// OwnerYardIDShape reports whether a value has the stable yard ID form.
func OwnerYardIDShape(value string) bool { return ownerYardIDPattern.MatchString(value) }
