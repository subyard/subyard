package hostruntime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FindConntrack checks absolute PATH entries first, then the supplied system
// directories. Ignoring relative entries prevents boot from running a binary
// from its current working directory.
func FindConntrack(path string, systemDirectories ...string) (string, bool) {
	return FindTool("conntrack", path, systemDirectories...)
}

// FindNFT finds nft as FindConntrack finds conntrack, including the sbin
// directories that an operator PATH can omit.
func FindNFT() (string, bool) {
	return FindTool("nft", os.Getenv("PATH"), "/usr/sbin", "/sbin", "/usr/bin")
}

// FindTool returns the first executable regular file named tool in the
// absolute PATH entries, then in the system directories.
func FindTool(tool, path string, systemDirectories ...string) (string, bool) {
	for _, directory := range append(filepath.SplitList(path), systemDirectories...) {
		if !filepath.IsAbs(directory) {
			continue
		}
		candidate := filepath.Join(directory, tool)
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, true
		}
	}
	return "", false
}

// HelperEnginePath names an engine image that a root helper invocation can
// resolve. A release transition runs a sealed memfd, whose reported path does
// not exist; the running process keeps the same verified image reachable
// through its process-qualified path.
func HelperEnginePath(engine string) string {
	if strings.HasPrefix(engine, "/memfd:") {
		return fmt.Sprintf("/proc/%d/exe", os.Getpid())
	}
	return engine
}
