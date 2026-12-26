package settings

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/domain"
)

// A plan that is almost full keeps its own steps: the statements use the room
// that is left, count what they leave out and stay valid plan lines.
func TestHostStatementsStayWithinThePlan(t *testing.T) {
	var many []string
	for index := range 40 {
		many = append(many, fmt.Sprintf("setting-%02d-%s", index, strings.Repeat("x", 40)))
	}
	host := &hostEffects{program: "yard"}
	for index := range 300 {
		host.yards = append(host.yards, yardEffect{name: fmt.Sprintf("yard-%d", index), state: "running", refused: "line\n" + strings.Repeat("long ", 200),
			init: boundedNames(many), next: many, added: many, removed: many})
	}
	for _, room := range []int{0, 1, 5, domain.MaxOperationSteps} {
		steps := fitSteps(host.steps(), room, "config.yards.more", "statements")
		if len(steps) != room {
			t.Fatalf("%d steps in room for %d", len(steps), room)
		}
		if err := domain.ValidateOperationSteps(steps); err != nil {
			t.Fatal(err)
		}
		if room != 0 && steps[room-1].Observed != fmt.Sprintf("%d more statements are not listed", 600-room+1) {
			t.Errorf("last line = %q", steps[room-1].Observed)
		}
	}
}
