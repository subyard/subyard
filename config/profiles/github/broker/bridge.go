package githubbroker

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	bridgeWrongBroker = "the owner's broker is not in proxy mode; run yard migrate on the owner host, then repeat the command"
	bridgeNoBroker    = "no connection to the owner's GitHub broker (it is stopped, or too many commands use it at once); repeat the command, then check the service on the owner host"
	bridgeLost        = "the connection to the owner's GitHub broker was lost; check the result on GitHub before you repeat a push"
)

// gitBridge lets stock Git, which cannot use a Unix socket, reach the broker
// through a loopback port. It parses HTTP because Git repeats a push when a
// connection ends without an answer; the bridge always answers. Its secret
// only keeps other users of the yard out.
type gitBridge struct {
	repository string // empty: serve as the HTTP proxy of http://github.com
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
			if value := response.Header.Get(refusalHeader); value != "" {
				state, text, _ := strings.Cut(value, " ")
				bridge.record(state, text)
			}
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
		served := strings.HasPrefix(r.URL.Path, "/"+repository+".git/") && r.URL.Host == ""
		if repository == "" {
			served = r.URL.Scheme == "http" && r.URL.Host == "github.com"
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

func (bridge *gitBridge) target() string {
	return "http://" + bridge.address + "/" + bridge.repository + ".git"
}

func (bridge *gitBridge) authorization() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("subyard:"+bridge.secret))
}

// helperEnvironment pins one stock HTTP helper to the bridge. Settings of the
// exact URL win over every setting of the user, and the environment keeps the
// secret out of the process list.
func (bridge *gitBridge) helperEnvironment(environment []string) []string {
	result := make([]string, 0, len(environment)+4)
	for _, entry := range environment {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "GIT_TRACE") && key != "GIT_CURL_VERBOSE" && !strings.EqualFold(key, "no_proxy") {
			result = append(result, entry)
		}
	}
	scope := "http." + bridge.target() + "."
	return withGitParameters(append(result, "no_proxy=*", "NO_PROXY=*", "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never"),
		"credential.helper=", scope+"extraHeader=", scope+"extraHeader=Proxy-Authorization: "+bridge.authorization(),
		scope+"proactiveAuth=none", scope+"emptyAuth=false", scope+"followRedirects=false")
}

// commandSettings routes HTTPS Git of a wrapped command, also Git that gh
// starts. The rewrite keeps the host name, by which gh recognizes a remote.
func (bridge *gitBridge) commandSettings() [][2]string {
	const plain = "http.http://github.com/."
	return [][2]string{
		{"url.http://github.com/.insteadOf", "https://github.com/"},
		{plain + "proxy", "http://subyard:" + bridge.secret + "@" + bridge.address},
		{plain + "proxyAuthMethod", "basic"}, {plain + "extraHeader", ""}, {plain + "followRedirects", "false"},
		{"credential.http://github.com.helper", ""}, {"credential.https://github.com.helper", ""},
	}
}

// bypassesProxy reports whether curl would leave the bridge out for GitHub.
func bypassesProxy(value string) bool {
	for _, entry := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' }) {
		if entry == "*" || strings.HasSuffix(".github.com", "."+strings.ToLower(strings.TrimPrefix(entry, "."))) {
			return true
		}
	}
	return false
}

// ghConfig gives gh the broker's socket, which it reads only from a file. The
// private directory lives as long as the command. A killed command cannot
// remove its own, so each start removes those whose lock nobody holds.
func ghConfig(socket string) (directory string, remove func(), err error) {
	fail := errors.New("cannot create the private gh configuration in the user cache directory")
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", nil, fail
	}
	base := filepath.Join(cache, "subyard-github")
	if os.MkdirAll(base, 0o700) != nil {
		return "", nil, fail
	}
	lock := func(path string, how int) *os.File {
		file, err := os.Open(path)
		if err != nil {
			return nil
		}
		if syscall.Flock(int(file.Fd()), how) != nil {
			file.Close()
			return nil
		}
		return file
	}
	guard := lock(base, syscall.LOCK_EX) // no sweep between creating and locking
	if guard == nil {
		return "", nil, fail
	}
	defer guard.Close()
	stale, _ := filepath.Glob(filepath.Join(base, "gh-*"))
	for _, path := range stale {
		if held := lock(path, syscall.LOCK_EX|syscall.LOCK_NB); held != nil {
			_ = os.RemoveAll(path)
			held.Close()
		}
	}
	directory, err = os.MkdirTemp(base, "gh-")
	if err != nil {
		return "", nil, fail
	}
	held := lock(directory, syscall.LOCK_EX|syscall.LOCK_NB)
	remove = func() { _ = os.RemoveAll(directory); held.Close() }
	if held == nil || os.WriteFile(filepath.Join(directory, "config.yml"), []byte("version: \"1\"\nhttp_unix_socket: '"+strings.ReplaceAll(socket, "'", "''")+"'\n"), 0o600) != nil {
		_ = os.RemoveAll(directory)
		return "", nil, fail
	}
	return directory, remove, nil
}
