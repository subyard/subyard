package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/testkit"
)

// A newer release appends a migration of a kind this release does not know
// and has already lowered the history to this release's epochs. Rolling back
// to this release through its own process entry reads the newer registry by
// its sealed digest only and returns a plan.
func TestRollbackEntryAcceptsAForeignSourceRegistry(t *testing.T) {
	cliFixture := newFixture(t, withCheckoutConfig(), withWorkingDir(""))
	v030, err := os.ReadFile(filepath.Join("..", "releasetransition", "testdata", "v0.30.0-release-transition.json"))
	if err != nil {
		t.Fatal(err)
	}
	if shipped, err := os.ReadFile(filepath.Join(cliFixture.Root, "config", "release-transition.json")); err != nil || !bytes.Equal(shipped, v030) {
		t.Fatal("this engine no longer stands in for the v0.30.0 registry")
	}
	var successor map[string]any
	if err := json.Unmarshal(v030, &successor); err != nil {
		t.Fatal(err)
	}
	successor["currentEpochs"].(map[string]any)["power-metadata"] = 5
	successor["migrations"] = append(successor["migrations"].([]any), map[string]any{
		"id": "future-power-v5", "domain": "power-metadata", "fromEpoch": 4, "toEpoch": 5, "kind": "future-power-kind-v1",
	})
	successorPayload, err := json.Marshal(successor)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := releasetransition.ParseRegistryV2(successorPayload, releasetransition.BuiltinCapabilityCatalog()); err == nil {
		t.Fatal("the appended kind is known to this release")
	}

	home := testkit.TempDir(t)
	runtimeRoot, configHome := filepath.Join(home, "runtime"), filepath.Join(home, "config")
	successorDigest := writeSealedEquivalentRelease(t, runtimeRoot, equivalentSuccessor, "0.31.0", map[string][]byte{
		"config/release-transition.json": successorPayload,
		"config/release-rollback.json": []byte(fmt.Sprintf(`{"schemaVersion":1,"predecessorRegistryDigest":%q,"migrations":[`+
			`{"id":"future-power-v5","down":"tolerated","reason":"the predecessor ignores the future power field"}],"profileFormats":[]}`, v030CanonicalDigest(t))),
	})
	targetDigest := writeSealedEquivalentRelease(t, runtimeRoot, equivalentPredecessor, "0.30.0", map[string][]byte{"config/release-transition.json": v030})
	for link, release := range map[string]string{"current": equivalentSuccessor, "previous": equivalentPredecessor} {
		if err := os.Symlink("releases/"+release, filepath.Join(runtimeRoot, link)); err != nil {
			t.Fatal(err)
		}
	}
	// History at the target's epochs, checkpointed by the v0.30.0 engine.
	history, err := os.ReadFile(filepath.Join("..", "releasetransition", "testdata", "v0.30.0-completed-install-checkpointed.json"))
	if err != nil {
		t.Fatal(err)
	}
	var files map[string]string
	if err := json.Unmarshal(history, &files); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"migrations/update.lock", "release-transition/v2/ledger.json", "release-transition/v2/history-checkpoint.json"} {
		writeReleaseTransitionTestFile(t, filepath.Join(configHome, path), []byte(files[path]), 0o600)
	}
	// The successor's completed update journal, with its own registry and catalog.
	foreign := releasetransition.Fingerprint(strings.Repeat("c", 64))
	authorization, resume := "plan-v1-"+releasetransition.PlanToken(strings.Repeat("a", 64)), "resume-v1-"+releasetransition.PlanToken(strings.Repeat("b", 64))
	intent, err := json.Marshal(struct {
		AuthorizationPlan releasetransition.PlanToken     `json:"authorizationPlan"`
		ResumePlan        releasetransition.PlanToken     `json:"resumePlan"`
		ObservationScope  releasetransition.Fingerprint   `json:"observationScope"`
		Steps             []releasetransition.JournalStep `json:"steps"`
	}{authorization, resume, foreign, []releasetransition.JournalStep{}})
	if err != nil {
		t.Fatal(err)
	}
	journal, err := releasetransition.MarshalJournal(releasetransition.JournalRecord{
		SchemaVersion: releasetransition.JournalSchemaV2, Transaction: "tx-0123456789abcdef",
		Goal:              releasetransition.Goal{Target: equivalentSuccessor, Direction: releasetransition.DirectionActivateTarget},
		Releases:          releasetransition.ReleasePair{From: equivalentPredecessor, Target: equivalentSuccessor},
		AuthorizationPlan: authorization, ResumePlan: resume, ArtifactDigest: successorDigest,
		RegistryDigest: releasetransition.Fingerprint(fmt.Sprintf("%x", sha256.Sum256(successorPayload))), CatalogDigest: foreign,
		ObservationScope: foreign, AuthorizationDigest: foreign, IntentDigest: releasetransition.Fingerprint(fmt.Sprintf("%x", sha256.Sum256(intent))),
		Checkpoint: releasetransition.JournalComplete, Steps: []releasetransition.JournalStep{},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeReleaseTransitionTestFile(t, filepath.Join(configHome, "release-transition/v2/journal.json"), journal, 0o600)

	request, err := json.Marshal(releasetransition.ProcessRequest{
		SchemaVersion: releasetransition.ProcessProtocolSchemaV1, Mode: releasetransition.ProcessInspect,
		RuntimeRoot: runtimeRoot, ConfigHome: configHome, Yard: "default",
		Target: equivalentPredecessor, Direction: releasetransition.DirectionActivatePrevious, ArtifactDigest: targetDigest,
	})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	program := cliFixture.New(Options{
		RepositoryRoot: cliFixture.Root, Environment: []string{"HOME=" + home},
		Stdin: bytes.NewReader(request), Stdout: &stdout, Stderr: &stderr,
	})
	if code := program.runReleaseTransition(context.Background(), nil); code != 0 {
		t.Fatalf("rollback entry = %d, stderr %q", code, stderr.String())
	}
	var response releasetransition.ProcessResponse
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("response %q: %v", stdout.String(), err)
	}
	if response.Outcome != nil || response.Inspection == nil || len(response.Inspection.Blockers) != 0 {
		t.Fatalf("the target refused the rollback: %s", stdout.String())
	}
}
