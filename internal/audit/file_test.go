package audit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/testkit"
)

func TestSSHAgentKeyPathIsRedacted(t *testing.T) {
	for _, args := range [][]string{
		{"ssh-agent", "unlock", "--key", "/private/key", "--ttl", "2h"},
		{"ssh-agent", "unlock", "--key=/private/key", "--ttl", "2h"},
	} {
		got := redactArguments(args)
		if strings.Contains(got, "/private/key") || !strings.Contains(got, "2h") {
			t.Fatalf("unredacted key path: %s", got)
		}
	}
}

func TestWriteInvocationRedactsAndRotates(t *testing.T) {
	home := testkit.TempDir(t)
	invocation := Invocation{
		Home: home, Command: "clone", Arguments: []string{
			"https://user:password@example.test/repo?token=private#credential",
			"--", "secret",
		},
		WorkingDir: "/workspace", Yard: "named", Remote: "owner", Side: "host",
		OperationID: "op-fixture",
		Now:         time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC), PID: 42, Maximum: 1,
	}
	if err := WriteInvocation(t.Context(), invocation); err != nil {
		t.Fatal(err)
	}
	if err := WriteInvocation(t.Context(), invocation); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"yard.log", "yard.log.1"} {
		data, err := os.ReadFile(filepath.Join(home, "logs", name))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if strings.Contains(text, "password") || strings.Contains(text, "private") ||
			strings.Contains(text, "credential") || strings.Contains(text, " secret") ||
			!strings.Contains(text, "***") {
			t.Fatalf("audit redaction failed in %s: %q", name, text)
		}
		if !strings.Contains(text, " op=op-fixture ") {
			t.Fatalf("operation correlation missing in %s: %q", name, text)
		}
	}
}

func TestOperationLogCorrelatesLifecycleWithoutEventData(t *testing.T) {
	home := testkit.TempDir(t)
	sink := OperationLog{Home: home, WorkingDir: "/workspace", Yard: "named"}
	err := sink.WriteAudit(context.Background(), domain.OperationEvent{
		OperationID: "op-lifecycle", Kind: "operation.finished",
		At:   time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC),
		Data: map[string]any{"password": "must-not-be-logged"},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(filepath.Join(home, "logs", "yard.log"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(payload)
	if !strings.Contains(text, "op=op-lifecycle") || !strings.Contains(text, "operation.finished") ||
		strings.Contains(text, "must-not-be-logged") {
		t.Fatalf("unexpected operation audit: %q", text)
	}
}

func TestAuditWritersRepairBroadOwnedDirectories(t *testing.T) {
	home := testkit.TempDir(t)
	logs := filepath.Join(home, "logs")
	updates := filepath.Join(logs, "updates")
	if err := os.MkdirAll(updates, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{logs, updates} {
		if err := os.Chmod(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := WriteInvocation(t.Context(), Invocation{Home: home, Command: "status", Now: time.Now(), PID: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := (UpdateHistory{Home: home}).Begin(UpdateRecord{OperationID: "op-repair", Direction: "activate"}); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{logs, updates} {
		if info, err := os.Stat(directory); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s not repaired: %v %v", directory, info, err)
		}
	}
}

func TestWriteInvocationRefusesSymlinkedAuditLog(t *testing.T) {
	home := testkit.TempDir(t)
	logs := filepath.Join(home, "logs")
	if err := os.Mkdir(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(testkit.TempDir(t), "victim")
	testkit.WriteFile(t, victim, []byte("keep"), 0o600)
	path := filepath.Join(logs, "yard.log")
	if err := os.Symlink(victim, path); err != nil {
		t.Fatal(err)
	}
	err := WriteInvocation(t.Context(), Invocation{Home: home, Command: "status", Now: time.Now(), PID: 1})
	if err == nil || err.Error() != "refusing symbolic link audit log "+path {
		t.Fatalf("symlinked audit log: %v", err)
	}
	if content, _ := os.ReadFile(victim); string(content) != "keep" {
		t.Fatalf("symlink target changed: %q", content)
	}
}

func TestWriteInvocationFollowsSymlinkedLogsDirectory(t *testing.T) {
	home := testkit.TempDir(t)
	target := filepath.Join(testkit.TempDir(t), "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(home, "logs")); err != nil {
		t.Fatal(err)
	}
	if err := WriteInvocation(t.Context(), Invocation{Home: home, Command: "status", Now: time.Now(), PID: 1}); err != nil {
		t.Fatalf("symlinked logs directory: %v", err)
	}
	if info, err := os.Stat(target); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("link target not repaired: %v %v", info, err)
	}
	if content, err := os.ReadFile(filepath.Join(target, "yard.log")); err != nil || !strings.Contains(string(content), "status") {
		t.Fatalf("audit entry not written through the link: %q %v", content, err)
	}
}

func TestRecordOfACancelledCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	home := testkit.TempDir(t)
	if err := WriteInvocation(ctx, Invocation{Home: home, Command: "status", Now: time.Now(), PID: 1}); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(home, "logs", "yard.log")); err != nil || !strings.Contains(string(body), "status") {
		t.Fatalf("a free log lost the record: %q %v", body, err)
	}
	locked := OperationLog{Home: home, BeforeWrite: func(ctx context.Context) (func(), bool, error) {
		<-ctx.Done()
		return nil, false, ctx.Err()
	}}
	written := make(chan error, 1)
	go func() {
		written <- locked.WriteAudit(ctx, domain.OperationEvent{OperationID: "op-1", Kind: "operation.started", At: time.Now()})
	}()
	select {
	case err := <-written:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("record behind another command: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the record of a cancelled command still waits")
	}
}
