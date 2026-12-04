package remotecontrol

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/transport"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/shellquote"
	"github.com/Subyard/Subyard/internal/sshtrust"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
)

const fixturePublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA fixture"

func TestCapturedRemotePlanRejectsControllerIdentityReplacementBeforeAuthorization(t *testing.T) {
	runtime := remoteFixture(t)
	prepared, err := runtime.CapturePrepared(context.Background(), domain.RemotePrepared{Action: domain.RemoteAdd, Spec: domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner.example", OwnerYardName: "inner"}, Owner: domain.RemoteInfo{SSHPort: 2222, DevUser: "dev"}, Scanned: []domain.RemoteKey{remoteFixtureKey(t, "subyard-remote-demo")}})
	if err != nil {
		t.Fatal(err)
	}
	writeRemoteFile(t, runtime.PublicKey, fixturePublicKey+" changed-comment\n", 0o600)
	calls := 0
	runtime.processCall = func(context.Context, string, []string, []byte) ([]byte, error) { calls++; return nil, nil }
	if _, err := runtime.Apply(context.Background(), prepared); !errors.Is(err, domain.ErrPlanStale) {
		t.Fatalf("changed controller identity accepted: %v", err)
	}
	if calls != 0 {
		t.Fatal("controller identity drift reached owner authorization")
	}
	if _, err := os.Lstat(runtime.snippetPath("demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("controller identity drift published registration")
	}
}

func TestCapturedRemotePlanAcceptsReadableSSHConfigLikeSSH(t *testing.T) {
	runtime := remoteFixture(t)
	request := domain.RemotePrepared{Action: domain.RemoteAdd, Spec: domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner.example"}, Owner: domain.RemoteInfo{SSHPort: 2222, DevUser: "dev"}, Scanned: []domain.RemoteKey{remoteFixtureKey(t, "subyard-remote-demo")}}
	writeRemoteFile(t, runtime.sshConfigPath(), "Host other\n", 0o644)
	writeRemoteFile(t, runtime.knownHostsPath(), "", 0o644)
	writeRemoteFile(t, strings.TrimSuffix(runtime.PublicKey, ".pub"), "private\n", 0o600)
	if _, err := runtime.CapturePrepared(context.Background(), request); err != nil {
		t.Fatalf("readable ssh configuration refused: %v", err)
	}
	for path, mode := range map[string]os.FileMode{runtime.sshConfigPath(): 0o664, strings.TrimSuffix(runtime.PublicKey, ".pub"): 0o640} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := runtime.CapturePrepared(context.Background(), request); err == nil {
			t.Fatalf("%s with mode %v accepted", path, mode)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCapturedRemotePlanSurvivesCreatingSSHDirectoryThroughHomeAlias(t *testing.T) {
	runtime := remoteFixture(t)
	realHome := runtime.Home + "-real"
	if err := os.Mkdir(realHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realHome, runtime.Home); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	prepared, err := runtime.CapturePrepared(ctx, domain.RemotePrepared{
		Action:  domain.RemoteAdd,
		Spec:    domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner.example"},
		Owner:   domain.RemoteInfo{SSHPort: 2222, DevUser: "dev"},
		Scanned: []domain.RemoteKey{remoteFixtureKey(t, "subyard-remote-demo")},
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.processCall = func(_ context.Context, _ string, arguments []string, _ []byte) ([]byte, error) {
		if strings.Contains(strings.Join(arguments, " "), "yard-demo") {
			testkit.WriteFile(t, runtime.knownHostsPath(), []byte("subyard-remote-demo "+fixturePublicKey+"\n"), 0o600)
		}
		return nil, nil
	}
	if _, err := runtime.Apply(ctx, prepared); err != nil {
		t.Fatalf("creating .ssh invalidated the prepared plan: %v", err)
	}
	assertRemoteFileContains(t, filepath.Join(realHome, ".ssh", "config"), "Include subyard-demo.config")
}

func TestRemoteSSHOptionsPreserveTransportWithoutPreview(t *testing.T) {
	runtime := remoteFixture(t)
	prepared := domain.RemotePrepared{Spec: domain.RemoteSpec{
		LegacyAlias: "demo", OwnerEndpoint: "owner.example",
	}, Owner: domain.RemoteInfo{SSHPort: 2233, DevUser: "dev"}}
	path := filepath.Join(testkit.TempDir(t), "ssh.config")
	testkit.WriteFile(t, path, runtime.renderSnippet(prepared, "/tmp/fixture-key"), 0o600)
	options := func(alias string) string {
		t.Helper()
		output, err := exec.Command("ssh", "-G", "-F", path, alias).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.NewReplacer("[", "", "]", "").Replace(string(output))
	}
	normal := options("yard-demo")
	for _, value := range []string{"hostname 127.0.0.1\n", "port 2233\n", "proxyjump owner.example\n", "hostkeyalias subyard-remote-demo\n"} {
		if !strings.Contains(normal, value) {
			t.Fatalf("shared remote route missing %q", value)
		}
	}
	if strings.Contains(normal, "localforward ") ||
		!strings.Contains(normal, "/subyard-cm-") ||
		!strings.Contains(normal, "controlpersist 60\n") ||
		!strings.Contains(normal, "identitiesonly yes\n") ||
		!strings.Contains(normal, "stricthostkeychecking accept-new\n") ||
		strings.Contains(string(runtime.renderSnippet(prepared, "/tmp/fixture-key")), "yard-demo.code") {
		t.Fatalf("ordinary remote SSH route drifted:\n%s", normal)
	}
}

func TestLookupAndListReadRegistryAndCache(t *testing.T) {
	runtime := remoteFixture(t)
	contextPath := filepath.Join(runtime.ConfigHome, "yards", "demo", "config.env")
	writeRemoteFile(t, contextPath, strings.Join([]string{
		"ACCESS_KIND=remote",
		"OWNER_ENDPOINT=owner.example",
		"OWNER_YARD_NAME=inner",
		"SSH_HOST=dev@data.example",
		"REMOTE_SSH_PORT=2233",
		"",
	}, "\n"), 0o600)
	writeRemoteFile(t, filepath.Join(runtime.ConfigHome, "yards", "local", "config.env"),
		"ACCESS_KIND=local\nSSH_PORT=2244\n", 0o600)
	writeRemoteFile(t, runtime.cachePath("demo"),
		"100\n{\"state\":\"RUNNING\",\"sshPort\":2233}\n", 0o600)

	record, exists, err := runtime.Lookup(context.Background(), "demo")
	if err != nil || !exists || !record.Remote || record.Path != contextPath ||
		record.Spec.OwnerEndpoint != "owner.example" || record.Spec.OwnerYardName != "inner" ||
		record.SSHPort != 2233 || record.SSHHost != "dev@data.example" || !record.LastProbe.Equal(time.Unix(100, 0)) {
		t.Fatalf("unexpected lookup: record=%#v exists=%v err=%v", record, exists, err)
	}
	records, err := runtime.List(context.Background())
	if err != nil || len(records) != 1 || records[0].Spec.LegacyAlias != "demo" || records[0].SSHHost != record.SSHHost {
		t.Fatalf("unexpected remote list: %#v err=%v", records, err)
	}
	defaultRecord, exists, err := runtime.Lookup(context.Background(), "default")
	if err != nil || !exists || defaultRecord.Spec.LegacyAlias != "default" {
		t.Fatalf("default lookup failed: %#v exists=%v err=%v", defaultRecord, exists, err)
	}
}

func TestLookupAndListRejectUnsafeRegisteredDataPlane(t *testing.T) {
	runtime := remoteFixture(t)
	path := filepath.Join(runtime.ConfigHome, "yards", "demo", "config.env")
	writeRemoteFile(t, path, "ACCESS_KIND=remote\nOWNER_ENDPOINT=owner.example\nSSH_HOST=-ProxyCommand=unexpected\n", 0o600)
	if _, _, err := runtime.Lookup(context.Background(), "demo"); err == nil {
		t.Fatal("unsafe registered data-plane target accepted by lookup")
	}
	if _, err := runtime.List(context.Background()); err == nil {
		t.Fatal("unsafe registered data-plane target accepted by list")
	}
}

func TestLookupFallsBackFromSymlinkedHigherPrecedenceEntry(t *testing.T) {
	runtime := remoteFixture(t)
	target := filepath.Join(testkit.TempDir(t), "target.env")
	writeRemoteFile(t, target, "ACCESS_KIND=remote\nOWNER_ENDPOINT=unsafe.example\n", 0o600)
	nested := filepath.Join(runtime.ConfigHome, "yards", "demo", "config.env")
	if err := os.MkdirAll(filepath.Dir(nested), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, nested); err != nil {
		t.Fatal(err)
	}
	git := filepath.Join(runtime.ConfigHome, ".sync", "settings", "yards", "demo", "config.env")
	writeRemoteFile(t, git, "ACCESS_KIND=remote\nOWNER_ENDPOINT=owner.example\n", 0o600)

	record, exists, err := runtime.Lookup(context.Background(), "demo")
	if err != nil || !exists || record.Path != git ||
		record.Spec.OwnerEndpoint != "owner.example" {
		t.Fatalf("unexpected fallback lookup: record=%#v exists=%v err=%v", record, exists, err)
	}
}

func TestScanYardKeysRejectsUnsafeOwnerEndpointBeforeProcessCall(t *testing.T) {
	runtime := remoteFixture(t)
	called := false
	runtime.processCall = func(context.Context, string, []string, []byte) ([]byte, error) {
		called = true
		return nil, nil
	}

	_, err := runtime.ScanYardKeys(context.Background(), domain.RemoteSpec{
		OwnerEndpoint: "-oProxyCommand=unsafe",
	}, 2222)
	if err == nil {
		t.Fatal("unsafe owner endpoint was accepted")
	}
	if called {
		t.Fatal("unsafe owner endpoint reached the SSH process call")
	}
}

func TestApplyAddWritesIsolatedContextAndVerifiesPinnedKey(t *testing.T) {
	runtime := remoteFixture(t)
	target := linkSSHConfig(t, runtime, "Host local\n")
	writeRemoteFile(t, runtime.knownHostsPath(), "local.example "+fixturePublicKey+"\n", 0o600)
	key := remoteFixtureKey(t, "subyard-remote-demo")
	var calls [][]string
	runtime.processCall = func(_ context.Context, _ string, arguments []string, stdin []byte) ([]byte, error) {
		calls = append(calls, append([]string(nil), arguments...))
		joined := strings.Join(arguments, " ")
		switch {
		case strings.Contains(joined, "_authorize"):
			if string(stdin) != strings.TrimSuffix(fixturePublicKey, " fixture")+"\n" {
				t.Fatalf("unexpected authorization key: %q", stdin)
			}
		case strings.Contains(joined, "yard-demo") && strings.HasSuffix(joined, " -- true"):
			payload, err := os.ReadFile(runtime.knownHostsPath())
			if err != nil {
				t.Fatal(err)
			}
			payload = append(payload, []byte("subyard-remote-demo "+fixturePublicKey+"\n")...)
			testkit.WriteFile(t, runtime.knownHostsPath(), payload, 0o600)
		}
		return nil, nil
	}
	projects := 2
	prepared := domain.RemotePrepared{
		Action: domain.RemoteAdd,
		Spec: domain.RemoteSpec{
			LegacyAlias: "demo", OwnerEndpoint: "owner.example", OwnerYardName: "inner",
		},
		Owner: domain.RemoteInfo{
			State: "RUNNING", SSHPort: 2233, DevUser: "dev", Projects: &projects,
		},
		Scanned: []domain.RemoteKey{key},
	}
	prepared, err := runtime.CapturePrepared(context.Background(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.Apply(context.Background(), prepared)
	if err != nil || !strings.Contains(result.Message, "yard -Y demo sync") {
		t.Fatalf("remote add failed: result=%#v err=%v", result, err)
	}
	if len(calls) != 2 {
		t.Fatalf("unexpected remote process calls: %#v", calls)
	}
	ownerCall := strings.Join(calls[0], " ")
	if !strings.Contains(ownerCall, "bash -lc") ||
		!strings.Contains(ownerCall, "yard") || !strings.Contains(ownerCall, "-Y") ||
		!strings.Contains(ownerCall, "inner") || !strings.Contains(ownerCall, "_authorize") {
		t.Fatalf("owner call did not use the login-shell contract: %#v", calls)
	}
	assertRemoteFileContains(t, filepath.Join(runtime.ConfigHome, "yards", "demo", "config.env"),
		"OWNER_ENDPOINT=owner.example")
	assertRemoteFileContains(t, filepath.Join(runtime.ConfigHome, "yards", "demo", "config.env"),
		"OWNER_YARD_NAME=inner")
	assertRemoteFileContains(t, runtime.snippetPath("demo"), "HostKeyAlias subyard-remote-demo")
	assertSSHConfigLink(t, runtime, target)
	assertRemoteFileContains(t, target, "Include subyard-demo.config")
	assertRemoteFileContains(t, runtime.knownHostsPath(), "local.example ")
	assertRemoteFileContains(t, runtime.knownHostsPath(), "subyard-remote-demo ")
	if _, _, err := runtime.readCache("demo"); err != nil {
		t.Fatalf("remote cache was not committed: %v", err)
	}
}

func TestApplyAddRollsBackEveryLocalFileOnProbeFailure(t *testing.T) {
	for _, admitted := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "admitted"}[admitted], func(t *testing.T) { testApplyAddRollback(t, admitted) })
	}
}
func testApplyAddRollback(t *testing.T, admitted bool) {
	runtime := remoteFixture(t)
	if admitted {
		runtime.AdmitMutation = func(context.Context) (func(), error) { return func() {}, nil }
	}

	spec := domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner.example"}
	envPath := filepath.Join(runtime.ConfigHome, "yards", "demo", "config.env")
	existing := domain.RemoteRecord{Spec: spec, Remote: true, Path: envPath, SSHPort: 2222}
	paths := []string{
		envPath,
		runtime.snippetPath("demo"),
		runtime.sshConfigPath(),
		runtime.knownHostsPath(),
		runtime.cachePath("demo"),
	}
	original := make(map[string][]byte, len(paths))
	var configTarget string
	for index, path := range paths {
		payload := []byte("original-" + string(rune('a'+index)) + "\n")
		if path == envPath {
			payload = renderContext(domain.RemotePrepared{
				Spec: spec, Owner: domain.RemoteInfo{SSHPort: 2222, DevUser: "dev"},
			}, nil)
		}
		if path == runtime.sshConfigPath() {
			configTarget = linkSSHConfig(t, runtime, string(payload))
		} else {
			writeRemoteFile(t, path, string(payload), 0o600)
		}
		original[path] = append([]byte(nil), payload...)
	}
	runtime.processCall = func(_ context.Context, _ string, arguments []string, _ []byte) ([]byte, error) {
		if strings.Contains(strings.Join(arguments, " "), "yard-demo") {
			return nil, errors.New("Permission denied")
		}
		return nil, nil
	}
	projects := 1
	prepared := domain.RemotePrepared{
		Action: domain.RemoteAdd, Spec: spec, Existing: &existing,
		Owner:   domain.RemoteInfo{State: "RUNNING", SSHPort: 2222, DevUser: "dev", Projects: &projects},
		Scanned: []domain.RemoteKey{remoteFixtureKey(t, "subyard-remote-demo")},
	}
	if admitted {
		var err error
		prepared, err = runtime.CapturePrepared(context.Background(), prepared)
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := runtime.Apply(context.Background(), prepared)
	if err == nil || !strings.Contains(err.Error(), "rejected the controller key") {
		t.Fatalf("probe failure was not classified: %v", err)
	}
	assertSSHConfigLink(t, runtime, configTarget)
	for _, path := range paths {
		payload, readErr := os.ReadFile(path)
		if readErr != nil || string(payload) != string(original[path]) {
			t.Fatalf("transaction did not restore %s: payload=%q err=%v", path, payload, readErr)
		}
	}
}

func TestApplySerializesMutationsForTheSameOperatorHome(t *testing.T) {
	first := remoteFixture(t)
	second := first
	firstEntered := make(chan struct{}, 1)
	secondEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	first.processCall = func(context.Context, string, []string, []byte) ([]byte, error) {
		firstEntered <- struct{}{}
		<-releaseFirst
		return nil, errors.New("first authorization stopped")
	}
	second.processCall = func(context.Context, string, []string, []byte) ([]byte, error) {
		secondEntered <- struct{}{}
		return nil, errors.New("second authorization stopped")
	}
	prepared := func(alias string) domain.RemotePrepared {
		return domain.RemotePrepared{
			Action: domain.RemoteAdd,
			Spec:   domain.RemoteSpec{LegacyAlias: alias, OwnerEndpoint: "owner.example"},
		}
	}
	firstDone := make(chan error, 1)
	secondDone := make(chan error, 1)
	go func() {
		_, err := first.Apply(context.Background(), prepared("first"))
		firstDone <- err
	}()
	select {
	case <-firstEntered:
	case <-time.After(time.Second):
		t.Fatal("first mutation did not reach owner authorization")
	}
	go func() {
		_, err := second.Apply(context.Background(), prepared("second"))
		secondDone <- err
	}()
	early := false
	select {
	case <-secondEntered:
		early = true
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseFirst)
	for index, done := range []<-chan error{firstDone, secondDone} {
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "authorization stopped") {
				t.Fatalf("mutation %d returned %v", index, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("mutation %d did not finish", index)
		}
	}
	if early {
		t.Fatal("second mutation entered owner authorization before the first mutation finished")
	}
}

func TestRemoteMutationLockStopsWaitingWhenContextEnds(t *testing.T) {
	runtime := remoteFixture(t)
	unlock, err := runtime.lockMutation(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		secondUnlock, err := runtime.lockMutation(ctx)
		if err == nil {
			secondUnlock()
		}
		done <- err
	}()
	var waitErr error
	returnedBeforeUnlock := false
	select {
	case waitErr = <-done:
		returnedBeforeUnlock = true
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	if !returnedBeforeUnlock {
		select {
		case waitErr = <-done:
		case <-time.After(time.Second):
			t.Fatal("lock waiter did not finish after release")
		}
	}
	if !returnedBeforeUnlock || !errors.Is(waitErr, context.DeadlineExceeded) {
		t.Fatalf("lock wait ignored context: returned=%v err=%v", returnedBeforeUnlock, waitErr)
	}
}

func TestApplyRejectsCanceledMutationBeforeChangingFiles(t *testing.T) {
	runtime := remoteFixture(t)
	spec := domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner.example"}
	envPath := filepath.Join(runtime.ConfigHome, "yards", "demo", "config.env")
	payload := renderContext(domain.RemotePrepared{
		Spec: spec, Owner: domain.RemoteInfo{SSHPort: 2222, DevUser: "dev"},
	}, nil)
	writeRemoteFile(t, envPath, string(payload), 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := runtime.Apply(ctx, domain.RemotePrepared{
		Action: domain.RemoteRemove,
		Spec:   spec,
		Existing: &domain.RemoteRecord{
			Spec: spec, Remote: true, Path: envPath, SSHPort: 2222,
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled mutation returned %v", err)
	}
	current, readErr := os.ReadFile(envPath)
	if readErr != nil || string(current) != string(payload) {
		t.Fatalf("canceled mutation changed the remote context: payload=%q err=%v", current, readErr)
	}
}

func TestApplyRemoveDeletesOnlyTheSelectedRemote(t *testing.T) {
	runtime := remoteFixture(t)
	spec := domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner.example"}
	envPath := filepath.Join(runtime.ConfigHome, "yards", "demo", "config.env")
	existing := domain.RemoteRecord{Spec: spec, Remote: true, Path: envPath, SSHPort: 2222}
	writeRemoteFile(t, envPath, string(renderContext(domain.RemotePrepared{
		Spec: spec, Owner: domain.RemoteInfo{SSHPort: 2222, DevUser: "dev"},
	}, nil)), 0o600)
	writeRemoteFile(t, runtime.snippetPath("demo"), "demo\n", 0o600)
	target := linkSSHConfig(t, runtime, "Include subyard-demo.config\nInclude subyard-other.config\n")
	writeRemoteFile(t, runtime.knownHostsPath(),
		"subyard-remote-demo "+fixturePublicKey+"\nsubyard-remote-other "+fixturePublicKey+"\n", 0o600)
	writeRemoteFile(t, runtime.cachePath("demo"), "cache\n", 0o600)

	prepared, err := runtime.CapturePrepared(context.Background(), domain.RemotePrepared{
		Action: domain.RemoteRemove, Spec: spec, Existing: &existing,
	})
	if err != nil {
		t.Fatal(err)
	}
	var closed []string
	runtime.processCall = func(_ context.Context, _ string, arguments []string, _ []byte) ([]byte, error) {
		if _, err := os.Lstat(runtime.snippetPath("demo")); err != nil {
			t.Fatalf("control master closed after its alias was removed: %v", err)
		}
		closed = arguments
		return nil, errors.New("Control socket connect: No such file or directory")
	}
	if _, err := runtime.Apply(context.Background(), prepared); err != nil {
		t.Fatalf("remove without a control master failed: %v", err)
	}
	if strings.Join(closed, " ") != "-O exit -o BatchMode=yes yard-demo" {
		t.Fatalf("alias control master not closed: %q", closed)
	}
	for _, path := range []string{envPath, runtime.snippetPath("demo"), runtime.cachePath("demo")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("selected remote file survived: %s err=%v", path, err)
		}
	}
	assertSSHConfigLink(t, runtime, target)
	assertRemoteFileContains(t, target, "Include subyard-other.config")
	assertRemoteFileNotContains(t, target, "Include subyard-demo.config")
	assertRemoteFileContains(t, runtime.knownHostsPath(), "subyard-remote-other ")
	assertRemoteFileNotContains(t, runtime.knownHostsPath(), "subyard-remote-demo ")
}

func linkSSHConfig(t *testing.T, runtime Runtime, content string) string {
	t.Helper()
	target := filepath.Join(runtime.Home, "dotfiles", "ssh-config")
	writeRemoteFile(t, target, content, 0o600)
	if err := os.MkdirAll(filepath.Dir(runtime.sshConfigPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	link, err := filepath.Rel(filepath.Dir(runtime.sshConfigPath()), target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(link, runtime.sshConfigPath()); err != nil {
		t.Fatal(err)
	}
	return target
}

func assertSSHConfigLink(t *testing.T, runtime Runtime, target string) {
	t.Helper()
	link, err := os.Readlink(runtime.sshConfigPath())
	if err != nil || filepath.Join(filepath.Dir(runtime.sshConfigPath()), link) != target {
		t.Fatalf("configuration symlink = %q, %v, want target %q", link, err, target)
	}
}

func TestTransactionalRestoresExistingFilesAndRemovesNewFiles(t *testing.T) {
	root := testkit.TempDir(t)
	existing := filepath.Join(root, "existing")
	created := filepath.Join(root, "created")
	writeRemoteFile(t, existing, "before", 0o640)
	sentinel := errors.New("apply failed")
	err := transactional([]string{existing, created}, func() error {
		writeRemoteFile(t, existing, "after", 0o600)
		writeRemoteFile(t, created, "new", 0o600)
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("transaction lost the primary error: %v", err)
	}
	payload, err := os.ReadFile(existing)
	if err != nil || string(payload) != "before" {
		t.Fatalf("existing file was not restored: %q err=%v", payload, err)
	}
	info, err := os.Stat(existing)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("existing mode was not restored: info=%v err=%v", info, err)
	}
	if _, err := os.Lstat(created); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new file survived rollback: %v", err)
	}
	if err := os.Mkdir(filepath.Join(root, "directory"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := transactional([]string{filepath.Join(root, "directory")}, func() error { return nil }); err == nil {
		t.Fatal("transaction accepted a non-regular target")
	}
}

func TestRenderAndKeyHelpersPreserveUserState(t *testing.T) {
	prepared := domain.RemotePrepared{
		Spec:  domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner", OwnerYardName: "inner"},
		Owner: domain.RemoteInfo{SSHPort: 2233, DevUser: "dev"},
	}
	current := []byte("ACCESS_KIND=remote\nREMOTE_DEST=old\nFORWARD_SSH_AGENT=1\nCUSTOM=value\n")
	rendered := string(renderContext(prepared, current))
	for _, expected := range []string{
		"OWNER_ENDPOINT=owner", "OWNER_YARD_NAME=inner", "REMOTE_SSH_PORT=2233",
		"FORWARD_SSH_AGENT=0", "FORWARD_SSH_AGENT=1", "CUSTOM=value",
	} {
		if !strings.Contains(rendered, expected) {
			t.Fatalf("rendered context omitted %q:\n%s", expected, rendered)
		}
	}
	if strings.Count(rendered, "CUSTOM=value") != 1 || strings.Contains(rendered, "OWNER_ENDPOINT=old") {
		t.Fatalf("rendered context did not separate managed state from overrides:\n%s", rendered)
	}

	payload := []byte(strings.Join([]string{
		"host-a,subyard-remote-demo " + fixturePublicKey,
		"subyard-remote-demo " + fixturePublicKey,
		"subyard-remote-other " + fixturePublicKey,
		"malformed",
		"",
	}, "\n"))
	keys, err := parseKeys(payload, "subyard-remote-demo")
	if err != nil || len(keys) != 1 || keys[0].Fingerprint == "" {
		t.Fatalf("known-host parsing drifted: %#v err=%v", keys, err)
	}
	remaining := string(removeKnownHost(payload, "subyard-remote-demo"))
	if strings.Contains(remaining, "host-a,subyard-remote-demo") ||
		!strings.Contains(remaining, "subyard-remote-other ") {
		t.Fatalf("known-host removal crossed an alias boundary:\n%s", remaining)
	}
}

func TestCachePreservesLastNumericProjectCount(t *testing.T) {
	runtime := remoteFixture(t)
	projects := 7
	if err := runtime.writeCache(runtime.cachePath("demo"),
		domain.RemoteInfo{State: "RUNNING", Projects: &projects}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.writeCache(runtime.cachePath("demo"),
		domain.RemoteInfo{State: "RUNNING"}); err != nil {
		t.Fatal(err)
	}
	info, _, err := runtime.readCache("demo")
	if err != nil || info.Projects == nil || *info.Projects != projects {
		t.Fatalf("cached project count was lost: %#v err=%v", info, err)
	}
}

func TestProbeDiagnosticsAndShellQuoting(t *testing.T) {
	for message, expected := range map[string]string{
		"Permission denied":                           "rejected the controller key",
		"REMOTE HOST IDENTIFICATION HAS CHANGED":      "host key changed",
		"stdio forwarding failed: Connection refused": "loopback proxy",
		"unexpected": "data-plane probe failed",
	} {
		if got := classifyProbe(errors.New(message)).Error(); !strings.Contains(got, expected) {
			t.Fatalf("classifyProbe(%q) = %q, want %q", message, got, expected)
		}
	}
	command := shellquote.Command([]string{"yard", "-Y", "owner's-yard", "_info"})
	if command != "'yard' '-Y' 'owner'\\''s-yard' '_info'" {
		t.Fatalf("unsafe shell command: %q", command)
	}
}

func remoteFixture(t *testing.T) Runtime {
	t.Helper()
	root := testkit.TempDir(t)
	public := filepath.Join(root, "controller.pub")
	writeRemoteFile(t, public, fixturePublicKey+"\n", 0o600)
	return Runtime{
		Home:       filepath.Join(root, "home"),
		ConfigHome: filepath.Join(root, "config-home"),
		DataHome:   filepath.Join(root, "data"),
		PublicKey:  public,
		Timeout:    time.Second,
	}
}

func remoteFixtureKey(t *testing.T, host string) domain.RemoteKey {
	t.Helper()
	keys, err := parseKeys([]byte(host+" "+fixturePublicKey+"\n"), host)
	if err != nil || len(keys) != 1 {
		t.Fatalf("create fixture key: %#v err=%v", keys, err)
	}
	return keys[0]
}

func writeRemoteFile(t *testing.T, path, payload string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.WriteFile(t, path, []byte(payload), mode)
}

func assertRemoteFileContains(t *testing.T, path, expected string) {
	t.Helper()
	payload, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(payload), expected) {
		t.Fatalf("%s does not contain %q: %q err=%v", path, expected, payload, err)
	}
}

func assertRemoteFileNotContains(t *testing.T, path, expected string) {
	t.Helper()
	payload, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(payload), expected) {
		t.Fatalf("%s unexpectedly contains %q: %q err=%v", path, expected, payload, err)
	}
}

func slowOwnerSSHFixture(t *testing.T) string {
	t.Helper()
	program := filepath.Join(testkit.TempDir(t), "ssh")
	writeRemoteFile(t, program, `#!/bin/sh
case " $* " in *' ConnectTimeout=10 '*'_authorize'*) ;; *) exit 99 ;; esac
IFS= read -r key || exit 98
[ "$key" = "$FIXTURE_CONTROLLER_KEY" ] || exit 97
[ -z "$(cat)" ] || exit 96
sleep 11
printf 'authorized\n'
`, 0o700)
	return program
}

func TestOwnerAuthorizationAllowsReadyAdmissionBeyondConnectTimeout(t *testing.T) {
	runtime := remoteFixture(t)
	runtime.Timeout = 0
	runtime.SSH = slowOwnerSSHFixture(t)
	key := strings.TrimSuffix(fixturePublicKey, " fixture")
	runtime.Environment = []string{"PATH=/usr/bin:/bin", "FIXTURE_CONTROLLER_KEY=" + key}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	output, err := runtime.ownerCall(ctx, domain.RemoteSpec{OwnerEndpoint: "owner.example", OwnerYardName: "inner"}, []byte(key+"\n"), "_authorize")
	if err != nil || string(output) != "authorized\n" {
		t.Fatalf("ready owner admission was limited by connection timeout: output=%q err=%v", output, err)
	}
}

func TestOwnerAuthorizationCancellationPreservesLocalRegistration(t *testing.T) {
	for _, kind := range []string{"parent deadline", "explicit timeout"} {
		t.Run(kind, func(t *testing.T) {
			runtime := remoteFixture(t)
			runtime.Timeout = 0
			runtime.SSH = slowOwnerSSHFixture(t)
			// Explicit overrides also control ConnectTimeout, rounded up to a second.
			if kind == "explicit timeout" {
				runtime.Timeout = 200 * time.Millisecond
				program, err := os.ReadFile(runtime.SSH)
				if err != nil {
					t.Fatal(err)
				}
				writeRemoteFile(t, runtime.SSH, strings.Replace(string(program), "ConnectTimeout=10", "ConnectTimeout=1", 1), 0o700)
			}
			key := strings.TrimSuffix(fixturePublicKey, " fixture")
			runtime.Environment = []string{"PATH=/usr/bin:/bin", "FIXTURE_CONTROLLER_KEY=" + key}
			spec := domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner.example"}
			paths := []string{filepath.Join(runtime.ConfigHome, "yards", "demo", "config.env"), runtime.snippetPath("demo"), runtime.sshConfigPath(), runtime.knownHostsPath(), runtime.cachePath("demo")}
			ctx := context.Background()
			cancel := func() {}
			if kind == "parent deadline" {
				ctx, cancel = context.WithTimeout(ctx, 200*time.Millisecond)
			}
			defer cancel()
			started := time.Now()
			_, err := runtime.Apply(ctx, domain.RemotePrepared{Action: domain.RemoteAdd, Spec: spec, Owner: domain.RemoteInfo{SSHPort: 2222, DevUser: "dev"}, Scanned: []domain.RemoteKey{remoteFixtureKey(t, "subyard-remote-demo")}})
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 3*time.Second {
				t.Fatalf("owner cancellation did not stop promptly: %v", err)
			}
			for _, path := range paths {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("canceled authorization published local registration, trust or cache")
				}
			}
		})
	}
}

func TestOwnerExecutionBudgetKeepsConnectionAndProbeBudgets(t *testing.T) {
	for _, kind := range []string{"owner default", "owner override", "owner parent", "scan", "probe"} {
		t.Run(kind, func(t *testing.T) {
			runtime := remoteFixture(t)
			runtime.Timeout = 0
			want := 10 * time.Second
			connect := "ConnectTimeout=10"
			if kind == "owner default" {
				want = 10 * time.Minute
			}
			if kind == "owner override" {
				runtime.Timeout = 750 * time.Millisecond
				want = runtime.Timeout
				connect = "ConnectTimeout=1"
			}
			ctx := context.Background()
			cancel := func() {}
			if kind == "owner parent" {
				want = 75 * time.Millisecond
				ctx, cancel = context.WithTimeout(ctx, want)
			}
			defer cancel()
			trustCalls := 0
			ctx = transport.WithSSHTrust(ctx, func(ctx context.Context, _, _ string) ([]string, error) {
				trustCalls++
				if kind != "owner parent" {
					if _, ok := ctx.Deadline(); ok {
						t.Fatal("execution deadline started before SSH trust preparation")
					}
				}
				return nil, nil
			})
			calls := 0
			runtime.processCall = func(callCtx context.Context, _ string, args []string, _ []byte) ([]byte, error) {
				calls++
				deadline, ok := callCtx.Deadline()
				if !ok {
					t.Fatal("process seam lost execution deadline")
				}
				remaining := time.Until(deadline)
				if remaining <= 0 || remaining > want || want-remaining > time.Second {
					t.Fatalf("execution budget=%s, want at most%s", remaining, want)
				}
				if !strings.Contains(strings.Join(args, " "), connect) {
					t.Fatalf("connection budget changed: %v", args)
				}
				return []byte("[127.0.0.1]:2222 " + fixturePublicKey + "\n"), nil
			}
			var err error
			switch kind {
			case "scan":
				_, err = runtime.ScanYardKeys(ctx, domain.RemoteSpec{OwnerEndpoint: "owner.example"}, 2222)
			case "probe":
				err = runtime.probeData(ctx, "demo")
			default:
				_, err = runtime.ownerCall(ctx, domain.RemoteSpec{OwnerEndpoint: "owner.example"}, []byte("fixture\n"), "_authorize")
			}
			if err != nil || calls != 1 {
				t.Fatalf("budget call failed: calls=%d err=%v", calls, err)
			}
			expectedTrust := 1
			if kind == "probe" {
				expectedTrust = 0
			}
			if trustCalls != expectedTrust {
				t.Fatalf("trust preparation calls=%d", trustCalls)
			}
		})
	}
}

func TestAdmittedAddRevalidatesGapAndKeepsStrictTrust(t *testing.T) {
	for _, scenario := range []string{"ready", "generated-identity", "trust-publication-drift", "mapping-drift", "config-retarget", "identity-drift", "other-identity-drift", "known-host-drift", "cache-drift", "authorization-refused", "cancelled", "second-admission-refused", "detached-binding"} {
		t.Run(scenario, func(t *testing.T) {
			runtime := remoteFixture(t)
			var replacementConfig string
			if scenario == "config-retarget" {
				target := linkSSHConfig(t, runtime, "Host local\n")
				replacementConfig = target + ".alternate"
				writeRemoteFile(t, replacementConfig, "Host local\n", 0o600)
			}
			if scenario == "generated-identity" {
				runtime.PublicKey = ""
			}
			prepared, err := runtime.CapturePrepared(context.Background(), domain.RemotePrepared{Action: domain.RemoteAdd, Spec: domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner.example", OwnerYardName: "inner"}, Owner: domain.RemoteInfo{SSHPort: 2222, DevUser: "dev"}, Scanned: []domain.RemoteKey{remoteFixtureKey(t, "subyard-remote-demo")}})
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "detached-binding" {
				prepared.Binding = ""
			}
			admissions, gateCalls, authorizations, probes := 0, 0, 0, 0
			held := false
			refused := errors.New("original owner retired")
			runtime.AdmitMutation = func(ctx context.Context) (func(), error) {
				admissions++
				if admissions == 2 && scenario == "second-admission-refused" {
					return nil, refused
				}
				_, unlock, err := uninstall.OwnerLock(ctx, runtime.DataHome, nil)
				if err != nil {
					return nil, err
				}
				held = true
				return func() { held = false; unlock() }, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			ctx = transport.WithSSHTrust(ctx, func(ctx context.Context, _, _ string) ([]string, error) {
				gateCalls++
				if !held {
					t.Fatal("trust publication escaped original owner admission")
				}
				// A real nested acquisition would deadlock if the explicit lock came first.
				unlock, err := sshtrust.LockKnownHosts(ctx, runtime.knownHostsPath())
				if err != nil {
					return nil, err
				}
				unlock()
				if scenario == "trust-publication-drift" {
					writeRemoteFile(t, runtime.sshConfigPath(), "Host drift\n", 0600)
				}
				return []string{"-o", "StrictHostKeyChecking=yes"}, nil
			})
			runtime.processCall = func(ctx context.Context, _ string, args []string, input []byte) ([]byte, error) {
				if strings.Contains(strings.Join(args, " "), "_authorize") {
					authorizations++
					if held {
						t.Fatal("authorization retained owner barrier")
					}
					lockCtx, done := context.WithTimeout(ctx, 100*time.Millisecond)
					defer done()
					_, release, err := uninstall.OwnerLock(lockCtx, runtime.DataHome, nil)
					if err != nil {
						t.Fatal("native owner barrier retained across authorization", err)
					}
					release()
					release, err = runtime.lockMutation(lockCtx)
					if err != nil {
						t.Fatal("remote lock retained across authorization", err)
					}
					release()
					release, err = sshtrust.LockKnownHosts(lockCtx, runtime.knownHostsPath())
					if err != nil {
						t.Fatal("known-host lock retained across authorization", err)
					}
					release()
					if !strings.Contains(strings.Join(args, " "), "StrictHostKeyChecking=yes") {
						t.Fatal("strict owner trust lost")
					}
					switch scenario {
					case "mapping-drift":
						writeRemoteFile(t, filepath.Join(runtime.ConfigHome, "yards", "demo", "config.env"), "ACCESS_KIND=remote\nOWNER_ENDPOINT=changed.example\n", 0600)
					case "config-retarget":
						if err := os.Remove(runtime.sshConfigPath()); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(replacementConfig, runtime.sshConfigPath()); err != nil {
							t.Fatal(err)
						}
					case "identity-drift":
						writeRemoteFile(t, runtime.PublicKey, fixturePublicKey+" changed\n", 0600)
					case "other-identity-drift":
						writeRemoteFile(t, filepath.Join(runtime.Home, ".ssh", "id_rsa.pub"), fixturePublicKey+"\n", 0600)
					case "known-host-drift":
						writeRemoteFile(t, runtime.knownHostsPath(), "changed\n", 0600)
					case "cache-drift":
						writeRemoteFile(t, runtime.cachePath("demo"), "changed\n", 0600)
					case "authorization-refused":
						return nil, refused
					case "cancelled":
						cancel()
					}
					return nil, nil
				}
				probes++
				if !held {
					t.Fatal("registration/probe escaped original owner admission")
				}
				writeRemoteFile(t, runtime.knownHostsPath(), "subyard-remote-demo "+fixturePublicKey+"\n", 0600)
				return nil, nil
			}
			result, err := runtime.Apply(ctx, prepared)
			success := scenario == "ready" || scenario == "generated-identity"
			if success {
				if err != nil || !strings.Contains(result.Message, "ready") {
					t.Fatal("valid admitted add failed", err)
				}
				if admissions != 2 || gateCalls != 1 || authorizations != 1 || probes != 1 {
					t.Fatalf("wrong phases %d/%d/%d/%d", admissions, gateCalls, authorizations, probes)
				}
			} else {
				if err == nil {
					t.Fatal("changed authority unexpectedly committed")
				}
				if probes != 0 {
					t.Fatal("refused add entered local registration probe")
				}
				if _, err := os.Stat(runtime.snippetPath("demo")); !os.IsNotExist(err) {
					t.Fatal("refused add published snippet", err)
				}
				if authorizations > 1 || gateCalls > 1 {
					t.Fatal("refused add repeated trust or authorization")
				}
			}
		})
	}
}

func TestAdmittedOwnerExecutionBudgetKeepsConnectionAndProbeBudgets(t *testing.T) {
	for _, kind := range []string{"default", "override", "parent"} {
		t.Run(kind, func(t *testing.T) {
			runtime := remoteFixture(t)
			runtime.Timeout = 0
			ownerWant, probeWant := 10*time.Minute, 10*time.Second
			connect := "ConnectTimeout=10"
			slack := time.Second
			ctx := context.Background()
			cancel := func() {}
			if kind == "override" {
				runtime.Timeout = 750 * time.Millisecond
				ownerWant = runtime.Timeout
				probeWant = runtime.Timeout
				connect = "ConnectTimeout=1"
			}
			if kind == "parent" {
				// Shorter than both default budgets; slack absorbs scheduling under -race.
				ownerWant = 5 * time.Second
				probeWant = ownerWant
				slack = 4 * time.Second
				ctx, cancel = context.WithTimeout(ctx, ownerWant)
			}
			defer cancel()
			runtime.AdmitMutation = func(context.Context) (func(), error) { return func() {}, nil }
			trustCalls := 0
			ctx = transport.WithSSHTrust(ctx, func(ctx context.Context, _, _ string) ([]string, error) {
				trustCalls++
				if kind != "parent" {
					if _, ok := ctx.Deadline(); ok {
						t.Fatal("execution deadline preceded trust preparation")
					}
				}
				return nil, nil
			})
			calls := 0
			runtime.processCall = func(callCtx context.Context, _ string, args []string, _ []byte) ([]byte, error) {
				calls++
				deadline, ok := callCtx.Deadline()
				if !ok {
					t.Fatal("prepared dispatch lost its execution deadline")
				}
				want := probeWant
				if strings.Contains(strings.Join(args, " "), "_authorize") {
					want = ownerWant
				} else {
					writeRemoteFile(t, runtime.knownHostsPath(), "subyard-remote-demo "+fixturePublicKey+"\n", 0600)
				}
				remaining := time.Until(deadline)
				if remaining <= 0 || remaining > want || want-remaining > slack {
					t.Fatalf("prepared execution budget=%s want at most%s", remaining, want)
				}
				if !strings.Contains(strings.Join(args, " "), connect) {
					t.Fatal("prepared dispatch changed connection budget")
				}
				return nil, nil
			}
			prepared, err := runtime.CapturePrepared(ctx, domain.RemotePrepared{Action: domain.RemoteAdd, Spec: domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner.example"}, Owner: domain.RemoteInfo{SSHPort: 2222, DevUser: "dev"}, Scanned: []domain.RemoteKey{remoteFixtureKey(t, "subyard-remote-demo")}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := runtime.Apply(ctx, prepared); err != nil {
				t.Fatal(err)
			}
			if calls != 2 || trustCalls != 1 {
				t.Fatalf("unexpected prepared dispatch/probe/trust count %d/%d", calls, trustCalls)
			}
		})
	}
}

func TestApplyAddCreatesParentOfLinkedSSHConfigTarget(t *testing.T) {
	runtime := remoteFixture(t)
	target := filepath.Join(runtime.Home, "new-dotfiles", "config")
	if err := os.MkdirAll(filepath.Dir(runtime.sshConfigPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, runtime.sshConfigPath()); err != nil {
		t.Fatal(err)
	}
	writeRemoteFile(t, runtime.knownHostsPath(), "local.example "+fixturePublicKey+"\n", 0o600)
	runtime.processCall = func(_ context.Context, _ string, arguments []string, _ []byte) ([]byte, error) {
		joined := strings.Join(arguments, " ")
		if strings.Contains(joined, "yard-demo") && strings.HasSuffix(joined, " -- true") {
			payload, err := os.ReadFile(runtime.knownHostsPath())
			if err != nil {
				t.Fatal(err)
			}
			payload = append(payload, []byte("subyard-remote-demo "+fixturePublicKey+"\n")...)
			testkit.WriteFile(t, runtime.knownHostsPath(), payload, 0o600)
		}
		return nil, nil
	}
	projects := 1
	prepared, err := runtime.CapturePrepared(context.Background(), domain.RemotePrepared{
		Action:  domain.RemoteAdd,
		Spec:    domain.RemoteSpec{LegacyAlias: "demo", OwnerEndpoint: "owner.example", OwnerYardName: "inner"},
		Owner:   domain.RemoteInfo{State: "RUNNING", SSHPort: 2233, DevUser: "dev", Projects: &projects},
		Scanned: []domain.RemoteKey{remoteFixtureKey(t, "subyard-remote-demo")},
	})
	if err != nil {
		t.Fatalf("capture with an absent link target directory: %v", err)
	}
	if _, err := runtime.Apply(context.Background(), prepared); err != nil {
		t.Fatalf("apply with an absent link target directory: %v", err)
	}
	if link, err := os.Readlink(runtime.sshConfigPath()); err != nil || link != target {
		t.Fatalf("configuration symlink = %q, %v, want %q", link, err, target)
	}
	assertRemoteFileContains(t, target, "Include subyard-demo.config")
}
