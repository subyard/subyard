package releaseruntime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Subyard/Subyard/internal/testkit"
)

// releaseAssets is a directory with one release whose bundle is a valid but
// empty archive: both scripts read all metadata before they refuse the bundle.
type releaseAssets struct {
	t                    *testing.T
	directory, bundle    string
	manifest, provenance string
}

func newReleaseAssets(t *testing.T) releaseAssets {
	t.Helper()
	assets := releaseAssets{t: t, directory: testkit.TempDir(t)}
	name := "subyard-1.2.3-linux-" + runtime.GOARCH + ".tar.gz"
	assets.bundle = filepath.Join(assets.directory, name)
	var bundle bytes.Buffer
	compressed := gzip.NewWriter(&bundle)
	archive := tar.NewWriter(compressed)
	if err := archive.WriteHeader(&tar.Header{Name: "./file", Mode: 0o644, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(bundle.Bytes()))
	testkit.WriteFile(t, assets.bundle, bundle.Bytes(), 0o600)
	testkit.WriteFile(t, assets.bundle+".sha256", []byte(digest+"  "+name+"\n"), 0o600)
	assets.manifest = `{"schemaVersion":1,"kind":"runtime","version":"1.2.3","os":"linux","arch":"` + runtime.GOARCH +
		`","rpc":{"min":1,"max":1},"projectStateSchema":1,"credentialSchema":1,"migrationSchema":1,` +
		`"minimumConfigLayout":1,"configLayout":5,"bootstrapDraft":"private-release-draft-v1"}`
	assets.provenance = `{"schemaVersion":1,"artifact":"` + name + `","sha256":"` + digest + `","version":"1.2.3",` +
		`"sourceRepository":"github.com/Dmitry-Borodin/Subyard","canonicalRepository":"github.com/Subyard/Subyard","sourceRevision":"abc"}`
	return assets
}

func (assets releaseAssets) publish(manifest, provenance string) {
	assets.t.Helper()
	testkit.WriteFile(assets.t, assets.bundle+".manifest.json", []byte(manifest), 0o600)
	testkit.WriteFile(assets.t, assets.bundle+".provenance.json", []byte(provenance), 0o600)
}

// install and verify return the refusal of the installer and of the publisher.
func (assets releaseAssets) install(directory string, environment ...string) string {
	assets.t.Helper()
	return assets.refusal(directory, append(environment, "YARD_RELEASE_BASE_URL=file://"+assets.directory),
		"dev/bootstrap-runtime.sh", "--version", "1.2.3", "--yes")
}

func (assets releaseAssets) verify(directory string, arguments ...string) string {
	assets.t.Helper()
	return assets.refusal(directory, nil, "scripts/install-runtime-release.sh", append(arguments,
		"--bundle", assets.bundle, "--checksum", assets.bundle+".sha256",
		"--manifest", assets.bundle+".manifest.json", "--provenance", assets.bundle+".provenance.json")...)
}

func (assets releaseAssets) refusal(directory string, environment []string, script string, arguments ...string) string {
	assets.t.Helper()
	path, err := filepath.Abs("../../../" + script)
	if err != nil {
		assets.t.Fatal(err)
	}
	home := testkit.TempDir(assets.t)
	command := exec.Command("bash", append([]string{path}, arguments...)...)
	command.Dir = directory
	command.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "SHELL=/bin/bash",
		"TMPDIR=" + home, "SUBYARD_OWNER_LOCK_ROOT=" + home}, environment...)
	output, err := command.CombinedOutput()
	if err == nil {
		assets.t.Fatalf("%s accepted a release without an engine: %s", script, output)
	}
	return string(output)
}

const (
	installerAccepted = "bootstrap-runtime: invalid bundle engine"
	publisherAccepted = "install-runtime-release: bundle is missing bin/yard"
)

