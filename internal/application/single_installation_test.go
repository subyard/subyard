package application

import (
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/ports"
)

func TestSingleInstallationRefusal(t *testing.T) {
	self := ports.InstallationOwner{UID: "1000", DataHome: "/home/dev/.subyard", ConfigHome: "/home/dev/.config/subyard"}
	other := ports.InstallationOwner{UID: "1001", DataHome: "/home/ann/.subyard", ConfigHome: "/home/ann/.config/subyard"}
	sameUserOtherHome := ports.InstallationOwner{UID: "1000", DataHome: "/srv/subyard", ConfigHome: "/home/dev/.config/subyard"}
	names := func(uid string) string {
		if uid == "1001" {
			return "ann"
		}
		return ""
	}
	for _, test := range []struct {
		name     string
		projects []ports.InstallationProject
		want     []string
	}{
		{name: "empty host"},
		{name: "pre-marker project names no owner", projects: []ports.InstallationProject{{Project: "subyard-old"}}},
		{name: "a UID alone is not this installation", projects: []ports.InstallationProject{
			{Project: "subyard-uid", Owner: ports.InstallationOwner{UID: "1000"}}, {Project: "subyard-ann", Owner: other},
		}, want: []string{"uid 1000; projects subyard-uid.", "as its user run: yard teardown --full."}},
		{name: "own project", projects: []ports.InstallationProject{{Project: "subyard-default", Owner: self}, {Project: "subyard-ann", Owner: other}}},
		{name: "every other installation", projects: []ports.InstallationProject{
			{Project: "subyard-b", Owner: other}, {Project: "subyard-a", Owner: other}, {Project: "subyard-srv", Owner: sameUserOtherHome},
		}, want: []string{
			"user ann (uid 1001), data home /home/ann/.subyard, config home /home/ann/.config/subyard; projects subyard-a, subyard-b.",
			"as its user run: SUBYARD_HOME=/home/ann/.subyard SUBYARD_CONFIG_HOME=/home/ann/.config/subyard yard teardown --full.",
			"then run: incus project delete subyard-a; incus project delete subyard-b",
			"uid 1000, data home /srv/subyard, config home /home/dev/.config/subyard; projects subyard-srv.",
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := SingleInstallationRefusal(self, test.projects, func(path string) string { return path }, names)
			if len(test.want) == 0 {
				if err != nil {
					t.Fatalf("refusal = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("missing refusal")
			}
			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("refusal omits %q:\n%v", want, err)
				}
			}
		})
	}
}
