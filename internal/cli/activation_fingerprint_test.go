package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/ports"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/Subyard/Subyard/internal/uninstall"
)

// checkFingerprint compares a fingerprint with the digest of the exact bytes
// that released versions hash. An installed yard and a recovery started by
// another release compare these values, so do not update the literals to a
// changed encoding.
func checkFingerprint(t *testing.T, name string, got releasetransition.Fingerprint, format string, arguments ...any) {
	t.Helper()
	encoded := fmt.Sprintf(format, arguments...)
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte(encoded))); string(got) != want {
		t.Errorf("%s = %s, want %s, the digest of %s", name, got, want, encoded)
	}
}

func encodedIdentity(value config.PersistentFileIdentity) string {
	return fmt.Sprintf(`{"Device":%d,"Inode":%d,"Mode":%d,"UID":%d,"GID":%d,"Links":%d}`,
		value.Device, value.Inode, value.Mode, value.UID, value.GID, value.Links)
}

func encodedBytes(value []byte) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func encodedSnapshot(t *testing.T, home, path string) string {
	t.Helper()
	snapshot, err := config.ReadPersistentFileSnapshot(home, path)
	if err != nil || !snapshot.Exists {
		t.Fatalf("snapshot %s: %v", path, err)
	}
	return fmt.Sprintf(`{"Exists":true,"Content":%s,"Identity":%s}`, encodedBytes(snapshot.Content), encodedIdentity(snapshot.Identity))
}

var fingerprintPair = releasetransition.ReleasePair{From: "release-a", Target: "release-b"}

func TestActivationStageFingerprintsAreFrozen(t *testing.T) {
	for _, test := range []struct {
		name            string
		applicability   activationApplicability
		actual, desired string
	}{
		{"absent", activationApplicability{state: "absent"},
			`{"id":"host-power","stage":"power","state":"absent","target":"release-b"}`,
			`{"id":"host-power","stage":"power","state":"absent","target":"release-b"}`},
		{"drift", activationApplicability{state: "installed", applies: true},
			`{"id":"host-power","stage":"power","state":"installed","active":"release-a","drift":true}`,
			`{"id":"host-power","stage":"power","state":"installed","target":"release-b"}`},
		{"declared", activationApplicability{state: "stopped", declared: "active", applies: true},
			`{"id":"host-power","stage":"power","state":"stopped","active":"release-a","drift":true}`,
			`{"id":"host-power","stage":"power","state":"active","target":"release-b"}`},
	} {
		platform := newInitPlatformFixture()
		platform.converged[ports.ReconcileStagePower] = false
		owner := &activationStageReconciler{id: "host-power", stage: ports.ReconcileStagePower,
			inspectApplicability: func(context.Context) (activationApplicability, error) { return test.applicability, nil },
			platform: func(context.Context, activationApplicability) (ports.ReconcileStageRunner, error) {
				return platform, nil
			}}
		observed, err := owner.Observe(context.Background(), fingerprintPair, releasetransition.ReleaseLinks{Active: "release-a"})
		if err != nil {
			t.Fatal(err)
		}
		checkFingerprint(t, test.name+" actual", observed.Actual, "%s", test.actual)
		checkFingerprint(t, test.name+" desired", observed.Desired, "%s", test.desired)
	}
}

