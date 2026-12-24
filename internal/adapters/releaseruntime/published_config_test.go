//go:build publishedconfig

package releaseruntime

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/profile"
	"github.com/Subyard/Subyard/internal/releasetransition"
	"github.com/Subyard/Subyard/internal/resource"
	"github.com/Subyard/Subyard/internal/testkit"
	"github.com/blang/semver/v4"
)

// TestPublishedConfigLoads needs a Git checkout with the published window tags.
func TestPublishedConfigLoads(t *testing.T) {
	const repository = "../../.."
	const baselines = repository + "/dev/e2e/published-upgrade-baselines.tsv"
	data, err := os.ReadFile(baselines)
	if err != nil {
		t.Fatal(err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		t.Fatalf("%s has no published releases", baselines)
	}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		version, _, _ := strings.Cut(line, "\t")
		if _, err := semver.Parse(version); err != nil {
			t.Errorf("%s:%d: invalid release version %q: %v", baselines, i+1, version, err)
			continue
		}
		t.Run("v"+version, func(t *testing.T) {
			root := checkoutPublishedConfig(t, repository, "v"+version)
			home := testkit.TempDir(t)
			environment := map[string]string{"HOME": home, "SUBYARD_CONFIG_HOME": home}

			// Check the catalog's constituent loaders independently so an error
			// names the declaration even if the loader only returns a parse error.
			_, profileErr := profile.Load(root)
			_, integrationErr := profile.LoadIntegrations(root)
			_, retiredErr := profile.LoadRetired(root)
			packages, renamedErr := profile.Packages(root)
			if renamedErr == nil {
				_, _, renamedErr = profile.LoadRenamedSettings(packages)
			}
			_, resourceErr := resource.Load(root)
			for _, check := range []struct {
				path string
				err  error
			}{
				{"config/profiles/*/profile.json", profileErr},
				{"config/agents/*/integration.json", integrationErr},
				{"config/retired-components.json", retiredErr},
				{"config/profiles/*/renamed-settings.json", renamedErr},
				{"config/profiles/*/resources/*.res", resourceErr},
			} {
				if check.err != nil {
					t.Errorf("%s: %v", check.path, check.err)
				}
			}

			// These declarations are optional in retained releases.
			for _, check := range []struct {
				path  string
				parse func([]byte) error
			}{
				{"config/release-transition.json", func(data []byte) error {
					_, _, err := releasetransition.ParseRegistryV2(data, releasetransition.BuiltinCapabilityCatalog())
					return err
				}},
				{"config/release-checkpoint.json", releasetransition.ValidateMigrationCheckpointCapability},
				{"config/release-rollback.json", func(data []byte) error {
					_, err := releasetransition.ParseRollbackDeclaration(data)
					return err
				}},
				{"config/release-update-path.json", func(data []byte) error {
					_, err := releasetransition.ParseUpdatePathTable(data)
					return err
				}},
			} {
				data, err := os.ReadFile(filepath.Join(root, check.path))
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err == nil {
					err = check.parse(data)
				}
				if err != nil {
					t.Errorf("%s: %v", check.path, err)
				}
			}

			if profileErr != nil || integrationErr != nil || retiredErr != nil || renamedErr != nil || resourceErr != nil {
				return
			}
			if _, err := config.Load(config.LoadOptions{
				RepositoryRoot: root, OperatorHome: home, YardName: "default", Environment: environment,
			}); err != nil {
				t.Fatalf("config/ (shipped settings and catalog): %v", err)
			}
		})
	}
}

// TestPublishedClassContracts owns the list of contracts in which the members of a
// published_classes group must be equal, in bytes and modes, to share one upgrade lane.
// Members are equal in the listed contracts only; other files may differ.
func TestPublishedClassContracts(t *testing.T) {
	const repository = "../../.."
	contracts := []string{
		"bin", "config/agents", "config/installation-capabilities.json", "config/migrations.json",
		"config/release-checkpoint.json", "config/release-transition.json", "config/release-update-path.json",
	}
	data, err := os.ReadFile(repository + "/dev/e2e/release-vm-checks.json")
	if err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Classes [][]string `json:"published_classes"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		t.Fatal(err)
	}
	for _, members := range catalog.Classes {
		var expected map[string]string
		for i, version := range members {
			ref := "refs/tags/v" + version
			// A tree or blob ID covers its content; ls-tree adds the mode.
			arguments := append([]string{"-C", repository, "ls-tree", "--full-tree", ref, "--"}, contracts...)
			output, err := exec.CommandContext(t.Context(), "git", arguments...).CombinedOutput()
			if err != nil {
				t.Fatalf("%s: fetch tags: git fetch --tags (%v: %s)", ref, err, bytes.TrimSpace(output))
			}
			actual := map[string]string{}
			for line := range strings.Lines(string(output)) {
				entry, path, _ := strings.Cut(strings.TrimSpace(line), "\t")
				actual[path] = entry
			}
			if i == 0 {
				expected = actual
			}
			for _, path := range contracts {
				if actual[path] == "" {
					t.Errorf("v%s has no %s", version, path)
				} else if actual[path] != expected[path] {
					t.Errorf("%s differs between v%s and v%s: v%s needs its own upgrade lane", path, members[0], version, version)
				}
			}
		}
	}
}

func checkoutPublishedConfig(t *testing.T, repository, tag string) string {
	t.Helper()
	ref := "refs/tags/" + tag
	if output, err := exec.CommandContext(t.Context(), "git", "-C", repository, "rev-parse", "--verify", ref+"^{commit}").CombinedOutput(); err != nil {
		t.Fatalf("%s: fetch tags: git fetch --tags (%v: %s)", ref, err, bytes.TrimSpace(output))
	}
	var stderr bytes.Buffer
	gitArchive := exec.CommandContext(t.Context(), "git", "-C", repository, "-c", "tar.umask=0022", "archive", "--format=tar", ref, "config/")
	gitArchive.Stderr = &stderr
	archive, err := gitArchive.Output()
	if err != nil {
		t.Fatalf("git archive %s config/: %v: %s", tag, err, bytes.TrimSpace(stderr.Bytes()))
	}
	root := testkit.TempDir(t)
	extract := exec.CommandContext(t.Context(), "tar", "--extract", "--same-permissions", "--no-same-owner", "--directory", root)
	extract.Stdin = bytes.NewReader(archive)
	if output, err := extract.CombinedOutput(); err != nil {
		t.Fatalf("extract %s config/: %v: %s", tag, err, bytes.TrimSpace(output))
	}
	return root
}
