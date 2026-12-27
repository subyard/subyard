package testvmsruntime

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestCancelledAcquireNamesItsReason(t *testing.T) {
	for _, tc := range []struct{ name, frame, reason string }{
		{"disconnect", "", "the requester closed its connection"},
		{"frame", "unexpected\n", "invalid acquire control frame"},
		{"release", "keepalive\n", "the lease was released or lost during provisioning"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := LeaseStore{Path: filepath.Join(testkit.TempDir(t), "leases.json"), SlotCount: 1}
			events := EventRecorder{StateDir: testkit.TempDir(t), Source: "default"}
			input, control := io.Pipe()
			defer input.Close()
			defer control.Close()
			output, response := io.Pipe()
			defer output.Close()
			facade := Facade{Store: store, Input: input, Output: response, Events: &events,
				OnAcquire: func(ctx context.Context, grant LeaseGrant, _ string) (LeaseGrant, error) {
					if tc.name == "release" {
						if err := store.BeginDrain(grant); err != nil {
							return grant, err
						}
					}
					<-ctx.Done()
					return grant, ctx.Err()
				},
				OnRelease: syntheticRelease(store),
			}
			key := strings.Fields(fixturePublicKey(t))
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = facade.Run("acquire-v4 subyard-pair client SHA256:key yard Project run tests " + key[0] + " " + key[1] + " slot-001")
				response.Close()
			}()
			decoder := json.NewDecoder(output)
			var reserved, refused facadeResponse
			if err := decoder.Decode(&reserved); err != nil || reserved.Status != "reserved" {
				t.Fatalf("reservation: %#v %v", reserved, err)
			}
			if tc.frame == "" {
				control.Close()
			} else {
				go func() { _, _ = io.WriteString(control, tc.frame) }()
			}
			if err := decoder.Decode(&refused); err != nil || refused.Code != "cancelled" ||
				refused.Message != "acquisition cancelled; cleanup required: "+tc.reason {
				t.Fatalf("refusal: %#v %v", refused, err)
			}
			<-done // the session still drains the slot
			batch, err := events.Export()
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range batch.Events {
				if event.Kind == "lease.acquire_cancelled" && event.Error == tc.reason {
					return
				}
			}
			t.Fatalf("no event names %q: %#v", tc.reason, batch.Events)
		})
	}
}
