package githubbroker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: the CVE concerns Go before 1.6.3
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Subyard/Subyard/internal/testkit"
)

// nativeYard runs the installed gh and git against the fake GitHub with a
// scratch HOME. Every way around the broker ends at a closed loopback port.
type nativeYard struct {
	*proxyFixture
	t           *testing.T
	home, work  string
	client      string // subyard-github as the wrapper of a proxy yard runs it
	environment []string
	pushes      atomic.Int32
	loseReply   atomic.Bool // of GitHub to the broker
	loseAnswer  atomic.Bool // of the broker to the yard
}

func newNativeYard(t *testing.T) *nativeYard {
	t.Helper()
	root := testkit.SocketDir(t) // the broker socket below it needs a short path
	yard := &nativeYard{proxyFixture: newProxyFixture(t), t: t, home: filepath.Join(root, "home"), work: filepath.Join(root, "work")}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(yard.home, defaultSocketSuffix)
	for _, directory := range []string{filepath.Dir(socket), yard.work, filepath.Join(root, "bin"), filepath.Join(root, "srv/owner")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(brokerServer(t, http.HandlerFunc(yard.broker)), socket); err != nil {
		t.Fatal(err)
	}
	yard.client = filepath.Join(root, "bin/subyard-github")
	testkit.WriteFile(t, yard.client, []byte("#!/bin/sh\nexec "+executable+" _github-client --proxy \"$@\"\n"), 0o755)
	testkit.WriteFile(t, filepath.Join(root, "bin/git-remote-subyard-github"), []byte("#!/bin/sh\nexec "+executable+" _github-git-remote --proxy \"$@\"\n"), 0o755)
	testkit.WriteFile(t, filepath.Join(root, "bin/ssh-original"), []byte("#!/bin/sh\necho used >>"+root+"/ssh.log\n[ ! -e "+root+"/ssh-denied ] || exit 9\neval \"set -- $(printf %s \"$*\" | sed 's/.*git-/git-/')\"\nexec \"$1\" "+root+"/srv/owner/repo.git\n"), 0o755)
	yard.configure("")
	closed := "http://127.0.0.1:1"
	yard.environment = []string{"PATH=" + root + "/bin:" + os.Getenv("PATH"), "HOME=" + yard.home, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LANG=C.UTF-8",
		"HTTPS_PROXY=" + closed, "HTTP_PROXY=" + closed, "https_proxy=" + closed, "http_proxy=" + closed, "ALL_PROXY=" + closed, "GH_NO_UPDATE_NOTIFIER=1", "GH_PROMPT_DISABLED=1",
		"GIT_SSH_COMMAND=" + root + "/bin/ssh-original", "GIT_SSH_VARIANT=ssh",
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.invalid", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.invalid"}
	bare := filepath.Join(root, "srv/owner/repo.git")
	yard.ok("git", "init", "-q", "--bare", "-b", "main", bare)
	for _, setting := range []string{"http.receivepack", "receive.advertisePushOptions"} {
		yard.ok("git", "-C", bare, "config", setting, "true")
	}
	testkit.WriteFile(t, filepath.Join(bare, "hooks/update"), []byte("#!/bin/sh\ncase $1 in */protected) exit 1;; esac\n"), 0o755)
	seed := filepath.Join(root, "seed")
	yard.ok("git", "init", "-q", "-b", "main", seed)
	yard.ok("git", "-C", seed, "commit", "-q", "--allow-empty", "-m", "first")
	yard.ok("git", "-C", seed, "push", "-q", bare, "main")
	backend := &cgi.Handler{Path: "/usr/bin/git", Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + filepath.Join(root, "srv"), "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=x"}, Stderr: io.Discard}
	api := yard.answer
	yard.serve(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "github.com" {
			api(w, r)
			return
		}
		body, err := io.ReadAll(r.Body) // CGI needs a length
		if err != nil {
			return
		}
		r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
		if strings.HasSuffix(r.URL.Path, "/git-receive-pack") && len(body) > 4 {
			yard.pushes.Add(1)
			if yard.loseReply.Load() {
				backend.ServeHTTP(discardResponse{http.Header{}}, r)
				panic(http.ErrAbortHandler)
			}
		}
		backend.ServeHTTP(w, r)
	})
	return yard
}

type discardResponse struct{ header http.Header }

func (w discardResponse) Header() http.Header       { return w.header }
func (discardResponse) Write(p []byte) (int, error) { return len(p), nil }
func (discardResponse) WriteHeader(int)             {}

func (discardResponse) Flush()                           {}
func (discardResponse) SetReadDeadline(time.Time) error  { return nil }
func (discardResponse) SetWriteDeadline(time.Time) error { return nil }

func (yard *nativeYard) broker(w http.ResponseWriter, r *http.Request) {
	if yard.loseAnswer.Load() && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
		yard.proxy.ServeHTTP(discardResponse{http.Header{}}, r)
		panic(http.ErrAbortHandler)
	}
	yard.proxy.ServeHTTP(w, r)
}

// configure writes the user's Git settings; GitHub's own names never resolve.
func (yard *nativeYard) configure(settings string) {
	testkit.WriteFile(yard.t, filepath.Join(yard.home, ".gitconfig"),
		[]byte("[http]\n\tcurloptResolve = github.com:80:127.0.0.1\n\tcurloptResolve = github.com:443:127.0.0.1\n"+settings+"\n"), 0o600)
}

