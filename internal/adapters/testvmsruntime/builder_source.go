package testvmsruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Subyard/Subyard/internal/safefs"
)

func builderSourceCacheMiss(ctx context.Context, source string, err error) bool {
	var native *CommandError
	return ctx.Err() == nil && !strings.HasPrefix(source, "local:") && errors.As(err, &native) && native.ExitCode == 1 &&
		strings.HasSuffix(native.Message, "Failed getting remote image info: Failed getting image: The requested image couldn't be found")
}

func (rt *Runtime) builderSourceDir(build *BaseBuild) string {
	return filepath.Join(rt.Config.StateDir, "incoming-"+build.Key)
}

// The CLI can resolve a new fingerprint before the daemon refreshes its remote
// index. Export through the CLI and import the same bytes with staging ownership.
func (rt *Runtime) stageBuilderSource(ctx context.Context, registry *ImageRegistry, upstream incusImage, source string) error {
	images, err := rt.listImages(ctx, "local:", upstream.Fingerprint, "--project", "default")
	if err != nil {
		return err
	}
	if len(images) != 0 {
		if len(images) == 1 && images[0].Fingerprint == upstream.Fingerprint && images[0].Type == upstream.Type && images[0].Architecture == upstream.Architecture {
			return nil
		}
		return errors.New("local upstream image metadata mismatch")
	}
	dir := rt.builderSourceDir(registry.Build)
	if err := safefs.EnsurePrivateDir(dir); err != nil {
		return err
	}
	if _, err := rt.incus(ctx, "image", "export", source, filepath.Join(dir, "source")); err != nil {
		return err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	// A split Incus export emits source and source.root in fingerprint order.
	if len(files) != 1 && (len(files) != 2 || files[0].Name() != "source" || files[1].Name() != "source.root") {
		return errors.New("unexpected upstream image archive layout")
	}
	args := []string{"image", "import"}
	digest := sha256.New()
	for _, entry := range files {
		path := filepath.Join(dir, entry.Name())
		file, err := safefs.OpenRegular(path)
		if err != nil {
			return err
		}
		_, err = io.Copy(digest, file)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
		args = append(args, path)
	}
	if hex.EncodeToString(digest.Sum(nil)) != upstream.Fingerprint {
		return errors.New("exported upstream image fingerprint mismatch")
	}
	args = append(args, "local:", "--project", "default", "user.subyard.base_owner="+registry.Owner, "user.subyard.build_key="+registry.Build.Key)
	_, err = rt.incus(ctx, args...)
	return err
}

func (rt *Runtime) cleanupBuilderSource(ctx context.Context, build *BaseBuild) error {
	dir := rt.builderSourceDir(build)
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("invalid builder source staging directory")
	}
	// Uploads act in the default project and the native operation can survive
	// its client. Wait for the upload to finish before looking for tagged images.
	operations, err := rt.builderOperations(ctx, "default")
	if err != nil {
		return err
	}
	for _, operation := range operations {
		if operation.Class == "task" && operation.Description == "Downloading image" && operation.StatusCode < 200 {
			return errors.New("builder source image import still in progress")
		}
	}
	return os.RemoveAll(dir)
}
