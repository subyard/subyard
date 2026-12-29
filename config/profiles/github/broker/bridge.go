package githubbroker

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	bridgeWrongBroker = "the owner's broker is not in proxy mode; run yard migrate on the owner host, then repeat the command"
	bridgeNoBroker    = "no connection to the owner's GitHub broker (it is stopped, or too many commands use it at once); repeat the command, then check the service on the owner host"
	bridgePassed      = "Git asked for a GitHub address that does not lead to the owner's broker, probably because of an insteadOf rule or a user name in the address; use https://github.com/OWNER/REPO.git"
	bridgeLost        = "the connection to the owner's GitHub broker was lost; check the result on GitHub before you repeat a push"
)

// gitBridge lets stock Git, which cannot use a Unix socket, reach the broker
// through a loopback port. It parses HTTP because Git repeats a push when a
// connection ends without an answer; the bridge always answers. Its secret
// only keeps other users of the yard out.
type gitBridge struct {
	repository string // empty: serve every repository to a wrapped command
	address    string
	secret     string
	server     *http.Server

	mu          sync.Mutex
	state, text string // the last refusal, for the helper's own messages
}

func startGitBridge(client Client, repository string, checkPermissions bool) (*gitBridge, error) {
	socket, err := client.socketPath()
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("cannot open a loopback port for Git")
	}
	bridge := &gitBridge{repository: repository, address: listener.Addr().String(), secret: rand.Text()}
	forward := &httputil.ReverseProxy{
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		// One connection per request: a reused one may end just before a push.
		Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			connection, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
			if err != nil {
				return nil, &refusal{state: "unavailable", text: bridgeNoBroker}
			}
			return connection, nil
		}},
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "http", "github.com", "github.com"
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("Cookie")
			r.Out.Header.Del(permissionsHeader)
			if checkPermissions {
				r.Out.Header.Set(permissionsHeader, "1")
			}
		},
		ModifyResponse: func(response *http.Response) error {
			if response.Header.Get(proxyHeader) == "" {
				return &refusal{state: "unavailable", text: bridgeWrongBroker}
			}
			state, text, _ := strings.Cut(response.Header.Get(refusalHeader), " ")
			bridge.record(state, text)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			answer := &refusal{state: "unavailable", text: bridgeLost}
			_ = errors.As(err, &answer)
			bridge.record(answer.state, answer.text)
			http.Error(w, "subyard-github: "+answer.text, http.StatusBadGateway)
		},
	}
	bridge.server = &http.Server{ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Proxy-Authorization")), []byte(bridge.authorization())) != 1 {
			http.Error(w, "subyard-github: this port serves only the Git command that opened it", http.StatusProxyAuthRequired)
			return
		}
		if r.Method == http.MethodConnect { // never a tunnel
			bridge.record("unavailable", bridgePassed)
			http.Error(w, "subyard-github: "+bridgePassed, http.StatusForbidden)
			return
		}
		served := r.URL.Scheme == "http" && strings.EqualFold(r.URL.Host, "github.com")
		if repository != "" {
			served = r.URL.Host == "" && strings.HasPrefix(r.URL.Path, "/"+repository+".git/")
		}
		if !served {
			http.Error(w, "subyard-github: only GitHub repositories are served here", http.StatusForbidden)
			return
		}
		r.Header.Del("Upgrade")
		forward.ServeHTTP(w, r)
	})}
	go func() { _ = bridge.server.Serve(listener) }()
	return bridge, nil
}

func (bridge *gitBridge) close() { _ = bridge.server.Close() }

func (bridge *gitBridge) record(state, text string) {
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	bridge.state, bridge.text = state, text
}

func (bridge *gitBridge) refusal() (state, text string) {
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	return bridge.state, bridge.text
}

// explain prints the last answer when it was a refusal. A command without a
// bridge has none.
func (bridge *gitBridge) explain(output io.Writer) {
	if bridge == nil {
		return
	}
	if _, text := bridge.refusal(); text != "" {
		fmt.Fprintln(output, "subyard-github: "+text)
	}
}

func (bridge *gitBridge) target() string {
	return "http://" + bridge.address + "/" + bridge.repository + ".git"
}

func (bridge *gitBridge) authorization() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("subyard:"+bridge.secret))
}

