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
		if r.URL.Host != "" || repository != "" && !strings.HasPrefix(r.URL.Path, "/"+repository+".git/") {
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

// explain prints the broker's last answer when it was a refusal.
func (bridge *gitBridge) explain(output io.Writer) {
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
// keeps the secret out of the process list.
func (bridge *gitBridge) helperEnvironment(environment []string) []string {
	result := make([]string, 0, len(environment)+4)
	for _, entry := range environment {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "GIT_TRACE") && key != "GIT_CURL_VERBOSE" && !strings.EqualFold(key, "no_proxy") {
			result = append(result, entry)
		}
	}
	parameters := []string{"credential.helper="}
	for _, setting := range bridge.httpSettings("http." + bridge.target() + ".") {
		parameters = append(parameters, setting[0]+"="+setting[1])
	}
	return withGitParameters(append(result, "no_proxy=*", "NO_PROXY=*", "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never"), parameters...)
}

// commandSettings routes HTTPS Git of a wrapped command, also Git that gh
// starts. The rewrite keeps the host name, by which gh recognizes a remote. The
// port is new for every command, so no saved setting for an address matches it.
func (bridge *gitBridge) commandSettings() [][2]string {
	host := "http://github.com:" + bridge.address[strings.LastIndex(bridge.address, ":")+1:]
	settings := [][2]string{{"url." + host + "/.insteadOf", githubHTTPS}, {"http." + host + "/.curloptResolve", strings.TrimPrefix(host, "http://") + ":127.0.0.1"},
		{"credential." + host + ".helper", ""}, {"credential.https://github.com.helper", ""}}
	return append(settings, bridge.httpSettings("http."+host+"/.")...)
}

// httpSettings identify the command to the bridge and nothing else. Settings of
// the exact address win over every setting of the user.
func (bridge *gitBridge) httpSettings(scope string) [][2]string {
	return [][2]string{{scope + "extraHeader", ""}, {scope + "extraHeader", "Proxy-Authorization: " + bridge.authorization()},
		{scope + "proactiveAuth", "none"}, {scope + "emptyAuth", "false"}, {scope + "followRedirects", "false"}}
}

// directGitHub makes curl connect to the bridge itself: an entry in no_proxy
// also wins over http.proxy and remote.NAME.proxy.
func directGitHub(environment []string) []string {
	result := make([]string, 0, len(environment)+2)
	values := map[string]string{}
	for _, entry := range environment {
		key, value, _ := strings.Cut(entry, "=")
		if key == "no_proxy" || key == "NO_PROXY" {
			values[key] = value
			continue
		}
		result = append(result, entry)
	}
	for key, other := range map[string]string{"no_proxy": "NO_PROXY", "NO_PROXY": "no_proxy"} {
		value := values[key]
		if value == "" {
			value = values[other]
		}
		if value != "*" {
			value = strings.TrimPrefix(value+",github.com", ",")
		}
		result = append(result, key+"="+value)
	}
	return result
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
	// No symlink and no directory of another user is opened, locked or removed.
	lock := func(path string, how int) (*os.File, error) {
		file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return nil, err
		}
		info, err := file.Stat()
		if err == nil {
			if owner, ok := info.Sys().(*syscall.Stat_t); !ok || int(owner.Uid) != os.Geteuid() {
				err = errors.New(path + " belongs to another user")
			}
		}
		if err == nil {
			err = syscall.Flock(int(file.Fd()), how)
		}
		if err != nil {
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