const routerSettings = `[protocol "subyard-github"]
	allow = always
[url "subyard-github::https://github.com/"]
	insteadOf = https://github.com/
[url "subyard-github::git@github.com:"]
	insteadOf = git@github.com:
[url "subyard-github::ssh://git@github.com/"]
	insteadOf = ssh://git@github.com/
[subyard]
	githubGitMode = `

func (yard *nativeYard) run(name string, args ...string) (string, int) {
	yard.t.Helper()
	ctx, cancel := context.WithTimeout(yard.t.Context(), time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	if name == "subyard-github" {
		command.Path, command.Err = yard.client, nil
	}
	command.Dir, command.Env, command.WaitDelay = yard.work, yard.environment, time.Second
	output, _ := command.CombinedOutput()
	if ctx.Err() != nil {
		yard.t.Fatalf("%s %v timed out: %s", name, args, output)
	}
	if strings.Contains(string(output), "ghs_") {
		yard.t.Fatalf("%s %v printed a token", name, args)
	}
	return string(output), command.ProcessState.ExitCode()
}

func (yard *nativeYard) ok(name string, args ...string) string {
	yard.t.Helper()
	output, code := yard.run(name, args...)
	if code != 0 {
		yard.t.Fatalf("%s %v = %d: %s", name, args, code, output)
	}
	return output
}

func (yard *nativeYard) ref(name string) string {
	output, _ := yard.run("git", "-C", filepath.Join(yard.work, "../srv/owner/repo.git"), "rev-parse", "-q", "--verify", name)
	return strings.TrimSpace(output)
}

func TestNativeGitThroughTheWrapper(t *testing.T) {
	yard := newNativeYard(t)
	git := func(args ...string) []string {
		return append([]string{"run", "--", "git", "-C", yard.work + "/clone"}, args...)
	}
	yard.ok("subyard-github", "run", "--", "git", "clone", "-q", "https://github.com/owner/repo.git", yard.work+"/clone")
	if origin := yard.ok("git", "-C", yard.work+"/clone", "config", "remote.origin.url"); strings.TrimSpace(origin) != "https://github.com/owner/repo.git" {
		t.Fatalf("saved remote = %q", origin)
	}
	testkit.WriteFile(t, yard.work+"/clone/data", bytes.Repeat([]byte("0123456789abcdef"), 200<<10), 0o600)
	yard.ok("git", "-C", yard.work+"/clone", "add", "data")
	yard.ok("git", "-C", yard.work+"/clone", "-c", "core.compression=0", "commit", "-qm", "large")
	yard.ok("subyard-github", git("push", "-q", "-o", "ci.skip", "origin", "main")...)
	if head := strings.TrimSpace(yard.ok("git", "-C", yard.work+"/clone", "rev-parse", "HEAD")); yard.ref("main") != head {
		t.Fatal("push did not arrive")
	}
	if output, code := yard.run("subyard-github", git("push", "--atomic", "origin", "main:refs/heads/one", "main:refs/heads/protected")...); code == 0 || yard.ref("refs/heads/one") != "" {
		t.Fatalf("atomic push = %d %s", code, output)
	}
	yard.ok("git", "-C", yard.work+"/clone", "commit", "-q", "--amend", "-m", "again")
	if _, code := yard.run("subyard-github", git("push", "--force-with-lease=main:"+strings.Repeat("0", 39)+"1", "origin", "main")...); code == 0 {
		t.Fatal("stale lease was accepted")
	}
	yard.ok("subyard-github", git("push", "-q", "--force-with-lease", "origin", "main")...)

	// A second login of the user stays out, and a proxy exception for GitHub does not skip the broker.
	yard.configure("[credential]\n\thelper = \"!f() { echo username=u; echo password=user-secret; }; f\"\n[http \"https://github.com/\"]\n\textraHeader = Authorization: Basic user\n")
	yard.environment = append(yard.environment, "no_proxy=localhost,github.com", "NO_PROXY=*")
	yard.ok("subyard-github", git("fetch", "-q", "origin")...)

	yard.set(func() { yard.installed = func(string) bool { return false }; yard.now = yard.now.Add(2 * time.Hour) })
	if output, code := yard.run("subyard-github", git("fetch", "origin")...); code == 0 || !strings.Contains(output, "GitHub App is not installed") {
		t.Fatalf("missing installation = %d %s", code, output)
	}
	for _, request := range yard.requests() {
		if user, _, _ := request.BasicAuth(); request.Header.Get("Authorization") != "" && user != "x-access-token" {
			t.Fatal("a foreign identity reached GitHub")
		}
	}
}

func TestNativeGitReadsPublicRepositoriesWithoutTheApp(t *testing.T) {
	yard := newNativeYard(t)
	const public, private = "https://github.com/owner/public.git", "https://github.com/owner/repo.git"
	bare := filepath.Join(yard.work, "../srv/owner")
	yard.ok("git", "clone", "-q", "--bare", bare+"/repo.git", bare+"/public.git")
	yard.ok("git", "-C", bare+"/public.git", "config", "http.receivepack", "true")
	yard.set(func() {
		yard.public = "owner/public"
		yard.installed = func(repository string) bool { return repository == "owner/repo" }
	})
	run := func(args ...string) (string, int) {
		return yard.run("subyard-github", append([]string{"run", "--", "git"}, args...)...)
	}
	for _, settings := range []string{"", routerSettings + "broker-first"} { // the second takes the remote helper
		yard.configure(settings)
		clone := fmt.Sprintf("%s/clone%d", yard.work, len(settings))
		for _, args := range [][]string{{"ls-remote", public}, {"clone", "-q", private, clone}, {"-C", clone, "remote", "add", "upstream", public},
			{"-C", clone, "fetch", "-q", "--all"}, {"-C", clone, "submodule", "add", "-q", public, "module"}} {
			if output, code := run(args...); code != 0 {
				t.Fatalf("%v = %d %s", args, code, output)
			}
		}
		if output, code := run("-C", clone, "push", "upstream", "main:refs/heads/new"); code == 0 || !strings.Contains(output, "GitHub App is not installed") {
			t.Fatalf("push = %d %s", code, output)
		}
		// The repository is private, or its name is wrong.
		if output, code := run("ls-remote", "https://github.com/owner/secret.git"); code == 0 || !strings.Contains(output, "GitHub App is not installed") || strings.Contains(output, "Username") {
			t.Fatalf("private repository = %d %s", code, output)
		}
	}
	for _, request := range yard.requests() {
		if _, _, token := request.BasicAuth(); token != strings.HasPrefix(request.URL.Path, "/owner/repo.git/") {
			t.Fatalf("%s: token sent=%v", request.URL.Path, token)
		}
	}
	// Ordinary Git still asks for a verdict and takes the user's own access.
	before := len(yard.requests())
	if output, _ := yard.run("git", "ls-remote", public); !strings.Contains(output, "has no repository access; using original authentication") || len(yard.requests()) != before {
		t.Fatalf("broker-first = %s", output)
	}
}

// Profiles that clone the user's sources allow no http; the helper's own way to
// the broker is no protocol of the source.
func TestNativeGitHelperNeedsNoHTTPPermission(t *testing.T) {
	yard := newNativeYard(t)
	yard.environment = append(yard.environment, "GIT_ALLOW_PROTOCOL=https:ssh:file:subyard-github")
	yard.configure(routerSettings + "broker-first")
	if output := yard.ok("git", "clone", "-q", "https://github.com/owner/repo.git", yard.work+"/clone"); output != "" {
		t.Fatalf("clone: %s", output)
	}
	if output, code := yard.run("git", "ls-remote", "http://127.0.0.1:1/owner/repo.git"); code == 0 || !strings.Contains(output, "'http' not allowed") {
		t.Fatalf("http to another host = %d %s", code, output)
	}
}

func TestNativeGitObjectFormats(t *testing.T) {
	yard := newNativeYard(t)
	for _, format := range []string{"sha1", "sha256"} {
		for route, prefix := range map[string][]string{"run": {"subyard-github", "run", "--", "git"}, "helper": {"git"}} {
			t.Run(format+"/"+route, func(t *testing.T) {
				if route == "helper" {
					yard.configure(routerSettings + "broker-first")
				} else {
					yard.configure("")
				}
				git := func(args ...string) string {
					t.Helper()
					args = append(prefix[1:len(prefix):len(prefix)], args...)
					output, code := yard.run(prefix[0], args...)
					if code != 0 || strings.Contains(output, "subyard-github:") {
						t.Fatalf("%v = %d: %s", args, code, output)
					}
					return output
				}
				name := format + "-" + route
				url, bare := "https://github.com/owner/"+name+".git", filepath.Join(yard.work, "../srv/owner", name+".git")
				clone, second, partial := yard.work+"/"+name, yard.work+"/"+name+"-second", yard.work+"/"+name+"-partial"
				git("init", "-q", "--bare", "-b", "main", "--object-format="+format, bare)
				for _, setting := range []string{"http.receivepack", "uploadpack.allowFilter", "uploadpack.allowReachableSHA1InWant"} {
					git("-C", bare, "config", setting, "true")
				}
				before := len(yard.requests())
				git("clone", "-q", url, clone) // still empty
				if got := git("-C", clone, "rev-parse", "--show-object-format"); got != format+"\n" {
					t.Fatalf("format of an empty clone = %q", got)
				}
				change := func(content string) string {
					testkit.WriteFile(t, clone+"/file", []byte(content), 0o600)
					git("-C", clone, "add", "file")
					git("-C", clone, "commit", "-qm", content)
					git("-C", clone, "push", "-q", "origin", "HEAD:refs/heads/main")
					return git("-C", clone, "rev-parse", "HEAD")
				}
				change("one")
				git("clone", "-q", url, second)
				head := change("two")
				git("-C", second, "fetch", "-q", "origin")
				if got := git("-C", second, "rev-parse", "origin/main"); got != head {
					t.Fatalf("fetched %q, want %q", got, head)
				}
				git("clone", "-q", "--no-checkout", "--filter=blob:none", url, partial)
				missing := func() bool {
					return strings.Contains(git("-C", partial, "rev-list", "--objects", "--missing=print", "-1", "HEAD"), "?")
				}
				if !missing() {
					t.Fatal("the partial clone is complete")
				}
				if got := git("-C", partial, "show", "HEAD:file"); got != "two" || missing() {
					t.Fatalf("the missing object was not loaded: %q", got)
				}
				if len(yard.requests()) == before {
					t.Fatal("Git did not use the broker")
				}
			})
		}
	}
}

func TestNativeGitRouterKeepsItsIdentityOrder(t *testing.T) {
	yard := newNativeYard(t)
	root := filepath.Dir(yard.work)
	const https, ssh = "https://github.com/owner/repo.git", "git@github.com:owner/repo.git"
	sshUsed := func() bool {
		_, err := os.Stat(root + "/ssh.log")
		_ = os.Remove(root + "/ssh.log")
		return err == nil
	}
	denySSH := func(deny bool) {
		if deny {
			testkit.WriteFile(t, root+"/ssh-denied", nil, 0o600)
		} else {
			_ = os.Remove(root + "/ssh-denied")
		}
	}
	yard.configure(routerSettings + "broker-first")
	yard.ok("git", "clone", "-q", https, yard.work+"/clone")
	yard.ok("git", "ls-remote", ssh)
	if sshUsed() || len(yard.requests()) == 0 {
		t.Fatal("broker-first did not use the broker")
	}
	yard.set(func() { yard.contents = "read"; yard.now = yard.now.Add(2 * time.Hour) })
	output := yard.ok("git", "-C", yard.work+"/clone", "push", ssh, "main:refs/heads/fallback")
	if !sshUsed() || yard.pushes.Load() != 0 || !strings.Contains(output, "permissions are insufficient; using original") {
		t.Fatalf("broker-first without write access: %s", output)
	}
	denySSH(true)
	output, code := yard.run("git", "-C", yard.work+"/clone", "push", ssh, "main:refs/heads/fallback2")
	if code == 0 || strings.Count(output, "subyard-github: ") != 2 || !strings.HasSuffix(output, "subyard-github: Git ref discovery failed\n") {
		t.Fatalf("a failure of the original access repeats the broker's refusal: %d %s", code, output)
	}
	denySSH(false)
	yard.set(func() { yard.contents = "write" })

	yard.configure(routerSettings + "broker-last")
	before := len(yard.requests())
	yard.ok("git", "ls-remote", ssh)
	if !sshUsed() || len(yard.requests()) != before {
		t.Fatal("broker-last asked the broker although the original access works")
	}
	denySSH(true)
	yard.ok("git", "-C", yard.work+"/clone", "push", ssh, "main:refs/heads/last")
	if yard.pushes.Load() != 1 || yard.ref("refs/heads/last") == "" {
		t.Fatal("broker-last did not push through the broker")
	}

	// Explicit access never falls back, also with the router installed.
	denySSH(false)
	sshUsed()
	yard.configure(routerSettings + "broker-first")
	yard.ok("subyard-github", "run", "--", "git", "ls-remote", https)
	yard.set(func() { yard.installed = func(string) bool { return false }; yard.now = yard.now.Add(2 * time.Hour) })
	if output, code := yard.run("subyard-github", "run", "--", "git", "ls-remote", https); code == 0 || sshUsed() || !strings.Contains(output, "GitHub App is not installed") {
		t.Fatalf("explicit access = %d %s", code, output)
	}
}

func TestNativeGitRouterIgnoresForeignSettings(t *testing.T) {
	yard := newNativeYard(t)
	testkit.WriteFile(t, yard.home+"/.netrc", []byte("machine 127.0.0.1 login u password user-secret\n"), 0o600)
	closed := "http://127.0.0.1:1"
	yard.configure(routerSettings + "broker-first\n[http]\n\tproxy = " + closed + "\n\textraHeader = Authorization: Basic user\n\tproactiveAuth = basic\n\tversion = HTTP/2\n[http \"http://127.0.0.1/\"]\n\tproxy = " + closed +
		"\n\textraHeader = X-User: 1\n[remote \"origin\"]\n\turl = https://github.com/owner/repo.git\n\tproxy = " + closed + "\n[credential]\n\thelper = \"!f() { echo username=u; echo password=user-secret; }; f\"\n")
	yard.environment = append(yard.environment, "GIT_TRACE_CURL=1", "GIT_TRACE_REDACT=0", "GIT_ASKPASS=/bin/false", "GIT_CONFIG_PARAMETERS='http.extraheader=X-Late: 1'")
	yard.ok("git", "init", "-q", yard.work+"/repo")
	if output := yard.ok("git", "-C", yard.work+"/repo", "ls-remote", "origin", "main"); strings.Contains(output, "using original") || strings.Contains(output, "Authorization") {
		t.Fatalf("ls-remote: %s", output)
	}
	for _, request := range yard.requests() {
		if user, _, _ := request.BasicAuth(); user != "x-access-token" || request.Header.Get("X-User")+request.Header.Get("X-Late")+request.Header.Get("Proxy-Authorization") != "" {
			t.Fatal("a user setting reached GitHub")
		}
	}
}

func TestNativeGitNeverSendsAPushTwice(t *testing.T) {
	yard := newNativeYard(t)
	yard.ok("subyard-github", "run", "--", "git", "clone", "-q", "https://github.com/owner/repo.git", yard.work+"/clone")
	pushes := int32(0)
	for name, lose := range map[string]*atomic.Bool{"github": &yard.loseReply, "broker": &yard.loseAnswer} {
		lose.Store(true)
		for index, router := range []string{"", routerSettings + "broker-first", routerSettings + "broker-last"} {
			yard.configure(router)
			branch := fmt.Sprintf("refs/heads/%s%d", name, index)
			arguments := []string{"git", "-C", yard.work + "/clone", "push", "https://github.com/owner/repo.git", "main:" + branch}
			if index == 0 {
				arguments = append([]string{"subyard-github", "run", "--"}, arguments...)
			}
			output, code := yard.run(arguments[0], arguments[1:]...)
			pushes++
			if code == 0 || yard.pushes.Load() != pushes || yard.ref(branch) == "" || !strings.Contains(output, "502") {
				t.Fatalf("lost reply of %s, %d: exit=%d pushes=%d of %d %s", name, index, code, yard.pushes.Load(), pushes, output)
			}
			// Ours says whether the push may have arrived.
			if !strings.Contains(output, "subyard-github: ") || !strings.Contains(output, "check the result on GitHub") {
				t.Fatalf("lost reply of %s, %d: no explanation: %s", name, index, output)
			}
		}
		lose.Store(false)
	}
}

func TestNativeGitLeavesNoTraceOfTheBridge(t *testing.T) {
	yard := newNativeYard(t)
	clone, events := yard.work+"/clone", yard.work+"/events"
	yard.configure("[credential]\n\thelper = store\n[trace2]\n\tconfigParams = *\n")
	ordinary := yard.environment
	// With redaction off, Git behaves like a version that has none.
	yard.environment = append(yard.environment, "GIT_TRACE2_EVENT="+events, "GIT_TRACE2_CONFIG_PARAMS=*", "GIT_TRACE2_ENV_VARS=GIT_CONFIG_VALUE_1", "GIT_TRACE2_REDACT=0",
		"GIT_TRACE_REDACT=0", "GIT_TRACE_CURL="+yard.work+"/curl")
	yard.ok("subyard-github", "run", "--", "git", "clone", "-q", "https://github.com/owner/repo.git", clone)
	if origin := yard.ok("git", "-C", clone, "config", "remote.origin.url"); origin != "https://github.com/owner/repo.git\n" {
		t.Fatalf("saved remote = %q", origin)
	}
	yard.ok("git", "-C", clone, "commit", "-q", "--allow-empty", "-m", "remote")
	yard.ok("subyard-github", "run", "--", "git", "-C", clone, "push", "-q", "origin", "HEAD:refs/heads/topic")
	yard.ok("git", "-C", clone, "reset", "-q", "--hard", "HEAD~1")
	yard.ok("subyard-github", "run", "--", "git", "-C", clone, "pull", "-q", "--no-ff", "--no-edit", "origin", "topic")
	if subject := yard.ok("git", "-C", clone, "log", "-1", "--format=%s"); !strings.HasPrefix(subject, "Merge branch 'topic' of http") || !strings.Contains(subject, "://github.com/owner/repo") {
		t.Fatalf("merge subject = %q", subject)
	}
	// The router's helper reads the trace settings of the user's own configuration.
	yard.environment = ordinary
	yard.configure(routerSettings + "broker-first\n[trace2]\n\teventTarget = " + yard.work + "/helper\n\tconfigParams = *\n\tenvVars = GIT_CONFIG_PARAMETERS\n")
	yard.ok("git", "-C", clone, "fetch", "-q", "origin")
	for _, name := range []string{"events", "curl", "helper"} {
		trace, err := os.ReadFile(yard.work + "/" + name)
		// The second is the start of the password in a Basic header.
		if err != nil || len(trace) == 0 || bytes.Contains(trace, []byte("subyard:")) || bytes.Contains(trace, []byte("c3VieWFyZD")) {
			t.Errorf("trace %q of %d bytes holds the bridge's password or is missing: %v", name, len(trace), err)
		}
	}
	if saved, err := os.ReadFile(yard.home + "/.git-credentials"); err == nil && len(saved) != 0 {
		t.Fatal("Git saved the bridge's password")
	}
}

func TestNativeGitNestedRun(t *testing.T) {
	yard := newNativeYard(t)
	const list = "git ls-remote https://github.com/owner/repo.git main"
	output := yard.ok("subyard-github", "run", "--", "sh", "-ec", list+"; "+yard.client+" run -- "+list+"; "+list)
	if strings.Count(output, "refs/heads/main") != 3 {
		t.Fatalf("nested run: %s", output)
	}
}

// The user's rewrites matter only for a command that uses them.
func TestNativeGitUnusedRewritesDoNotDisturb(t *testing.T) {
	yard := newNativeYard(t)
	clone := yard.work + "/clone"
	yard.ok("subyard-github", "run", "--", "git", "clone", "-q", "https://github.com/owner/repo.git", clone)
	yard.ok("git", "-C", clone, "remote", "set-url", "origin", "git@github.com:owner/repo.git")
	yard.ok("git", "-C", clone, "remote", "set-url", "--push", "origin", "https://user@github.com/owner/repo.git")
	yard.configure("[url \"https://github.com/\"]\n\tinsteadOf = gh:\n\tpushInsteadOf = git@github.com:\n")
	for _, arguments := range [][]string{{"fetch", "origin"}, {"submodule", "status"}, {"pull", ".", "main"}, {"fetch", "https://github.com/owner/repo.git", "main"}} {
		if output := yard.ok("subyard-github", append([]string{"run", "--", "git", "-C", clone}, arguments...)...); strings.Contains(output, "subyard-github:") {
			t.Errorf("%v: %s", arguments, output)
		}
	}
}

func TestNativeGitCannotLeaveTheBroker(t *testing.T) {
	yard := newNativeYard(t)
	var strays atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		strays.Add(1)
		http.Error(w, "trap", http.StatusBadGateway)
	}))
	defer trap.Close()
	clone := yard.work + "/clone"
	proxies := fmt.Sprintf("[http]\n\tproxy = %[1]s\n[http \"https://github.com/\"]\n\tproxy = %[1]s\n[http \"http://*.com/\"]\n\tproxy = %[1]s\n", trap.URL)
	yard.configure(proxies)
	yard.environment = append(yard.environment, "HTTP_PROXY="+trap.URL, "http_proxy="+trap.URL, "HTTPS_PROXY="+trap.URL, "https_proxy="+trap.URL, "ALL_PROXY="+trap.URL,
		"no_proxy=localhost,.github.com", "NO_PROXY=*", "GIT_HTTP_PROXY_AUTHMETHOD=ntlm")
	yard.ok("subyard-github", "run", "--", "git", "clone", "-q", "https://github.com/owner/repo.git", clone)
	yard.ok("subyard-github", "run", "--", "git", "-C", clone, "push", "-q", "origin", "main:refs/heads/proxied")

	before := len(yard.requests())
	const toHTTPS = "[url \"https://github.com/\"]\n\tinsteadOf = git@github.com:\n\tinsteadOf = gh:\n"
	for _, test := range []struct {
		settings  string
		arguments []string
	}{
		{toHTTPS, []string{"clone", "git@github.com:owner/repo.git", yard.work + "/a"}},
		{toHTTPS, []string{"ls-remote", "gh:owner/repo"}},
		{"", []string{"clone", "https://user:user-secret@github.com/owner/repo.git", yard.work + "/b"}},
		{"[url \"https://user:user-secret@github.com/\"]\n\tpushInsteadOf = https://github.com/\n", []string{"-C", clone, "push", "origin", "main:refs/heads/escaped"}},
	} {
		yard.configure(proxies + test.settings)
		output, code := yard.run("subyard-github", append([]string{"run", "--", "git"}, test.arguments...)...)
		if code == 0 || strings.Count(output, "subyard-github: "+bridgePassed+"\n") != 1 || strings.Contains(output, "user-secret") || strings.Contains(output, "subyard:") {
			t.Errorf("%v = %d %s", test.arguments, code, output)
		}
	}
	if len(yard.requests()) != before || strays.Load() != 0 {
		t.Fatalf("%d requests reached GitHub and %d another proxy", len(yard.requests())-before, strays.Load())
	}
}