// Both scripts run where the operator called them, for example in a directory
// with downloads: Python must not load modules from there.
func TestReleaseScriptsLoadNoCodeFromTheWorkingDirectory(t *testing.T) {
	assets := newReleaseAssets(t)
	assets.publish(assets.manifest, assets.provenance)
	directory := testkit.TempDir(t)
	loaded := filepath.Join(directory, "loaded")
	for _, module := range []string{"tarfile", "json", "hashlib", "pathlib", "subprocess", "shutil"} {
		testkit.WriteFile(t, filepath.Join(directory, module+".py"),
			[]byte("with open("+fmt.Sprintf("%q", loaded)+", 'a') as log: log.write('"+module+" ')\nraise SystemExit(0)\n"), 0o600)
	}
	expect := func(name, output, want string) {
		t.Helper()
		if modules, err := os.ReadFile(loaded); err == nil {
			t.Errorf("%s loaded %sfrom the working directory: %s", name, modules, output)
			if err := os.Remove(loaded); err != nil {
				t.Fatal(err)
			}
		} else if !strings.Contains(output, want) {
			t.Errorf("%s = %q, want %q", name, output, want)
		}
	}
	expect("installer", assets.install(directory), installerAccepted)
	expect("publisher check", assets.verify(directory, "--check"), publisherAccepted)
	expect("publisher", assets.verify(directory), publisherAccepted)
}

