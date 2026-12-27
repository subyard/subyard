package settings

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/safefs"
)

func hardenCheckout(root string) error {
	_, err := CheckoutPermissions(root, true)
	return err
}

func CheckoutPermissions(root string, apply bool) (bool, error) {
	gitDirectory := filepath.Join(root, ".git")
	needsRepair := false
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == gitDirectory {
			return filepath.SkipDir
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.Mode().IsRegular() {
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Uid != uint32(os.Getuid()) {
				return fmt.Errorf("cloned path is not operator-owned: %s", path)
			}
			if stat.Nlink != 1 {
				return nil
			}
		}
		protected := info.Mode().Perm() &^ 0o022
		if protected == info.Mode().Perm() {
			return nil
		}
		needsRepair = true
		if !apply {
			return nil
		}
		return os.Chmod(path, protected)
	})
	return needsRepair, err
}

func hardenCandidate(root string) error {
	gitPath := filepath.Join(root, ".git")
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == gitPath && info.IsDir() {
			return filepath.SkipDir
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.Mode().IsRegular() {
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || stat.Uid != uint32(os.Getuid()) {
				return fmt.Errorf("candidate path is not operator-owned: %s", path)
			}
			if stat.Nlink != 1 {
				content, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				// Atomic replacement breaks the hard link without removing the path.
				return safefs.WriteFile(path, content, safefs.Options{
					Mode: info.Mode().Perm() &^ 0o022, ExactMode: true,
				})
			}
		}
		protected := info.Mode().Perm() &^ 0o022
		if protected == info.Mode().Perm() {
			return nil
		}
		return os.Chmod(path, protected)
	})
}

func privateCheckoutAncestor(path string) (string, error) {
	current := filepath.Clean(path)
	for {
		info, err := os.Lstat(current)
		if err == nil {
			if err := validatePrivateCheckoutDirectory(current, info); err != nil {
				return "", err
			}
			return current, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		next := filepath.Dir(current)
		if next == current {
			return "", errors.New(
				"configuration source checkout has no safe existing parent",
			)
		}
		current = next
	}
}

func validatePrivateCheckoutDirectory(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() ||
		info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf(
			"configuration source parent must be a private real directory: %s", path,
		)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) {
		return fmt.Errorf(
			"configuration source parent is not operator-owned: %s", path,
		)
	}
	return nil
}

func installCheckout(
	stage string,
	checkout string,
	existingAncestor string,
) error {
	if stage == "" {
		return nil
	}
	parent := filepath.Dir(checkout)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	current := parent
	for {
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if err := validatePrivateCheckoutDirectory(current, info); err != nil {
			return err
		}
		if current == existingAncestor {
			break
		}
		next := filepath.Dir(current)
		if next == current || !pathContains(existingAncestor, next) {
			return errors.New("configuration source parent escaped its prepared root")
		}
		current = next
	}
	if _, err := os.Lstat(checkout); err == nil {
		return errors.New("configuration source checkout appeared after preview")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(stage, checkout); err != nil {
		return fmt.Errorf("install prepared configuration source checkout: %w", err)
	}
	return syncDirectoryChain(parent, existingAncestor)
}

func syncDirectoryChain(path, stop string) error {
	current := path
	for {
		directory, err := os.Open(current)
		if err != nil {
			return err
		}
		syncErr := directory.Sync()
		closeErr := directory.Close()
		if syncErr != nil {
			return syncErr
		}
		if closeErr != nil {
			return closeErr
		}
		if current == stop {
			return nil
		}
		next := filepath.Dir(current)
		if next == current || !pathContains(stop, next) {
			return errors.New("configuration source durability path escaped its prepared root")
		}
		current = next
	}
}

// applyMovedCheckout protects a checkout that a pull or push moved and applies its
// settings if they are the previewed ones. moved and command word the refusals.
func applyMovedCheckout(options configsync.Options, checkout, previewed, moved, command string) (configsync.Plan, error) {
	if err := hardenCheckout(checkout); err != nil {
		return configsync.Plan{}, fmt.Errorf("protect %s configuration checkout: %w", moved, err)
	}
	options.SourceRoot = checkout
	options.SourceIdentityRoot = checkout
	plan, err := configsync.BuildPlan(options)
	if err != nil {
		return configsync.Plan{}, fmt.Errorf("revalidate %s configuration: %w", moved, err)
	}
	if plan.Digest != previewed {
		return configsync.Plan{}, errors.New("configuration source or live settings changed after preview; rerun " + command)
	}
	if err := configsync.Apply(plan); err != nil {
		return configsync.Plan{}, err
	}
	return plan, nil
}
