package releaseruntime

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/blang/semver/v4"
)

// releaseKeysPEM lists the public keys of Subyard's release process. The
// publication tooling reads the same file.
//
//go:embed release-keys.pem
var releaseKeysPEM []byte

const (
	releaseDescriptionKind = "subyard-release-v1"
	// lastUnsignedVersion is the last release published without a signature.
	lastUnsignedVersion = "0.46.0"
	// maxReleaseDescription bounds the two files read before anything is trusted.
	maxReleaseDescription = 1 << 20
)

// releaseDescription is the signed statement of one published release.
type releaseDescription struct {
	Kind       string            `json:"kind"`
	Repository string            `json:"repository"`
	Version    string            `json:"version"`
	Files      map[string]string `json:"files"`
}

// errUnsignedFile reports a downloaded file that its release's signature does not cover.
var errUnsignedFile = errors.New("downloaded file differs from the signed release")

type downloadStatusError struct {
	code   int
	status string
}

func (failure downloadStatusError) Error() string { return "download returned " + failure.status }

func downloadNotFound(err error) bool {
	var failure downloadStatusError
	return errors.As(err, &failure) && failure.code == http.StatusNotFound
}

func unsignedReleaseError(version, reason string) error {
	return fmt.Errorf("yard update refused v%s: it is not signed by Subyard's release process (%s); "+
		"your current version stays active, do not install it by hand", version, reason)
}

func releaseDownloadError(err error) error {
	return fmt.Errorf("release download failed; current runtime was not changed: %w", err)
}

func parseReleaseKeys(data []byte) ([]ed25519.PublicKey, error) {
	var keys []ed25519.PublicKey
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		key, ok := parsed.(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("release key is not an Ed25519 public key")
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// signatureRequired reports whether the selected source must carry a release
// signature. Only the operator's own input can lift it: the cache, a local
// directory, or --version of a release older than signing. Neither the latest
// release nor a hop of an update path counts as that input.
func (runtime *Runtime) signatureRequired(options options) bool {
	if options.offline || strings.HasPrefix(options.baseURL, "file://") {
		return false
	}
	version, err := semver.Parse(options.version)
	walking := options.updatePath != nil || runtime.config.Inputs.value(UpdatePathInput, runtime.config.Context) != ""
	if !options.versionExplicit || walking || err != nil || len(version.Pre)+len(version.Build) != 0 ||
		version.GT(semver.MustParse(lastUnsignedVersion)) {
		return true
	}
	if !options.quiet && runtime.config.Stderr != nil {
		fmt.Fprintf(runtime.config.Stderr, "warning: v%s is older than release signing; nothing proves that its files are Subyard's\n", options.version)
	}
	return false
}

// signedReleaseFiles returns the SHA-256 of every file of the selected release
// from its signed description. bundle names a file every release has: without
// it a missing description means a missing release.
func (runtime *Runtime) signedReleaseFiles(ctx context.Context, options options, bundle string) (map[string]string, error) {
	name := fmt.Sprintf("subyard-%s.release.json", options.version)
	payload, err := runtime.readReleaseFile(ctx, options, name)
	if downloadNotFound(err) {
		if _, probeErr := runtime.readReleaseFile(ctx, options, bundle+".sha256"); probeErr != nil {
			return nil, releaseDownloadError(probeErr)
		}
		return nil, unsignedReleaseError(options.version, "no signature")
	}
	if err != nil {
		return nil, releaseDownloadError(err)
	}
	signature, err := runtime.readReleaseFile(ctx, options, name+".sig")
	if downloadNotFound(err) {
		return nil, unsignedReleaseError(options.version, "no signature")
	}
	if err != nil {
		return nil, releaseDownloadError(err)
	}
	valid := false
	for _, key := range runtime.releaseKeys {
		valid = valid || ed25519.Verify(key, payload, signature)
	}
	if !valid {
		return nil, unsignedReleaseError(options.version, "wrong signature")
	}
	var description releaseDescription
	if err := json.Unmarshal(payload, &description); err != nil || description.Kind != releaseDescriptionKind || description.Files == nil ||
		description.Version != options.version || !strings.EqualFold(description.Repository, options.repository) {
		return nil, unsignedReleaseError(options.version, "the signature belongs to another release")
	}
	return description.Files, nil
}

func (runtime *Runtime) readReleaseFile(ctx context.Context, options options, name string) ([]byte, error) {
	reader, err := runtime.openReleaseFile(ctx, options, name)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	payload, err := io.ReadAll(io.LimitReader(reader, maxReleaseDescription+1))
	if err == nil && len(payload) > maxReleaseDescription {
		err = fmt.Errorf("%s is too large", name)
	}
	return payload, err
}