func TestReleaseScriptsRefuseMalformedMetadata(t *testing.T) {
	assets := newReleaseAssets(t)
	assets.publish(assets.manifest, assets.provenance)
	if output := assets.install(assets.directory); !strings.Contains(output, installerAccepted) {
		t.Fatalf("installer = %q", output)
	}
	if output := assets.verify(assets.directory, "--check"); !strings.Contains(output, publisherAccepted) {
		t.Fatalf("publisher = %q", output)
	}
	replace := func(old, replacement string) func(string) string {
		return func(document string) string {
			if !strings.Contains(document, old) {
				t.Fatalf("%q is not in %s", old, document)
			}
			return strings.Replace(document, old, replacement, 1)
		}
	}
	extra := func(member string) func(string) string { return replace("{", "{"+member+",") }
	type row struct {
		name   string
		change func(string) string
		// publisherOnly marks a member that the installer does not read.
		publisherOnly bool
		// publisher is its refusal when it is not the one of the whole document.
		publisher string
	}
	document := []row{
		{name: "duplicate key", change: extra(`"schemaVersion":1`)},
		{name: "duplicate key with another value", change: extra(`"version":"9.9.9"`)},
		{name: "nested duplicate key", change: extra(`"extra":{"a":1,"a":1}`)},
		{name: "true instead of 1", change: replace(`"schemaVersion":1`, `"schemaVersion":true`)},
		{name: "text instead of 1", change: replace(`"schemaVersion":1`, `"schemaVersion":"1"`)},
		{name: "a number beyond a double", change: replace(`"schemaVersion":1`, `"schemaVersion":1e999`)},
		{name: "a number that a double rounds to 1", change: replace(`"schemaVersion":1`, `"schemaVersion":1.00000000000000000001`)},
		{name: "an integer with 5000 digits", change: replace(`"schemaVersion":1`, `"schemaVersion":1`+strings.Repeat("0", 5000))},
		{name: "deep nesting", change: extra(`"extra":` + strings.Repeat("[", 200000) + strings.Repeat("]", 200000))},
		{name: "byte order mark", change: func(document string) string { return "\ufeff" + document }},
		{name: "second document", change: func(document string) string { return document + document }},
		{name: "text after the document", change: func(document string) string { return document + "x" }},
		{name: "NaN", change: extra(`"extra":NaN`)},
		{name: "invalid UTF-8", change: extra("\"extra\":\"\xff\"")},
		{name: "array around the document", change: func(document string) string { return "[" + document + "]" }},
		{name: "null", change: func(string) string { return "null" }},
		{name: "empty", change: func(string) string { return "" }},
		{name: "truncated", change: func(document string) string { return document[:len(document)-1] }},
		{name: "other version", change: replace(`"version":"1.2.3"`, `"version":"1.2.4"`),
			publisher: "install-runtime-release: provenance does not match the bundle"},
	}
	manifest := append([]row{
		{name: "other kind", change: replace(`"runtime"`, `"engine"`)},
		{name: "other system", change: replace(`"linux"`, `"plan9"`)},
		{name: "other architecture", change: replace(`"`+runtime.GOARCH+`"`, `"mips"`)},
		{name: "no rpc.min", change: replace(`"min":1,`, ``), publisherOnly: true},
		{name: "text rpc.max", change: replace(`"max":1`, `"max":"1"`), publisherOnly: true},
		{name: "true rpc.min", change: replace(`"min":1`, `"min":true`), publisherOnly: true},
		{name: "later rpc.min", change: replace(`"min":1`, `"min":2`), publisherOnly: true},
		{name: "rpc array", change: replace(`{"min":1,"max":1}`, `[1,1]`), publisherOnly: true},
		{name: "project state schema", change: replace(`"projectStateSchema":1`, `"projectStateSchema":2`), publisherOnly: true},
		{name: "credential schema", change: replace(`"credentialSchema":1`, `"credentialSchema":2`), publisherOnly: true},
		{name: "migration schema", change: replace(`"migrationSchema":1`, `"migrationSchema":2`), publisherOnly: true},
		{name: "config layout 0", change: replace(`"configLayout":5`, `"configLayout":0`), publisherOnly: true},
		{name: "fractional config layout", change: replace(`"configLayout":5`, `"configLayout":1.5`), publisherOnly: true},
		{name: "true config layout", change: replace(`"configLayout":5`, `"configLayout":true`), publisherOnly: true},
		{name: "version with a path", change: replace(`"version":"1.2.3"`, `"version":"../1.2.3"`)},
		{name: "version with a second line", change: replace(`"version":"1.2.3"`, `"version":"1.2.3\nnext"`)},
	}, document...)
	provenance := append([]row{
		{name: "other artifact", change: replace(`"artifact":"`, `"artifact":"x`)},
		{name: "other digest", change: replace(`"sha256":"`, `"sha256":"0`)},
		{name: "numeric digest", change: replace(`"sha256":"`, `"sha256":0,"was":"`)},
		{name: "other source repository", change: replace(`Dmitry-Borodin/Subyard`, `other/Subyard`)},
		{name: "other canonical repository", change: replace(`github.com/Subyard/Subyard`, `github.com/other/Subyard`)},
		{name: "empty source revision", change: replace(`"abc"`, `""`)},
		{name: "numeric source revision", change: replace(`"abc"`, `1`)},
	}, document...)
	check := func(kind string, rows []row, publish func(string), original, installerRefusal, publisherRefusal string) {
		for _, row := range rows {
			t.Run(kind+"/"+row.name, func(t *testing.T) {
				publish(row.change(original))
				want := installerRefusal
				if row.publisherOnly {
					want = installerAccepted
				}
				if output := assets.install(assets.directory); !strings.Contains(output, want) || strings.Contains(output, "Traceback") {
					t.Errorf("installer = %.600q, want %q", output, want)
				}
				want = publisherRefusal
				if row.publisher != "" {
					want = row.publisher
				}
				if output := assets.verify(assets.directory, "--check"); !strings.Contains(output, want) || strings.Contains(output, "Traceback") {
					t.Errorf("publisher = %.600q, want %q", output, want)
				}
			})
		}
	}
	check("manifest", manifest, func(changed string) { assets.publish(changed, assets.provenance) }, assets.manifest,
		"bootstrap-runtime: incompatible release manifest", "install-runtime-release: incompatible release manifest")
	check("provenance", provenance, func(changed string) { assets.publish(assets.manifest, changed) }, assets.provenance,
		"bootstrap-runtime: provenance does not match the bundle", "install-runtime-release: provenance does not match the bundle")
}

// The two scripts are separate downloads, so each carries its own copy.
func TestReleaseScriptsReadMetadataAlike(t *testing.T) {
	common := func(script string) string {
		content, err := os.ReadFile("../../../" + script)
		if err != nil {
			t.Fatal(err)
		}
		_, program, found := strings.Cut(string(content), "metadata_program <<'PY' || true\n")
		part, _, ended := strings.Cut(program, "# End of the common part.\n")
		if !found || !ended || !strings.Contains(part, "def matches_bundle(") {
			t.Fatalf("%s has no common part", script)
		}
		return part
	}
	if installer, publisher := common("dev/bootstrap-runtime.sh"), common("scripts/install-runtime-release.sh"); installer != publisher {
		t.Fatalf("the common parts differ:\n%s\nand\n%s", installer, publisher)
	}
}
