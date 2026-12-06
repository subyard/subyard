package yardnetwork_test

import (
	. "github.com/Subyard/Subyard/internal/yardnetwork"
	"github.com/Subyard/Subyard/internal/yardnetwork/yardnetworktest"
)

// memoryHost is the canonical host network fake over the planner fixture,
// with every yard running.
type memoryHost = yardnetworktest.Host

func newMemoryHost() *memoryHost {
	s := NetworkFixture()
	for i := range s.Yards {
		s.Yards[i].InstanceFound = true
		s.Yards[i].InstanceInfo.Status = "Running"
	}
	return yardnetworktest.NewHost(s)
}

func memoryService(h Host) Service { return yardnetworktest.Service(h) }

func cloneValue[T any](v T) T { return yardnetworktest.Clone(v) }

type memoryLock = yardnetworktest.Lock

const aclYardLabel = ACLYardLabel