func TestProfileRuntimeFingerprintsAreFrozen(t *testing.T) {
	fixture := newConfigApplyRepairFixture(t, false)
	stale, current := strings.Repeat("a", 64), strings.Repeat("b", 64)
	fixture.cli.options.InitPlatform = &sampleRepairPlatformFixture{initPlatformFixture: newInitPlatformFixture(), observation: &ports.RuntimeObservation{
		State: ports.RuntimeStateStale, Actual: stale, Desired: current, Consequence: "restart", RootCommand: "helper apply"}}
	home, artifact := fixture.cli.env["SUBYARD_CONFIG_HOME"], releasetransition.Fingerprint(strings.Repeat("c", 64))
	owner := fixture.cli.profileActivationReconciler(releasetransition.ProcessRequest{ConfigHome: home, ArtifactDigest: artifact}, "sample-runtime").(*profileRuntimeActivationReconciler)
	previous, links := releasetransition.ReleaseID("release-old"), releasetransition.ReleaseLinks{Active: "release-a"}
	links.Previous = &previous
	observed, err := owner.Observe(context.Background(), fingerprintPair, links)
	if err != nil {
		t.Fatal(err)
	}
	checkFingerprint(t, "desired", observed.Desired, `{"id":"sample-runtime","target":"release-b","artifact":"%s"}`, artifact)
	checkFingerprint(t, "actual", observed.Actual,
		`[{"Yard":"default","Project":"subyard","Instance":"yard","State":"installed","Digest":"%s","Desired":"%s"}]`, stale, current)
	recovery, err := owner.PrepareActivationRecovery(context.Background(), fingerprintPair, links)
	if err != nil {
		t.Fatal(err)
	}
	checkFingerprint(t, "recovery", recovery, `{"ID":"sample-runtime","Releases":{"from":"release-a","target":"release-b"},`+
		`"Links":{"active":"release-a","previous":"release-old"},"Targets":[{"Yard":"default","Project":"subyard","Instance":"yard",`+
		`"Runtime":{"state":"stale","actual":"%s","desired":"%s","consequence":"restart"}}]}`, stale, current)
	// Before the source migrations the yards cannot be read yet.
	owner.request.ConfigHome = testkit.TempDir(t)
	if observed, err = owner.Observe(context.Background(), fingerprintPair, links); err != nil {
		t.Fatal(err)
	}
	checkFingerprint(t, "pending migrations", observed.Actual, `{"id":"sample-runtime","state":"source-migrations-pending"}`)
}

func TestYardIDsFingerprintsAreFrozen(t *testing.T) {
	owner, incus, _, _ := yardIDsFixture(t, "1")
	incus.Reconcile.ProjectConfig["user.subyard.yard_id"] = yardIDTwo
	observed, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
	if err != nil {
		t.Fatal(err)
	}
	const shape = "work instance=true project=true\n"
	checkFingerprint(t, "desired", observed.Desired, "%s", shape)
	checkFingerprint(t, "actual", observed.Actual, "%s", shape+"work   "+yardIDTwo+"\n")
}

func TestSettingsActivationFingerprintsAreFrozen(t *testing.T) {
	recovered := func(t *testing.T, owner releasetransition.V2ActivationReconciler) releasetransition.V2ActivationObservation {
		t.Helper()
		observed, err := owner.Observe(context.Background(), fingerprintPair, releasetransition.ReleaseLinks{})
		if err != nil {
			t.Fatal(err)
		}
		binding, err := owner.(interface {
			PrepareActivationRecovery(context.Context, releasetransition.ReleasePair, releasetransition.ReleaseLinks) (releasetransition.Fingerprint, error)
		}).PrepareActivationRecovery(context.Background(), fingerprintPair, releasetransition.ReleaseLinks{})
		if err != nil || binding != observed.Binding {
			t.Fatalf("recovery binding %s, observed %s, %v", binding, observed.Binding, err)
		}
		return observed
	}
	t.Run("dead", func(t *testing.T) {
		program, home, path, _ := deadSettingsFixture(t)
		observed := recovered(t, &deadSettingsActivation{cli: program, home: home})
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		const desired = "# retained\n"
		source := filepath.Join(home, "overrides/host/agents/sample/settings.json")
		checkFingerprint(t, "actual", observed.Actual, "%s", content)
		checkFingerprint(t, "desired", observed.Desired, "%s", desired)
		checkFingerprint(t, "binding", observed.Binding, `{"Path":%q,"Expected":%s,"Desired":%s,`+
			`"Removed":[{"Name":"AGENT_sample_CONFIG","Path":%q,"Source":%q,"Line":2}],"Overrides":{%q:%s},"Missing":[%q]}`,
			path, encodedSnapshot(t, home, path), encodedBytes([]byte(desired)), path, source, source, encodedSnapshot(t, home, source),
			filepath.Join(program.options.RepositoryRoot, "private/agents/sample/settings.json"))
	})
	t.Run("renamed", func(t *testing.T) {
		program, home := renamedSettingsFixture(t)
		path := filepath.Join(home, "yards/selected/config.env")
		const content = "ENVIRONMENT_PROFILES=sample\nRESOURCE_OLD_PORT=51821\n"
		const desired = content + "RESOURCE_NEW_PORT='51821'\nSAMPLE_ADDED_PORT='443'\n"
		writeConfigCommandFile(t, path, content)
		observed := recovered(t, &renamedSettingsActivation{cli: program, home: home})
		checkFingerprint(t, "actual", observed.Actual, "%d:%s%d:%s", len(path), path, len(content), content)
		checkFingerprint(t, "desired", observed.Desired, "%d:%s%d:%s", len(path), path, len(desired), desired)
		checkFingerprint(t, "binding", observed.Binding, `{"Files":[{"Path":%q,"Expected":%s,"Desired":%s}],`+
			`"Renamed":[{"Path":%q,"From":"RESOURCE_OLD_PORT","To":"RESOURCE_NEW_PORT","Line":2}],`+
			`"Introduced":[{"Path":%q,"Profile":"sample","Name":"SAMPLE_ADDED_PORT","Value":"443"}]}`,
			path, encodedSnapshot(t, home, path), encodedBytes([]byte(desired)), path, path)
	})
}