// helperEnvironment pins one stock HTTP helper to the bridge. The environment
// keeps the secret out of the process list. The child only talks to the bridge,
// so it may use http also where the caller's GIT_ALLOW_PROTOCOL does not list it.
func (bridge *gitBridge) helperEnvironment(environment []string) []string {
	scope := "http." + bridge.target() + "."
	return withGitParameters(append(withoutGitTraces(environment), "no_proxy=*", "NO_PROXY=*", "GIT_ALLOW_PROTOCOL=http", "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never"),
		"credential.helper=", scope+"extraHeader=", scope+"extraHeader=Proxy-Authorization: "+bridge.authorization(),
		scope+"proactiveAuth=none", scope+"emptyAuth=false", scope+"followRedirects=false")
}

// commandSettings make the bridge the HTTP proxy for GitHub of a wrapped
// command, also of Git that gh starts. The rewrite keeps the host name, by which
// gh recognizes a remote. An address that Git does not rewrite, because it
// rewrites only once, stays HTTPS and ends at the bridge's CONNECT answer.
func (bridge *gitBridge) commandSettings() [][2]string {
	proxy := "http://subyard:" + bridge.secret + "@" + bridge.address
	const plain, secure = "http.http://github.com/.", "http.https://github.com/."
	return [][2]string{{"url.http://github.com/.insteadOf", "https://github.com/"},
		{plain + "proxy", proxy}, {plain + "proxyAuthMethod", "basic"}, {secure + "proxy", proxy}, {secure + "proxyAuthMethod", "basic"},
		{plain + "extraHeader", ""}, {plain + "proactiveAuth", "none"}, {plain + "emptyAuth", "false"}, {plain + "followRedirects", "false"},
		{"credential.http://github.com.helper", ""}, {"credential.https://github.com.helper", ""},
		{"credential.http://" + bridge.address + ".helper", ""}} // Git would save the proxy's password
}

// commandEnvironment drops what would keep Git from its proxy settings for
// GitHub, and keeps the proxy's password out of Git's traces.
func commandEnvironment(environment []string) []string {
	result := make([]string, 0, len(environment)+len(tracePrivacy))
	for _, entry := range environment {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_HTTP_PROXY_AUTHMETHOD":
			continue
		case "no_proxy", "NO_PROXY":
			names := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
			kept := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
				return slices.Contains([]string{"*", "github.com", "com"}, strings.ToLower(strings.Trim(name, ".")))
			})
			if len(kept) != len(names) {
				entry = key + "=" + strings.Join(kept, ",")
			}
		}
		result = append(result, entry)
	}
	return append(result, tracePrivacy...)
}

// ghConfig gives gh the broker's socket, which it reads only from a file. The
// private directory lives as long as the command. A killed command cannot
// remove its own, so each start removes those whose lock nobody holds.
func ghConfig(socket string) (directory string, remove func(), err error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", nil, errors.New("cannot find the cache directory for the private gh configuration; set HOME or XDG_CACHE_HOME")
	}
	base := filepath.Join(cache, "subyard-github")
	defer func() {
		if err != nil {
			err = fmt.Errorf("cannot create the private gh configuration: %w; repair %s or set XDG_CACHE_HOME", err, base)
		}
	}()
	if err = os.MkdirAll(base, 0o700); err != nil {
		return "", nil, err
	}
	// No symlink is opened, locked or removed.
	lock := func(path string, how int) (*os.File, error) {
		file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(file.Fd()), how); err != nil {
			file.Close()
			return nil, err
		}
		return file, nil
	}
	guard, err := lock(base, syscall.LOCK_EX) // no sweep between creating and locking
	if err != nil {
		return "", nil, err
	}
	defer guard.Close()
	entries, err := os.ReadDir(base)
	if err != nil {
		return "", nil, err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "gh-") {
			continue
		}
		path := filepath.Join(base, entry.Name())
		if held, err := lock(path, syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			_ = os.RemoveAll(path)
			held.Close()
		}
	}
	if directory, err = os.MkdirTemp(base, "gh-"); err != nil {
		return "", nil, err
	}
	held, err := lock(directory, syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		err = os.WriteFile(filepath.Join(directory, "config.yml"), []byte("version: \"1\"\nhttp_unix_socket: '"+strings.ReplaceAll(socket, "'", "''")+"'\n"), 0o600)
	}
	if err != nil {
		_ = os.RemoveAll(directory)
		return "", nil, err
	}
	return directory, func() { _ = os.RemoveAll(directory); held.Close() }, nil
}
