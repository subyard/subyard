package releaseruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

func TestReleaseKeysListTwoDifferentKeys(t *testing.T) {
	keys, err := parseReleaseKeys(releaseKeysPEM)
	if err != nil || len(keys) < 2 || keys[0].Equal(keys[1]) {
		t.Fatalf("release keys = %d, %v", len(keys), err)
	}
}

// signedRelease is a published release served from memory.
type signedRelease struct {
	files     map[string][]byte
	requested []string
	fail      func(name string) (*http.Response, error)
}

func newSignedRelease(t *testing.T, version string, key ed25519.PrivateKey, change func(*releaseDescription)) *signedRelease {
	t.Helper()
	release := &signedRelease{files: map[string][]byte{}}
	name := "subyard-" + version + "-linux-" + goruntime.GOARCH + ".tar.gz"
	description := releaseDescription{Kind: releaseDescriptionKind, Repository: "subyard/Subyard", Version: version, Files: map[string]string{}}
	for _, suffix := range []string{"", ".sha256", ".manifest.json", ".provenance.json"} {
		release.files[name+suffix] = []byte("fixture " + name + suffix)
		digest := sha256.Sum256(release.files[name+suffix])
		description.Files[name+suffix] = hex.EncodeToString(digest[:])
	}
	if key == nil {
		return release
	}
	if change != nil {
		change(&description)
	}
	payload, err := json.Marshal(description)
	if err != nil {
		t.Fatal(err)
	}
	release.files["subyard-"+version+".release.json"] = payload
	release.files["subyard-"+version+".release.json.sig"] = ed25519.Sign(key, payload)
	return release
}

func (release *signedRelease) RoundTrip(request *http.Request) (*http.Response, error) {
	name := path.Base(request.URL.Path)
	release.requested = append(release.requested, name)
	if release.fail != nil {
		if response, err := release.fail(name); response != nil || err != nil {
			return response, err
		}
	}
	content, ok := release.files[name]
	if !ok {
		return &http.Response{StatusCode: 404, Status: "404 Not Found", Body: http.NoBody}, nil
	}
	return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(bytes.NewReader(content))}, nil
}

func TestUpdateAcceptsOnlySignedReleases(t *testing.T) {
	const version = "0.47.0"
	working, spare, foreign := testReleaseKey(t), testReleaseKey(t), testReleaseKey(t)
	bundle := "subyard-" + version + "-linux-" + goruntime.GOARCH + ".tar.gz"
	refusal := "yard update refused v" + version + ": it is not signed by Subyard's release process"
	// The fixture files are no real release, so an accepted one stops at the installer.
	const accepted = "exit status 3"
	unavailable := func(match string) func(string) (*http.Response, error) {
		return func(name string) (*http.Response, error) {
			if strings.HasSuffix(name, match) {
				return &http.Response{StatusCode: 503, Status: "503 Service Unavailable", Body: http.NoBody}, nil
			}
			return nil, nil
		}
	}
	for _, test := range []struct {
		name     string
		key      ed25519.PrivateKey
		describe func(*releaseDescription)
		change   func(*signedRelease)
		want     string
		cached   int
	}{
		{name: "working key", key: working, want: accepted, cached: 4},
		{name: "spare key", key: spare, want: accepted, cached: 4},
		{name: "no signature", want: refusal},
		{name: "description without signature", key: working, want: refusal,
			change: func(release *signedRelease) { delete(release.files, "subyard-"+version+".release.json.sig") }},
		{name: "foreign key", key: foreign, want: refusal},
		{name: "changed description", key: working, want: refusal,
			change: func(release *signedRelease) { release.files["subyard-"+version+".release.json"][0] = ' ' }},
		{name: "other version", key: working, want: refusal, describe: func(value *releaseDescription) { value.Version = "0.46.9" }},
		{name: "other repository", key: working, want: refusal, describe: func(value *releaseDescription) { value.Repository = "Other/Project" }},
		{name: "other kind", key: working, want: refusal, describe: func(value *releaseDescription) { value.Kind = "other" }},
		{name: "no files", key: working, want: refusal, describe: func(value *releaseDescription) { value.Files = nil }},
		{name: "changed file", key: working, want: refusal,
			change: func(release *signedRelease) { release.files[bundle] = []byte("foreign") }},
		{name: "unlisted file", key: working, want: refusal, describe: func(value *releaseDescription) { delete(value.Files, bundle) }},
		{name: "missing release", want: "release download failed; current runtime was not changed: download returned 404 Not Found",
			change: func(release *signedRelease) { clear(release.files) }},
		{name: "description unavailable", key: working, want: "release download failed; current runtime was not changed: download returned 503",
			change: func(release *signedRelease) { release.fail = unavailable(".release.json") }},
		{name: "signature unavailable", key: working, want: "release download failed; current runtime was not changed: download returned 503",
			change: func(release *signedRelease) { release.fail = unavailable(".sig") }},
		{name: "no network", key: working, want: "release download failed; current runtime was not changed: ",
			change: func(release *signedRelease) {
				release.fail = func(string) (*http.Response, error) { return nil, errors.New("no route to host") }
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			release := newSignedRelease(t, version, test.key, test.describe)
			if test.change != nil {
				test.change(release)
			}
			runtime, parsed, _ := signatureRuntime(t, release, working, spare)
			parsed.version, parsed.tag = version, "v"+version
			_, _, err := runtime.publishCandidate(context.Background(), parsed)
			if err == nil || !strings.HasPrefix(err.Error(), test.want) || strings.Contains(err.Error(), "not signed") != (test.want == refusal) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			if entries, _ := os.ReadDir(filepath.Join(parsed.cache, version)); len(entries) != test.cached {
				t.Fatalf("cache holds %v", entries)
			}
		})
	}
}

