package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/releasetransition"
)

// The release boundary publishes one bounded message for a yard whose
// configuration is refused. It names every refusal that fits, with the yard,
// and counts the others.
func TestActivationBoundaryNamesRefusedConfiguration(t *testing.T) {
	const (
		scalar    = " (local scalar settings): "
		shift     = ": SHIFT_MODE" + scalar + "invalid value; must be one of shift, acl"
		uid       = ": DEV_UID" + scalar + "invalid integer value; must be in range 0..2147483647"
		port      = ": SSH_PORT" + scalar + "invalid port value; must be in range 1..65535"
		inspect   = ", local yard configurations inspect: "
		collision = "WEB_PREVIEW_HOST_PORT collides with SSH_PORT; choose another port"
		status    = "run yard -Y named config status"
		full      = "full details: stderr of yard update --check --json"
		mixed     = "SHIFT_MODE=SENTINEL\nSSH_PORT=2300\nWEB_PREVIEW_HOST_PORT=2300\n"
		tooMany   = "SHIFT_MODE=SENTINEL\nDEV_UID=SENTINEL\nSSH_PORT=SENTINEL\nYARD_KIND=SENTINEL\nDEV_SUDO=SENTINEL\nVM_CPU_WEIGHT=SENTINEL\n"
		host      = "config.env"
		named     = "yards/named/config.env"
	)
	for _, test := range []struct {
		name, file, content string
		want                []string // joined by "; "
		retry               string
	}{
		{"several lines", host, "SHIFT_MODE=SENTINEL\nDEV_UID=SENTINEL\nSSH_PORT=SENTINEL\n",
			[]string{"yard default" + inspect + host + ":1" + shift, "yard default" + inspect + host + ":2" + uid, "yard default" + inspect + host + ":3" + port}, ""},
		{"a line beside a collision", host, mixed,
			[]string{"yard default" + inspect + collision, "yard default" + inspect + host + ":1" + shift}, ""},
		{"more than fit", host, tooMany,
			[]string{"yard default" + inspect + host + ":1" + shift, "yard default" + inspect + host + ":2" + uid, "yard default" + inspect + host + ":3" + port, "and 3 more findings", full}, ""},
		{"a line beside a collision of a named yard", named, mixed,
			[]string{"yard named" + inspect + collision, "yard named" + inspect + named + ":1" + shift}, status},
		{"more than fit of a named yard", named, tooMany,
			[]string{"6 release activation refusals, 5 omitted", "complete detail: " + status, "first: yard named" + inspect + named + ":1" + shift}, status},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newSourceScopeFixture(t)
			writeConfigCommandFile(t, filepath.Join(fixture.configHome, test.file), test.content)
			reconciler := fixture.reconciler(false)
			reconciler.allLocal, reconciler.scopeResolved = true, true
			inspection := fixture.execute(releasetransition.ProcessInspect, "", reconciler).Inspection
			retry := test.retry
			if retry == "" {
				retry = "run yard -Y default config status --all-local"
			}
			if len(inspection.Blockers) != 1 || inspection.Outcome == nil {
				t.Fatalf("inspection = %+v", inspection)
			}
			want := strings.Join(test.want, "; ")
			if blocker := inspection.Blockers[0]; blocker.Message != want || blocker.Retry != retry || inspection.Outcome.Message != want {
				t.Errorf("message (%d): %s\nretry: %s\nwant: %s\nretry: %s", len(blocker.Message), blocker.Message, blocker.Retry, want, retry)
			}
			// The full details go to stderr as the text of the error itself.
			_, err := reconciler.Observe(context.Background(), releasetransition.ReleasePair{From: "release-a", Target: "release-b"}, releasetransition.ReleaseLinks{Active: "release-a"})
			if err == nil || !strings.Contains(err.Error(), shift) || strings.Contains(err.Error(), fixture.configHome) || strings.Contains(err.Error(), "SENTINEL") {
				t.Errorf("full details = %v", err)
			}
		})
	}
}
