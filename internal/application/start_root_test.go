package application

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
)

type vmCPUFixture struct {
	ready bool
	err   error
}

func (fixture vmCPUFixture) VMCPUConverged(context.Context, string, string, bool) (bool, error) {
	return fixture.ready, fixture.err
}

func TestStartRoot(t *testing.T) {
	const cpu, settings = "apply the VM CPU weight", "read NetworkManager's settings"
	unreadable := errors.New("unreadable")
	manager := func(active bool, err error) func(context.Context) (bool, error) {
		return func(context.Context) (bool, error) { return active, err }
	}
	for _, test := range []struct {
		name               string
		configured, weight string
		starts             bool
		scheduler          any
		manager            func(context.Context) (bool, error)
		want               []string
		err                bool
	}{
		{name: "plain start", starts: true, manager: manager(false, nil)},
		{name: "NetworkManager and a weight", starts: true, configured: "200", manager: manager(true, nil), want: []string{settings, cpu}},
		{name: "new weight", starts: true, weight: "200", want: []string{cpu}},
		{name: "running with its weight in force", configured: "200", weight: "200", scheduler: vmCPUFixture{ready: true}},
		{name: "running without its weight in force", configured: "200", scheduler: vmCPUFixture{}, want: []string{cpu}},
		{name: "running with another weight", configured: "200", weight: "300", scheduler: vmCPUFixture{ready: true}, want: []string{cpu}},
		{name: "unreadable weight", configured: "200", scheduler: vmCPUFixture{err: unreadable}, err: true},
		{name: "unreadable NetworkManager", starts: true, manager: manager(false, unreadable), err: true},
	} {
		instance := ports.InstanceInfo{Config: map[string]string{"user.subyard.vm_cpu_weight": test.configured}}
		got, err := StartRoot(context.Background(), test.scheduler, domain.Context{}, instance, test.weight, test.starts, test.manager)
		if (err != nil) != test.err || !test.err && !slices.Equal(got, test.want) {
			t.Errorf("%s: %q %v", test.name, got, err)
		}
	}
}