// Only the operator's own choice lifts the requirement, never what GitHub serves.
func TestUnsignedReleaseExceptions(t *testing.T) {
	for _, test := range []struct {
		name, version string
		change        func(*options)
		environment   map[string]string
		required      bool
		warning       bool
	}{
		{name: "latest", version: "0.47.0", required: true},
		{name: "old release offered as latest", version: "0.46.0", required: true},
		{name: "explicit old version", version: "0.46.0", change: func(value *options) { value.versionExplicit = true }, warning: true},
		{name: "explicit new version", version: "0.47.0", change: func(value *options) { value.versionExplicit = true }, required: true},
		{name: "explicit pre-release", version: "0.46.0-rc.1", change: func(value *options) { value.versionExplicit = true }, required: true},
		{name: "explicit build", version: "0.46.0+other", change: func(value *options) { value.versionExplicit = true }, required: true},
		{name: "hop of an update path", version: "0.42.0", required: true, change: func(value *options) {
			value.versionExplicit, value.updatePath = true, []string{"0.40.0", "0.42.0", "0.47.0"}
		}},
		{name: "continued update path", version: "0.42.0", required: true, change: func(value *options) { value.versionExplicit = true },
			environment: map[string]string{UpdatePathInput: "0.40.0,0.41.0,0.42.0"}},
		{name: "mirror", version: "0.47.0", change: func(value *options) { value.baseURL = "https://mirror.invalid" }, required: true},
		{name: "local directory", version: "0.47.0", change: func(value *options) { value.baseURL = "file:///release" }},
		{name: "offline", version: "0.47.0", change: func(value *options) { value.offline = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime, parsed, stderr := signatureRuntime(t, &signedRelease{})
			if test.environment != nil {
				runtime.config.Inputs = fixtureCommandInputs(test.environment)
			}
			parsed.version = test.version
			if test.change != nil {
				test.change(&parsed)
			}
			if got := runtime.signatureRequired(parsed); got != test.required {
				t.Fatalf("signature required = %t", got)
			}
			if got := strings.Contains(stderr.String(), "older than release signing"); got != test.warning {
				t.Fatalf("warning = %q", stderr)
			}
		})
	}
}

// The local sources and the old release reach the installer without a request for a signature.
func TestUnsignedSourcesInstallWithoutSignature(t *testing.T) {
	for _, source := range []string{"file", "offline", "old"} {
		t.Run(source, func(t *testing.T) {
			version := "0.47.0"
			if source == "old" {
				version = "0.46.0"
			}
			release := newSignedRelease(t, version, nil, nil)
			runtime, parsed, _ := signatureRuntime(t, release)
			parsed.version, parsed.versionExplicit = version, true
			directory := filepath.Join(parsed.cache, version)
			switch source {
			case "file":
				directory = testkit.TempDir(t)
				parsed.baseURL = "file://" + directory
			case "offline":
				parsed.offline = true
				if err := os.Mkdir(directory, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if source != "old" {
				for name, content := range release.files {
					testkit.WriteFile(t, filepath.Join(directory, name), content, 0o600)
				}
			}
			_, _, err := runtime.publishCandidate(context.Background(), parsed)
			if err == nil || !strings.HasPrefix(err.Error(), "exit status 3") {
				t.Fatalf("error = %v", err)
			}
			for _, name := range release.requested {
				if strings.Contains(name, ".release.json") {
					t.Fatalf("requested %s", name)
				}
			}
			if source != "old" && len(release.requested) != 0 {
				t.Fatalf("requests = %v", release.requested)
			}
		})
	}
}

func testReleaseKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// signatureRuntime serves release over HTTPS to a runtime that accepts keys and
// whose installer always fails with status 3.
func signatureRuntime(t *testing.T, release *signedRelease, keys ...ed25519.PrivateKey) (*Runtime, options, *bytes.Buffer) {
	t.Helper()
	root := testkit.TempDir(t)
	installer := filepath.Join(root, "installer")
	testkit.WriteFile(t, installer, []byte("#!/bin/sh\nexit 3\n"), 0o700)
	stderr := &bytes.Buffer{}
	runtime := New(Config{Inputs: fixtureCommandInputs(map[string]string{"HOME": root}), Installer: installer,
		Stderr: stderr, HTTPClient: &http.Client{Transport: release}})
	runtime.releaseKeys = nil
	for _, key := range keys {
		runtime.releaseKeys = append(runtime.releaseKeys, key.Public().(ed25519.PublicKey))
	}
	cache := filepath.Join(root, "cache")
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	return runtime, options{cache: cache, root: filepath.Join(root, "runtime"), repository: "Subyard/Subyard", tag: "v0.47.0"}, stderr
}
