package domain

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type YardRef struct {
	HostID   string `json:"hostId"`
	YardName string `json:"yardName"`
}

func (ref YardRef) Validate() error {
	if !SafeID(ref.HostID) || strings.ContainsAny(ref.HostID, `/\`) {
		return fmt.Errorf("invalid owner HostID %q", ref.HostID)
	}
	if !SafeName(ref.YardName) {
		return fmt.Errorf("invalid yard name %q", ref.YardName)
	}
	return nil
}

func (ref YardRef) String() string {
	return ref.HostID + "/" + ref.YardName
}

// ClientMachineName is the name of a yard in a client that lists machines by
// name. It is false when the name has more than limit characters or one that
// is not a-z, 0-9, '.', '_' or '-' after a letter or digit.
func ClientMachineName(ref YardRef, limit int) (string, bool) {
	name := strings.ToLower(ref.HostID + "-" + ref.YardName)
	return name, len(name) <= limit && SafeName(strings.ReplaceAll(name, ".", "-"))
}

type YardSelector struct {
	HostID   string
	YardName string
}

func ParseYardSelector(value string) (YardSelector, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return YardSelector{}, errors.New("yard selector is required")
	}
	parts := strings.Split(value, "/")
	switch len(parts) {
	case 1:
		if !SafeName(parts[0]) {
			return YardSelector{}, fmt.Errorf("invalid yard selector %q", value)
		}
		return YardSelector{YardName: parts[0]}, nil
	case 2:
		ref := YardRef{HostID: parts[0], YardName: parts[1]}
		if err := ref.Validate(); err != nil {
			return YardSelector{}, fmt.Errorf("invalid yard selector %q: %w", value, err)
		}
		return YardSelector(ref), nil
	default:
		return YardSelector{}, fmt.Errorf("invalid yard selector %q", value)
	}
}

// YardOwner is the installed account. Physical session and owner-service guards
// address it. Provisioning, resource scope and desired configuration retain
// their own inputs.
type YardOwner struct {
	User     string
	UID      int
	Profiles string
}

// Apply addresses an adapter context to the account.
func (owner YardOwner) Apply(values map[string]string) {
	values["DEV_USER"], values["DEV_UID"] = owner.User, strconv.Itoa(owner.UID)
	values["ENVIRONMENT_PROFILES"] = owner.Profiles
}
