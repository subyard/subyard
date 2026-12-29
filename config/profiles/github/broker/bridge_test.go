package githubbroker

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestProxyClientNeverTakesATokenFromAnotherBroker(t *testing.T) {
	var asked []string
	old := brokerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/status" { // what 0.44.0 answers
			_, _ = io.WriteString(w, `{"configured":true,"protocol":1,"executable_sha256":"`+strings.Repeat("a", 64)+`"}`)
			return
		}
		_, _ = w.Write(tokenResponse(t, "must-not-arrive"))
	}))
	for _, command := range [][]string{{"run", "--", "sh", "-c", "echo started"}, {"run", "--repo", "owner/repo", "--", "sh", "-c", "echo started"}} {
		var stdout, stderr strings.Builder
		code := RunClient(t.Context(), append([]string{"--proxy", "--socket", old}, command...), strings.NewReader(""), &stdout, &stderr)
		if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "run yard migrate on the owner host") {
			t.Fatalf("old broker: %d %q %q", code, stdout.String(), stderr.String())
		}
	}
	bridge, err := startGitBridge(Client{SocketPath: old}, "owner/repo", true)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.close()
	request, _ := http.NewRequest("GET", bridge.target()+"/info/refs?service=git-upload-pack", nil)
	request.Header.Set("Proxy-Authorization", bridge.authorization())
	response, err := (&http.Client{Transport: &http.Transport{}}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 502 || !strings.Contains(string(body), "yard migrate") {
		t.Fatalf("bridge to an old broker = %d %q", response.StatusCode, body)
	}
	for _, line := range asked {
		if line != "GET /status" && line != "GET /owner/repo.git/info/refs" {
			t.Fatalf("the client asked for %s", line)
		}
	}
}

func TestTokenClientIsRefusedByAProxyBroker(t *testing.T) {
	fixture := newProxyFixture(t)
	var stdout, stderr strings.Builder
	code := RunClient(t.Context(), []string{"--socket", fixture.socket, "run", "--repo", "owner/repo", "--", "true"}, strings.NewReader(""), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "run yard migrate") || fixture.minted() != 0 {
		t.Fatalf("token client = %d %q", code, stderr.String())
	}
	if access := (Client{SocketPath: fixture.socket}).gitAccess(t.Context(), "owner/repo", "read"); access.State != "unavailable" || access.Token != nil {
		t.Fatalf("token Git helper = %+v", access.State)
	}
}

func TestGitBridgeServesOnlyItsOwnCommand(t *testing.T) {
	fixture := newProxyFixture(t)
	client := Client{SocketPath: fixture.socket}
	bridge, err := startGitBridge(client, "owner/repo", false)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.close()
	ask := func(path, authorization string) int {
		request, _ := http.NewRequest("GET", "http://"+bridge.address+path, nil)
		request.Header.Set("Proxy-Authorization", authorization)
		response, err := (&http.Client{Transport: &http.Transport{}}).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	const refs = "/info/refs?service=git-upload-pack"
	for _, test := range []struct {
		path, authorization string
		want                int
	}{{"/owner/repo.git" + refs, bridge.authorization(), 200}, {"/owner/repo.git" + refs, "", 407}, {"/owner/repo.git" + refs, "Basic x", 407}, {"/owner/other.git" + refs, bridge.authorization(), 403}} {
		if got := ask(test.path, test.authorization); got != test.want {
			t.Errorf("%s = %d, want %d", test.path, got, test.want)
		}
	}
}

func TestGhConfigIsPrivateAndDoesNotPileUp(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	first, removeFirst, err := ghConfig("/socket")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(first); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("directory = %v %v", info, err)
	}
	killed := filepath.Join(filepath.Dir(first), "gh-killed")
	if err := os.MkdirAll(killed, 0o700); err != nil {
		t.Fatal(err)
	}
	second, removeSecond, err := ghConfig("/socket")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(killed); !os.IsNotExist(err) {
		t.Fatal("the directory of a killed command stayed")
	}
	if _, err := os.Stat(filepath.Join(first, "config.yml")); err != nil {
		t.Fatal("the directory of a running command was removed")
	}
	removeFirst()
	removeSecond()
	if left, _ := filepath.Glob(filepath.Dir(second) + "/*"); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
}

