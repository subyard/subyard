package testvmsruntime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Only product-owned recipes cross this boundary. Never archive a checkout or
// discover files recursively: local settings and credentials are not recipes.
var recipeFiles = []string{
	"scripts/e2e-lab/base.sh",
	"scripts/01-install-incus.sh",
	"scripts/lib/runtime.sh",
	"scripts/lib/engine-context.sh",
	"scripts/lib/ui.sh",
	"scripts/lib/host.sh",
	"scripts/lib/download.sh",
	"scripts/lib-power.sh",
}

// RecipeBundle produces the exact trusted archive installed for base builders.
func RecipeBundle(root, dispatcher string) ([]byte, []byte, error) {
	var archive bytes.Buffer
	compressed := gzip.NewWriter(&archive)
	writer := tar.NewWriter(compressed)
	manifest, err := recipeManifest(root, dispatcher, writer)
	if err != nil {
		return nil, nil, err
	}
	if err := writer.WriteHeader(&tar.Header{Name: "manifest.sha256", Mode: 0644, Size: int64(len(manifest)), Typeflag: tar.TypeReg}); err != nil {
		return nil, nil, err
	}
	if _, err := writer.Write(manifest); err != nil {
		return nil, nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, nil, err
	}
	if err := compressed.Close(); err != nil {
		return nil, nil, err
	}
	return archive.Bytes(), manifest, nil
}

const recipeEngine = "bin/yard-engine"

func recipeManifest(root, dispatcher string, archive *tar.Writer) ([]byte, error) {
	var manifest bytes.Buffer
	appendFile := func(name, path string, mode int64) error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("recipe must be a regular file: %s", name)
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		digest := sha256.New()
		var destination io.Writer = digest
		if archive != nil {
			if err := archive.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: info.Size(), Typeflag: tar.TypeReg}); err != nil {
				return err
			}
			destination = io.MultiWriter(archive, digest)
		}
		if _, err := io.Copy(destination, file); err != nil {
			return err
		}
		fmt.Fprintf(&manifest, "%x  %s\n", digest.Sum(nil), name)
		return nil
	}
	for _, name := range recipeFiles {
		if err := appendFile(name, filepath.Join(root, filepath.FromSlash(name)), 0644); err != nil {
			return nil, err
		}
	}
	if err := appendFile(recipeEngine, dispatcher, 0755); err != nil {
		return nil, err
	}
	return manifest.Bytes(), nil
}

// recipesCurrent compares the installed recipe scripts with this release's. The
// bundled engine is left out: it keys base images, and another executable of the
// same revision must not rebuild them.
func (backend *Backend) recipesCurrent(ctx context.Context) (bool, error) {
	manifest, err := recipeManifest(backend.RepositoryRoot, backend.Dispatcher, nil)
	if err != nil {
		return false, err
	}
	installed, err := backend.incus(ctx, "exec", backend.Instance, "--project", backend.Project,
		"--", "cat", "/usr/local/libexec/subyard/e2e-recipes/manifest.sha256")
	if err != nil {
		return false, err
	}
	scripts := func(manifest string) string {
		return strings.Join(slices.DeleteFunc(strings.Split(strings.TrimSpace(manifest), "\n"), func(line string) bool {
			return strings.HasSuffix(line, "  "+recipeEngine)
		}), "\n")
	}
	return scripts(installed) == scripts(string(manifest)), nil
}

func (backend *Backend) installRecipes(ctx context.Context) error {
	archive, manifest, err := RecipeBundle(backend.RepositoryRoot, backend.Dispatcher)
	if err != nil {
		return err
	}
	return backend.installRecipeBundle(ctx, archive, manifest)
}

func (backend *Backend) installRecipeBundle(ctx context.Context, archive, manifest []byte) error {
	// Immutable content-addressed directories keep running builders insulated
	// from a simultaneous broker upgrade. The symlink swap is atomic. The reaper
	// removes a replaced generation (pruneRecipes); touch keeps a reused one.
	digest := sha256.Sum256(manifest)
	generation := fmt.Sprintf("/usr/local/libexec/subyard/e2e-recipes-%x", digest)
	script := `set -eu
root="$1" state="$2"
# The reaper prunes under this lock and is done within seconds. A build holds it
# for longer and prunes nothing, so the wait ends without the lock then.
if [ -d "$state" ]; then
  (umask 077; : >> "$state/images.json.lock")
  exec 9>> "$state/images.json.lock"
  flock -w 35 9 || :
fi
install -d -m 0755 /usr/local/libexec/subyard
if [ ! -d "$root" ]; then
  candidate=$(mktemp -d /usr/local/libexec/subyard/.e2e-recipes.XXXXXXXX)
  trap 'rm -rf -- "$candidate"' EXIT
  cat > "$candidate/recipe.tar.gz"
  tar -xOf "$candidate/recipe.tar.gz" manifest.sha256 > "$candidate/manifest.sha256"
  chmod 0644 "$candidate/recipe.tar.gz" "$candidate/manifest.sha256"
  chmod 0755 "$candidate"
  mv -T -- "$candidate" "$root"
else
  touch -- "$root"
  cat >/dev/null
fi
link=$(mktemp -u /usr/local/libexec/subyard/.e2e-recipes-link.XXXXXXXX)
ln -s -- "$root" "$link"
mv -Tf -- "$link" /usr/local/libexec/subyard/e2e-recipes
`
	_, _, err := backend.Runner.Run(ctx, "incus", []string{"exec", backend.Instance, "--project", backend.Project, "--", "sh", "-c", script, "install-recipes", generation, defaultStateDir}, nil, bytes.NewReader(archive))
	return err
}

// recipeLinkGrace covers an installer between its generation and its link.
const recipeLinkGrace = 10 * time.Minute

// pruneRecipes removes replaced recipe generations. Only a build reads them, and
// it does so under the image build lock, which the caller holds; a base and its
// leases record nothing but a digest.
func (rt *Runtime) pruneRecipes() error {
	if !filepath.IsAbs(rt.Config.RecipeRoot) {
		return errors.New("recipe root must be an absolute path")
	}
	current, err := os.Stat(rt.Config.RecipeRoot)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	generations, err := filepath.Glob(rt.Config.RecipeRoot + "-*")
	if err != nil {
		return err
	}
	for _, generation := range generations {
		info, err := os.Lstat(generation)
		if err != nil {
			return err
		}
		if os.SameFile(info, current) || !info.IsDir() || rt.Now().Sub(info.ModTime()) < recipeLinkGrace {
			continue
		}
		if err := os.RemoveAll(generation); err != nil {
			return err
		}
	}
	return nil
}