func TestInstallationFingerprintsAreFrozen(t *testing.T) {
	fixture := newFixture(t, withCheckoutConfig())
	home := testkit.TempDir(t)
	runtimeRoot := filepath.Join(home, "runtime")
	if err := os.Mkdir(runtimeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	program := fixture.New(Options{RepositoryRoot: fixture.Root, Environment: []string{"HOME=" + home, "SUBYARD_HOME=" + home + "/data"}})
	owner := &installationActivationReconciler{cli: program, request: releasetransition.ProcessRequest{RuntimeRoot: runtimeRoot, ConfigHome: home + "/config"}}
	observe := func() releasetransition.V2ActivationObservation {
		t.Helper()
		observed, err := owner.Observe(context.Background(), releasetransition.ReleasePair{}, releasetransition.ReleaseLinks{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { owner.before.Close() })
		return observed
	}
	unread := fmt.Sprintf(`{"exists":false,"digest":"","identity":%s}`, encodedIdentity(config.PersistentFileIdentity{}))
	absent := fmt.Sprintf(`{"exists":false,"digest":"%x","identity":%s}`, sha256.Sum256(nil), encodedIdentity(config.PersistentFileIdentity{}))
	identity := fmt.Sprintf(`{"schema":1,"operatorUid":%d,"dataHome":%q,"configHome":%q,"runtimeRoot":%q,"cacheRoot":%q,"binDir":"","shellFiles":[]}`,
		os.Getuid(), home+"/data", home+"/config", runtimeRoot, home+"/data/releases")
	directory := func() string {
		tree, err := uninstall.CaptureRoot(runtimeRoot)
		if err != nil || len(tree.Entries) != 1 {
			t.Fatalf("runtime root: %v %v", tree, err)
		}
		entry := tree.Entries[0]
		return fmt.Sprintf(`{"Path":%q,"Binding":"","Entries":[{"Path":".","Mode":%d,"Size":0,"Modified":0,"Device":%d,"Inode":%d,"UID":%d,"GID":%d,"Changed":0,"Link":""}]}`,
			runtimeRoot, entry.Mode, entry.Device, entry.Inode, entry.UID, entry.GID)
	}
	missing := observe()
	checkFingerprint(t, "desired", missing.Desired, "%s", identity)
	checkFingerprint(t, "actual", missing.Actual, `{"Identity":%s,"Directory":%s,"Epoch":0}`, identity, directory())
	checkFingerprint(t, "missing binding", missing.Binding, `{"Directory":%s,"Epoch":0,"File":%s,"Bootstrap":%s}`, directory(), absent, unread)
	if err := owner.Reconcile(context.Background(), releasetransition.ReleaseLinks{}); err != nil {
		t.Fatal(err)
	}
	matching := observe()
	manifest, err := config.ReadPersistentFileSnapshot(runtimeRoot, filepath.Join(runtimeRoot, uninstall.ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	checkFingerprint(t, "matching binding", matching.Binding, `{"Directory":%s,"Epoch":0,"File":{"exists":true,"digest":"%x","identity":%s},"Bootstrap":%s}`,
		directory(), sha256.Sum256(manifest.Content), encodedIdentity(manifest.Identity), unread)
}
