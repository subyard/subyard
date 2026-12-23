package domain

import (
	"math"
	"time"
)

// SSHAgentMaxTTL is the largest lifetime accepted by OpenSSH ssh-add's signed-second parser.
const SSHAgentMaxTTL = time.Duration(math.MaxInt32) * time.Second

// SSHAgentStatus is the observed SSH signing grant of one yard.
type SSHAgentStatus struct {
	State            string    `json:"state"`
	ExpiresAt        time.Time `json:"expiresAt,omitzero"`
	RemainingSeconds int64     `json:"remainingSeconds,omitempty"`
}
