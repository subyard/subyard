package incusclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

// Incus goes on creating an instance after the client that asked for it was interrupted.
func TestWaitInstanceIdle(t *testing.T) {
	const yard = "/1.0/instances/yard?project=subyard"
	for _, test := range []struct {
		name, class, description, resource string
		reads                              int32 // that still show the operation
		waits                              bool
		want                               string
	}{
		{"create finishes", "task", "Creating instance", yard, 2, true, ""},
		{"create goes on", "task", "Creating instance", yard, 1 << 30, true, "Incus is still working on this yard (Creating instance); wait until it finishes, then repeat the command"},
		{"terminal", "websocket", "Executing command", yard, 1 << 30, false, ""},
		{"recorded command", "task", "Executing command", yard, 1 << 30, false, ""},
		{"graceful stop", "task", "Stopping instance", yard, 1 << 30, false, ""},
		{"another instance", "task", "Creating instance", "/1.0/instances/yard-2?project=subyard", 1 << 30, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var reads atomic.Int32
			server, err := testkit.NewIncusServer(testkit.SocketDir(t), func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					if request.URL.Path != "/1.0/operations" {
						next.ServeHTTP(writer, request)
						return
					}
					if project := request.URL.Query().Get("project"); project != "subyard" {
						t.Errorf("operations of project %q", project)
					}
					operations := map[string]any{}
					if reads.Add(1) <= test.reads {
						operations["running"] = []any{map[string]any{"id": "create", "class": test.class, "description": test.description,
							"status": "Running", "status_code": 103, "resources": map[string][]string{"instances": {test.resource}}}}
					}
					_ = json.NewEncoder(writer).Encode(map[string]any{"type": "sync", "status": "Success", "status_code": 200, "metadata": operations})
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = server.Close() })
			var progress strings.Builder
			err = New(server.SocketPath).WaitInstanceIdle(context.Background(), "subyard", "yard", 1200*time.Millisecond, &progress)
			if message := errorText(err); message != test.want {
				t.Fatalf("error = %q, want %q", message, test.want)
			}
			line := ""
			if test.waits {
				line = "  [ .. ] waiting for Incus: Creating instance\n"
			}
			if progress.String() != line {
				t.Fatalf("progress = %q, want %q", progress.String(), line)
			}
		})
	}
	if err := New(testkit.SocketDir(t)+"/absent").WaitInstanceIdle(context.Background(), "subyard", "yard", time.Minute, io.Discard); err != nil {
		t.Fatalf("a host without Incus: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := New(testkit.SocketDir(t)+"/absent").WaitInstanceIdle(ctx, "subyard", "yard", time.Minute, io.Discard); err != context.Canceled {
		t.Fatalf("interrupted wait: %v", err)
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