func TestInterruptedCommandRemovesItsGhConfig(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	fixture := newProxyFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(time.Second, cancel)
	var stdout, stderr strings.Builder
	code := RunClient(ctx, []string{"--proxy", "--socket", fixture.socket, "run", "--repo", "owner/repo", "--", "sh", "-c", `test -f "$GH_CONFIG_DIR/config.yml" && echo ready; exec sleep 30`}, strings.NewReader(""), &stdout, &stderr)
	if left, _ := filepath.Glob(cache + "/subyard-github/gh-*"); code != 124 || stdout.String() != "ready\n" || len(left) != 0 {
		t.Fatalf("interrupted run = %d %q left %v %s", code, stdout.String(), left, stderr.String())
	}
}

func TestDirectGitHubKeepsTheUsersEntries(t *testing.T) {
	for _, test := range []struct{ given, lower, upper string }{
		{"", "github.com", "github.com"},
		{"NO_PROXY=intern.test, 10.0.0.0/8", "intern.test, 10.0.0.0/8,github.com", "intern.test, 10.0.0.0/8,github.com"},
		{"no_proxy=a NO_PROXY=b", "a,github.com", "b,github.com"},
		{"no_proxy=*", "*", "*"},
	} {
		var environment []string
		if strings.HasPrefix(test.given, "no_proxy=a") {
			environment = strings.Fields(test.given)
		} else if test.given != "" {
			environment = []string{test.given}
		}
		got := directGitHub(append(environment, "HTTPS_PROXY=http://proxy.test"))
		for _, want := range []string{"no_proxy=" + test.lower, "NO_PROXY=" + test.upper, "HTTPS_PROXY=http://proxy.test"} {
			if !slices.Contains(got, want) {
				t.Errorf("%q = %q, want %q", test.given, got, want)
			}
		}
	}
}

func TestGhConfigReadsItsDirectoryLiterally(t *testing.T) {
	root := t.TempDir()
	foreign := filepath.Join(root, "cache1/subyard-github/gh-other")
	cache := filepath.Join(root, "cache[1]")
	kept := filepath.Join(root, "kept")
	base := filepath.Join(cache, "subyard-github")
	for _, directory := range []string{foreign, kept, filepath.Join(base, "notes"), filepath.Join(base, "gh-stale")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(kept, filepath.Join(base, "gh-link")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", cache)
	_, remove, err := ghConfig("/socket")
	if err != nil {
		t.Fatal(err)
	}
	defer remove()
	for path, stays := range map[string]bool{foreign: true, kept: true, filepath.Join(base, "notes"): true, filepath.Join(base, "gh-link"): true, filepath.Join(base, "gh-stale"): false} {
		if _, err := os.Lstat(path); (err == nil) != stays {
			t.Errorf("%s: stays=%v, want %v", path, err == nil, stays)
		}
	}
}

func TestGhConfigNamesPathAndCause(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(cache, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", cache)
	fixture := newProxyFixture(t)
	run := func(arguments ...string) (int, string) {
		var stdout, stderr strings.Builder
		code := RunClient(t.Context(), append([]string{"--proxy", "--socket", fixture.socket, "run", "--"}, arguments...), strings.NewReader(""), &stdout, &stderr)
		return code, stderr.String()
	}
	if code, text := run("true"); code != 1 || !strings.Contains(text, cache) || !strings.Contains(text, "not a directory") {
		t.Fatalf("run = %d %q", code, text)
	}
	if code, text := run("git", "--version"); code != 0 {
		t.Fatalf("Git alone needs no gh configuration: %d %q", code, text)
	}
}
