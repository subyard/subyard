package reconcileruntime

import (
	"encoding/json"
	"slices"
	"sync/atomic"
)

const MaxInstalledRecipe = 96 << 20

type installedRecipeFile struct {
	Path    string `json:"path"`
	Content []byte `json:"content"`
}
type installedSourceGuard struct {
	Path   string `json:"path"`
	Before string `json:"before"`
}
type installedRecipe struct {
	Version    int                    `json:"version"`
	Owner      string                 `json:"owner"`
	Source     string                 `json:"source"`
	Runtime    string                 `json:"runtime"`
	Resources  string                 `json:"resources"`
	Launcher   string                 `json:"launcher"`
	HookBefore string                 `json:"hookBefore"`
	Leaves     []string               `json:"leaves"`
	Files      []installedRecipeFile  `json:"files"`
	Profile    string                 `json:"profile,omitempty"`
	Handler    string                 `json:"handler,omitempty"`
	Native     []installedSourceGuard `json:"native,omitempty"`
}

func (p *PreparedInstalledRuntime) Recipe() []byte {
	r := installedRecipe{Version: 1, Owner: p.owner, Source: p.source, Runtime: p.runtime, Resources: p.resources, Launcher: p.keyLauncher, HookBefore: p.hookBefore, Leaves: p.leaves, Profile: p.profile, Handler: p.handler, Native: p.native}
	paths := make([]string, 0, len(p.files))
	for path := range p.files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		r.Files = append(r.Files, installedRecipeFile{path, p.files[path]})
	}
	raw, _ := json.Marshal(r)
	return raw
}

// PreparedInstalledRuntime retains the approved source bytes that the release
// transition reads to render the owner project configuration.
type PreparedInstalledRuntime struct {
	owner, source, runtime string
	leaves                 []string
	files                  map[string][]byte
	keyLauncher            string
	hookBefore, resources  string
	closed                 atomic.Bool
	profile, handler       string
	native                 []installedSourceGuard
}

func (p *PreparedInstalledRuntime) Close() error {
	if p == nil {
		return nil
	}
	p.closed.Store(true)
	return nil
}

func (runtime Runtime) installedResourceBinding() string {
	paths := runtime.Yard.Paths
	paths.RepositoryRoot = runtime.bindingPath(paths.RepositoryRoot)
	paths.ConfigDir = runtime.bindingPath(paths.ConfigDir)
	return installedRuntimeDigest(paths)
}
