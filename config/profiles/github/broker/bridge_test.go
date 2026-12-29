package githubbroker

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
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

func TestBypassesProxy(t *testing.T) {
	for value, want := range map[string]bool{"*": true, "github.com": true, ".github.com": true, "a, GitHub.com": true, "com": true, "localhost,api.github.com": false, "hub.com": false, "": false} {
		if got := bypassesProxy(value); got != want {
			t.Errorf("bypassesProxy(%q) = %v", value, got)
		}
	}
}