func TestNativeGh(t *testing.T) {
	if _, err := exec.LookPath("gh"); err != nil {
		t.Skip("gh is not installed")
	}
	yard := newNativeYard(t)
	const repo = "/repos/owner/repo"
	large := bytes.Repeat([]byte("0123456789abcdef"), 512<<10)
	var polls atomic.Int32
	var uploaded atomic.Int64
	run := `{"id":5,"name":"ci","status":%q,"conclusion":%q,"workflow_id":3,"event":"push","head_branch":"main","created_at":"2026-12-28T00:00:00Z","updated_at":"2026-12-28T00:00:00Z","jobs_url":"https://api.github.com` + repo + `/actions/runs/5/jobs","html_url":"https://github.com/owner/repo/actions/runs/5","repository":{"name":"repo","owner":{"login":"owner"}}}`
	git := yard.answer
	yard.serve(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "github.com" {
			git(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		asset := `{"id":7,"name":"big","state":"uploaded","size":1,"url":"https://api.github.com` + repo + `/releases/assets/7"}`
		switch path := r.URL.Path; {
		case r.Host == "cdn.test":
			_, _ = w.Write(large)
		case r.Host == "codeload.github.com":
			name := "legacy-name.zip"
			if r.RequestURI == "/owner/repo/zip/refs/tags/legacy.v1%2Fa?token=SIGNED" {
				name = "repo-1.zip"
			}
			w.Header().Set("Content-Disposition", "attachment; filename="+name)
			_, _ = io.WriteString(w, name)
		case strings.HasPrefix(path, repo+"/zipball/"):
			http.Redirect(w, r, "https://codeload.github.com/owner/repo/legacy.zip/refs/tags/legacy.v1%2Fa?token=SIGNED", http.StatusFound)
		case r.Host == "uploads.github.com":
			count, _ := io.Copy(io.Discard, r.Body)
			uploaded.Store(count)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, asset)
		case path == repo:
			_, _ = io.WriteString(w, `{"full_name":"owner/repo"}`)
		case strings.HasPrefix(path, repo+"/releases/assets/"):
			http.Redirect(w, r, "https://cdn.test/big?sig=SIGNED", http.StatusFound)
		case strings.HasPrefix(path, repo+"/releases"):
			assets := asset
			if uploaded.Load() == 0 {
				assets = ""
			}
			fmt.Fprintf(w, `{"id":1,"tag_name":"v1","zipball_url":"https://api.github.com%s/zipball/v1","upload_url":"https://uploads.github.com%s/releases/1/assets{?name,label}","assets":[%s]}`, repo, repo, assets)
		case path == repo+"/actions/runs/5":
			if polls.Add(1) < 3 {
				fmt.Fprintf(w, run, "in_progress", "")
			} else {
				fmt.Fprintf(w, run, "completed", "success")
			}
		case strings.HasSuffix(path, "/jobs"):
			_, _ = io.WriteString(w, `{"total_count":0,"jobs":[]}`)
		case strings.HasSuffix(path, "/workflows/3"):
			_, _ = io.WriteString(w, `{"id":3,"name":"ci"}`)
		case path == "/graphql":
			// Like GitHub, answer only what was asked: gh 2.46 refuses anything else.
			if query, _ := io.ReadAll(r.Body); bytes.Contains(query, []byte("release(")) {
				_, _ = io.WriteString(w, `{"data":{"repository":{"release":{"databaseId":1,"isDraft":false}}}}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":{"repository":{"id":"R_1","name":"repo","owner":{"login":"owner"},"hasIssuesEnabled":true,"viewerPermission":"WRITE","defaultBranchRef":{"name":"main"}}}}`)
		default:
			http.NotFound(w, r)
		}
	})
	gh := func(args ...string) string {
		return yard.ok("subyard-github", append([]string{"run", "--", "gh"}, args...)...)
	}
	if output := gh("api", "repos/owner/repo", "--jq", ".full_name"); output != "owner/repo\n" {
		t.Fatalf("gh api = %q", output)
	}
	testkit.WriteFile(t, yard.work+"/big", large, 0o600)
	gh("release", "upload", "v1", yard.work+"/big", "-R", "owner/repo")
	if uploaded.Load() != int64(len(large)) {
		t.Fatalf("uploaded %d bytes", uploaded.Load())
	}
	gh("release", "download", "v1", "-R", "owner/repo", "-p", "big", "-O", yard.work+"/copy")
	if copied, err := os.ReadFile(yard.work + "/copy"); err != nil || !bytes.Equal(copied, large) {
		t.Fatalf("download differs: %v", err)
	}
	gh("release", "download", "v1", "-R", "owner/repo", "--archive", "zip", "-D", yard.work+"/archive")
	if archive, err := os.ReadFile(yard.work + "/archive/repo-1.zip"); err != nil || string(archive) != "repo-1.zip" {
		t.Fatalf("archive = %q %v", archive, err)
	}
	if output := gh("api", "repos/owner/repo/zipball/v1"); output != "legacy-name.zip" {
		t.Fatalf("gh api changes the archive: %q", output)
	}
	if output, code := yard.run("subyard-github", "run", "--", "gh", "attestation", "verify", yard.work+"/big", "-R", "owner/repo"); code == 0 || !strings.Contains(output, "gh attestation verify needs the Sigstore servers") {
		t.Fatalf("gh attestation verify = %d %s", code, output)
	}
	gh("run", "watch", "5", "-R", "owner/repo", "--interval", "1", "--exit-status")
	gh("repo", "clone", "owner/repo", yard.work+"/clone", "--", "-q")
	// Without -R, gh finds the repository by the checkout's remote, which Git
	// shows with the bridge's address. A nested gh gets no GH_REPO either.
	top := yard.work
	yard.work = top + "/clone"
	gh("release", "download", "v1", "-p", "big", "-O", top+"/copy2")
	yard.ok("subyard-github", "run", "--repo", "owner/repo", "--", "env", "-u", "GH_REPO", "gh", "release", "download", "v1", "-p", "big", "-O", top+"/copy3")
	yard.work = top
	if yard.minted() != 1 {
		t.Fatalf("%d tokens were minted", yard.minted())
	}
	yard.set(func() { yard.installed = func(string) bool { return false }; yard.now = yard.now.Add(2 * time.Hour) })
	if output, code := yard.run("subyard-github", "run", "--", "gh", "api", "repos/owner/repo"); code == 0 || !strings.Contains(output, "subyard-github: GitHub App is not installed") {
		t.Fatalf("gh hides the refusal: %s", output)
	}
	if left, _ := filepath.Glob(yard.home + "/.cache/subyard-github/gh-*"); len(left) != 0 {
		t.Fatalf("private gh configuration left: %v", left)
	}
}

func TestNativeGhChecksOutPullRequestsWithTheRouter(t *testing.T) {
	if _, err := exec.LookPath("gh"); err != nil {
		t.Skip("gh is not installed")
	}
	yard := newNativeYard(t)
	root := filepath.Dir(yard.work)
	bare := root + "/srv/owner/repo.git"
	yard.ok("git", "-C", bare, "branch", "topic", "main")
	yard.ok("git", "-C", bare, "update-ref", "refs/pull/2/head", "main")
	git := yard.answer
	yard.serve(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "github.com" {
			git(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		number, owner, branch := 1, "owner", "topic"
		if strings.Contains(string(body), `"pr_number":2`) {
			number, owner, branch = 2, "contributor", "fork-topic"
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"repository":{"id":"R","name":"repo","owner":{"login":"owner"},"url":"https://github.com/owner/repo","sshUrl":"git@github.com:owner/repo.git","defaultBranchRef":{"name":"main"},"pullRequest":{"id":"P","number":%d,"title":"Fixture pull","headRefName":%q,"headRepository":{"id":"H","name":"repo"},"headRepositoryOwner":{"id":"O","login":%q},"isCrossRepository":%t,"maintainerCanModify":true}}}}`, number, branch, owner, owner != "owner")
	})
	// No login of the user may take the broker's place.
	testkit.WriteFile(t, yard.home+"/.netrc", []byte("default login user password user-secret\n"), 0o600)
	testkit.WriteFile(t, root+"/bin/askpass", []byte("#!/bin/sh\necho asked >>"+root+"/asked\necho user\n"), 0o755)
	yard.environment = append(yard.environment, "GIT_ASKPASS="+root+"/bin/askpass")
	const logins = "[credential]\n\thelper = \"!f() { echo username=user; echo password=user-secret; }; f\"\n[http \"https://github.com/\"]\n\textraHeader = Authorization: Basic user\n"
	installed := true // otherwise the broker asks GitHub once without any login
	transfers := func() (count int) {
		for _, request := range yard.requests() {
			if request.Host != "github.com" {
				continue
			}
			count++
			if user, _, _ := request.BasicAuth(); user != "x-access-token" && (installed || request.Header.Get("Authorization") != "") {
				t.Errorf("another identity reached GitHub: %q", user)
			}
		}
		return count
	}
	top := yard.work
	for _, mode := range []string{"off", "broker-first", "broker-last"} {
		settings := logins
		if mode != "off" {
			settings = routerSettings + mode + "\n" + logins
		}
		yard.configure(settings)
		for index, origin := range []string{"https://github.com/", "git@github.com:", "ssh://git@github.com/"} {
			t.Run(mode+"/"+strings.Trim(origin, "/:"), func(t *testing.T) {
				yard.t = t
				clone := fmt.Sprintf("%s/%s%d", top, mode, index)
				yard.ok("git", "clone", "-q", bare, clone)
				yard.ok("git", "-C", clone, "remote", "set-url", "origin", origin+"owner/repo.git")
				yard.work = clone
				defer func() { yard.work, yard.t = top, t }()
				_ = os.Remove(root + "/ssh.log")
				before := transfers()
				if output := yard.ok("subyard-github", "run", "--", "gh", "pr", "view", "1", "--json", "title"); !strings.Contains(output, "Fixture pull") {
					t.Errorf("gh pr view = %s", output)
				}
				yard.ok("subyard-github", "run", "--", "gh", "pr", "checkout", "1")
				yard.ok("git", "config", "remote.origin.pushurl", "git@github.com:owner/repo.git")
				nested := yard.client + " run --repo owner/repo -- gh pr checkout 2"
				yard.ok("subyard-github", "run", "--repo", "owner/repo", "--", "sh", "-c", nested)
				if branch := yard.ok("git", "branch", "--show-current"); branch != "fork-topic\n" {
					t.Errorf("branch = %q", branch)
				}
				if remote := yard.ok("git", "config", "branch.fork-topic.remote"); remote != "https://github.com/contributor/repo.git\n" {
					t.Errorf("remote of the fork = %q", remote)
				}
				if saved, err := os.ReadFile(clone + "/.git/config"); err != nil || strings.Contains(string(saved), "subyard-github") || strings.Contains(string(saved), "http://") {
					t.Errorf("an internal address was saved: %v %s", err, saved)
				}
				_, err := os.Stat(root + "/ssh.log")
				if https := index == 0; https != (transfers() > before) || https == (err == nil) {
					t.Errorf("transfers through the broker = %d, SSH = %v", transfers()-before, err == nil)
				}
			})
		}
	}
	yard.t = t

	yard.set(func() { yard.installed = func(string) bool { return false }; yard.now = yard.now.Add(2 * time.Hour) })
	transfers()
	installed = false
	for _, mode := range []string{"off", "broker-first"} {
		if mode == "off" {
			yard.configure(logins)
		} else {
			yard.configure(routerSettings + mode + "\n" + logins)
		}
		yard.work = top + "/" + mode + "0"
		for _, script := range []string{"gh pr checkout 1", "git ls-remote https://github.com/owner/repo.git"} {
			if output, code := yard.run("subyard-github", "run", "--repo", "owner/repo", "--", "sh", "-c", script); code == 0 || !strings.Contains(output, "GitHub App is not installed") {
				t.Errorf("%s: %s without an installation = %d %s", mode, script, code, output)
			}
		}
	}
	// Only inside run does a refusal stop Git; elsewhere the user's next helper follows.
	ask := "printf 'protocol=https\\nhost=github.com\\n\\n' | subyard-github credential get"
	for command, stops := range map[string]bool{ask: false, "SUBYARD_GITHUB_RUN_CONTEXT_V1=x; export SUBYARD_GITHUB_RUN_CONTEXT_V1; " + ask: true} {
		if output, code := yard.run("sh", "-c", command); code == 0 || strings.Contains(output, "quit=1\n") != stops {
			t.Errorf("%s = %d %s", command, code, output)
		}
	}
	transfers()
	if _, err := os.Stat(root + "/asked"); err == nil {
		t.Error("a refused command asked for another login")
	}
}
