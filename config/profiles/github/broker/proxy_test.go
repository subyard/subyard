package githubbroker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

var proxyTestKey = sync.OnceValues(func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) })

// proxyFixture is a broker in proxy mode in front of a fake GitHub on loopback.
// Known names lead to the fake; every other name or address takes the real
// guarded dialer, so nothing reaches the network.
type proxyFixture struct {
	proxy   *githubProxy
	socket  string
	journal lockedBuffer
	answer  http.HandlerFunc // authorized requests, downloads included

	mu           sync.Mutex
	loadErr      error
	config       Config
	now          time.Time
	mints        int
	mintDelay    time.Duration
	public       string            // the repository that GitHub shows without a token
	lookupStatus int               // of the installation lookup, instead of its answer
	valid        map[string]string // the token GitHub accepts, by installation
	installed    func(repository string) bool
	contents     string // permission of every installation but the read-only one
	seen         []*http.Request
}

type lockedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *lockedBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.Buffer.String() }

func newProxyFixture(t *testing.T) *proxyFixture {
	t.Helper()
	key, err := proxyTestKey()
	if err != nil {
		t.Fatal(err)
	}
	fixture := &proxyFixture{config: Config{AppID: "42", InstallationID: 7, PrivateKeyFile: "/unused"}, now: time.Now(), contents: "write",
		installed: func(string) bool { return true }, answer: func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) }}
	server := httptest.NewTLSServer(fixture)
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	names := map[string]bool{"api.github.com": true, "uploads.github.com": true, "github.com": true, "codeload.github.com": true, "cdn.test": true, "cdn2.test": true}
	reroute := func(transport *http.Transport) *http.Transport {
		real := transport.DialContext
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com"} // the name in the certificate of httptest
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if host, _, _ := net.SplitHostPort(address); names[host] {
				address = server.Listener.Addr().String()
				return (&net.Dialer{}).DialContext(ctx, network, address)
			}
			return real(ctx, network, address)
		}
		t.Cleanup(transport.CloseIdleConnections)
		return transport
	}
	fixture.proxy = newGitHubProxy(func() (*Issuer, error) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		issuer := newIssuerWithKey(fixture.config, key)
		issuer.now = func() time.Time { fixture.mu.Lock(); defer fixture.mu.Unlock(); return fixture.now }
		return issuer, fixture.loadErr
	})
	fixture.proxy.github = reroute(upstreamTransport(false))
	fixture.proxy.download = reroute(upstreamTransport(true))
	fixture.proxy.journal = &fixture.journal
	fixture.socket = brokerServer(t, fixture.proxy)
	return fixture
}

func (fixture *proxyFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fixture.mu.Lock()
	installed, delay, contents, answer, public, lookupStatus := fixture.installed, fixture.mintDelay, fixture.contents, fixture.answer, fixture.public, fixture.lookupStatus
	fixture.mu.Unlock()
	repository, lookup := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/installation")
	switch {
	case r.Host == "api.github.com" && lookup:
		if lookupStatus != 0 {
			w.WriteHeader(lookupStatus)
			return
		}
		if !installed(repository) {
			http.NotFound(w, r)
			return
		}
		id := installationOf(repository)
		fmt.Fprintf(w, `{"id":%s,"permissions":{"contents":%q}}`, id, contentsOf(id, contents))
		return
	case strings.HasPrefix(r.URL.Path, "/app/installations/"):
		time.Sleep(delay)
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		fixture.mints++
		id := strings.Split(r.URL.Path, "/")[3]
		if fixture.valid == nil {
			fixture.valid = map[string]string{}
		}
		fixture.valid[id] = fmt.Sprintf("ghs_secret%d", fixture.mints)
		w.Header().Set("Link", "<mint>")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		fmt.Fprintf(w, `{"token":%q,"expires_at":%q,"permissions":{"contents":%q}}`, fixture.valid[id], fixture.now.Add(time.Hour).Format(time.RFC3339), contentsOf(id, contents))
		return
	}
	_, token, basic := r.BasicAuth()
	if !basic {
		token = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	target := strings.TrimPrefix(r.URL.Path, "/repos")
	fixture.mu.Lock()
	fixture.seen = append(fixture.seen, r.Clone(context.Background()))
	authorized := false
	for id, valid := range fixture.valid {
		// A token works only for the repositories of its own installation.
		authorized = authorized || token == valid && (strings.Count(target, "/") < 2 || r.Host == "api.github.com" && target == r.URL.Path || id == installationOf(strings.TrimPrefix(target, "/")))
	}
	fixture.mu.Unlock()
	if r.Host == "github.com" && len(r.Header.Values("Authorization")) == 0 {
		repository, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), ".git/")
		authorized = public != "" && repository == public && !strings.Contains(r.URL.String(), "receive-pack")
	}
	if !strings.HasPrefix(r.Host, "c") && !authorized { // cdn and codeload need no token
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "Bad credentials", http.StatusUnauthorized)
		return
	}
	answer(w, r)
}

func installationOf(repository string) string {
	if strings.HasPrefix(repository, "reader/") {
		return "12"
	}
	return "8"
}

func contentsOf(installation, contents string) string {
	if installation == "12" {
		return "read"
	}
	return contents
}

func (fixture *proxyFixture) requests() []*http.Request {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return append([]*http.Request(nil), fixture.seen...)
}

func (fixture *proxyFixture) minted() int {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return fixture.mints
}

func (fixture *proxyFixture) serve(answer http.HandlerFunc) {
	fixture.set(func() { fixture.answer = answer })
}

func (fixture *proxyFixture) set(change func()) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	change()
}

func selectorFor(repository string) string {
	return "token " + selectorPrefix + base64.RawURLEncoding.EncodeToString([]byte(repository))
}

func (fixture *proxyFixture) client() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", fixture.socket)
		}}}
}

func (fixture *proxyFixture) do(t *testing.T, method, url string, body io.Reader) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", selectorFor("owner/repo"))
	response, err := fixture.client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, string(data)
}

func TestProxyRefusesEverythingOutsideItsContract(t *testing.T) {
	fixture := newProxyFixture(t)
	selector := "Authorization: " + selectorFor("owner/repo") + "\r\n"
	for name, raw := range map[string]string{
		"method override":         "POST /user HTTP/1.1\r\nHost: api.github.com\r\nContent-Length: 0\r\nX-HTTP-Method-Override: DELETE\r\n" + selector,
		"partial content":         "PUT /user HTTP/1.1\r\nHost: api.github.com\r\nContent-Length: 0\r\nContent-Range: bytes 0-1/9\r\n" + selector,
		"other host":              "GET / HTTP/1.1\r\nHost: example.com\r\n" + selector,
		"host with port":          "GET /user HTTP/1.1\r\nHost: api.github.com:443\r\n" + selector,
		"host suffix":             "GET /user HTTP/1.1\r\nHost: api.github.com.evil.test\r\n" + selector,
		"absolute form":           "GET http://api.github.com/user HTTP/1.1\r\nHost: api.github.com\r\n" + selector,
		"two authorities":         "GET http://github.com/owner/repo.git/info/refs?service=git-upload-pack HTTP/1.1\r\nHost: api.github.com\r\n" + selector,
		"two Host headers":        "GET /user HTTP/1.1\r\nHost: api.github.com\r\nHost: github.com\r\n" + selector,
		"CONNECT":                 "CONNECT api.github.com:443 HTTP/1.1\r\nHost: api.github.com:443\r\n",
		"CONNECT known host":      "CONNECT api.github.com HTTP/1.1\r\nHost: api.github.com\r\n" + selector,
		"upgrade":                 "GET /user HTTP/1.1\r\nHost: api.github.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n" + selector,
		"method":                  "TRACE /user HTTP/1.1\r\nHost: api.github.com\r\n" + selector,
		"no selector":             "GET /user HTTP/1.1\r\nHost: api.github.com\r\n",
		"foreign token":           "GET /user HTTP/1.1\r\nHost: api.github.com\r\nAuthorization: token ghp_foreign\r\n",
		"selector repository":     "GET /user HTTP/1.1\r\nHost: api.github.com\r\nAuthorization: " + selectorFor("owner/..") + "\r\n",
		"API dot segment":         "GET /repos/owner/repo/../other HTTP/1.1\r\nHost: api.github.com\r\n" + selector,
		"API encoded dot segment": "GET /repos/owner/repo/%2e%2e/other HTTP/1.1\r\nHost: api.github.com\r\n" + selector,
		"API slash dot segment":   "GET /repos/owner/repo%2F..%2Fother HTTP/1.1\r\nHost: api.github.com\r\n" + selector,
		"Git dot segment":         "GET /owner/../other.git/info/refs?service=git-upload-pack HTTP/1.1\r\nHost: github.com\r\n",
		"Git dot repository":      "GET /owner/../info/refs?service=git-upload-pack HTTP/1.1\r\nHost: github.com\r\n",
		"Git encoded dot":         "GET /owner/%2e%2e/info/refs?service=git-upload-pack HTTP/1.1\r\nHost: github.com\r\n",
		"Git encoded slash":       "GET /owner%2Frepo.git/info/refs?service=git-upload-pack HTTP/1.1\r\nHost: github.com\r\n",
		"Git LFS":                 "POST /owner/repo.git/info/lfs/objects/batch HTTP/1.1\r\nHost: github.com\r\nContent-Length: 0\r\n",
		"web page":                "GET /owner/repo/settings HTTP/1.1\r\nHost: github.com\r\n",
		"dumb Git":                "GET /owner/repo.git/info/refs HTTP/1.1\r\nHost: github.com\r\n",
		"bare service":            "GET /owner/repo.git/info/refs?git-upload-pack HTTP/1.1\r\nHost: github.com\r\n",
		"extra query":             "GET /owner/repo.git/info/refs?service=git-upload-pack&x=1 HTTP/1.1\r\nHost: github.com\r\n",
		"pack query":              "POST /owner/repo.git/git-receive-pack?x HTTP/1.1\r\nHost: github.com\r\nContent-Length: 0\r\n",
		"pack by GET":             "GET /owner/repo.git/git-receive-pack HTTP/1.1\r\nHost: github.com\r\n",
		"token":                   "POST /token HTTP/1.1\r\nHost: github-broker\r\nContent-Length: 0\r\n",
		"git access":              "POST /git-access/v1 HTTP/1.1\r\nHost: github-broker\r\nContent-Length: 0\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			connection, err := net.Dial("unix", fixture.socket)
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close()
			_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
			_, _ = io.WriteString(connection, raw+"\r\n")
			response, err := http.ReadResponse(bufio.NewReader(connection), nil)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(response.Body)
			if response.StatusCode != 403 && response.StatusCode != 400 || strings.Count(strings.TrimSpace(string(body)), "\n") != 0 || strings.Contains(string(body), "ghs_") {
				t.Fatalf("answer = %d %q", response.StatusCode, body)
			}
			if response.StatusCode == 403 && !strings.Contains(string(body), "; ") {
				t.Fatalf("refusal names no next step: %q", body)
			}
		})
	}
	if fixture.minted() != 0 || len(fixture.requests()) != 0 {
		t.Fatalf("a refused request reached GitHub: mints=%d", fixture.minted())
	}
	for _, line := range strings.Split(strings.TrimSpace(fixture.journal.String()), "\n") {
		if strings.ContainsAny(line, "?%") || strings.Contains(line, "evil") || strings.Contains(line, "owner") || strings.Contains(line, "gh") && strings.Contains(line, "_") {
			t.Fatalf("journal line carries request data: %q", line)
		}
	}
}

func TestProxyRebuildsTheRequestAndCleansTheAnswer(t *testing.T) {
	fixture := newProxyFixture(t)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	fixture.serve(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "session=x")
		w.Header().Set("Link", `<https://api.github.com/next>; rel="next"`)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.Copy(w, r.Body)
	})
	request, _ := http.NewRequest("PUT", "http://api.github.com/repos/owner/repo/contents/a%2Fb?ref=x%26y", strings.NewReader("payload"))
	request.Header = http.Header{"Authorization": {selectorFor("owner/repo")}, "Accept": {"application/json"}, "Cookie": {"a=b"}, "X-Forwarded-For": {"1.2.3.4"},
		"Proxy-Authorization": {"Basic eDp5"}, "User-Agent": {"gh"}}
	response, err := fixture.client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != 201 || string(body) != "payload" || response.Header.Get("Set-Cookie") != "" || response.Header.Get("Link") == "" {
		t.Fatalf("answer = %d %q %v", response.StatusCode, body, response.Header)
	}
	got := fixture.requests()[0]
	if got.Host != "api.github.com" || got.RequestURI != "/repos/owner/repo/contents/a%2Fb?ref=x%26y" || got.ContentLength != 7 {
		t.Fatalf("GitHub saw %s %s length %d", got.Host, got.RequestURI, got.ContentLength)
	}
	for name := range got.Header {
		switch name {
		case "Authorization", "Accept", "User-Agent", "Content-Length":
		default:
			t.Errorf("header %s reached GitHub", name)
		}
	}
	if fixture.journal.String() != "" {
		t.Fatalf("a successful request was logged: %q", fixture.journal.String())
	}
}

func TestProxyFollowsOnlyPublicDownloads(t *testing.T) {
	fixture := newProxyFixture(t)
	fixture.serve(func(w http.ResponseWriter, r *http.Request) {
		if target := r.URL.Query().Get("to"); target != "" {
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		writeJSON(w, http.StatusOK, "content of "+r.Host)
	})
	ask := func(method, host, target string) (int, string) {
		response, body := fixture.do(t, method, "http://"+host+"/x?to="+strings.NewReplacer("&", "%26", "?", "%3F", "=", "%3D").Replace(target), nil)
		return response.StatusCode, body
	}
	for _, target := range []string{"https://cdn.test/a?sig=SIGNED", "https://cdn.test/a?to=https://cdn2.test/b", "https://cdn.test:443/a"} {
		if status, body := ask("GET", "api.github.com", target); status != 200 || !strings.HasPrefix(body, "\"content of cdn") {
			t.Errorf("download %s = %d %q", target, status, body)
		}
	}
	for _, request := range fixture.requests() {
		if strings.HasPrefix(request.Host, "cdn") && (request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "") {
			t.Fatal("a credential left for the download host")
		}
	}
	for _, target := range []string{"http://cdn.test/a", "https://cdn.test:8443/a", "https://user@cdn.test/a", "https://127.0.0.1/a", "https://10.0.0.1/a",
		"https://169.254.169.254/a", "https://[::1]/a", "https://[::ffff:127.0.0.1]/a", "https://localhost/a", "https://cdn.test/a?to=https://127.0.0.1/",
		"https://cdn.test/a?to=https://cdn.test/b?to=https://cdn.test/c?to=https://cdn.test/d?to=https://cdn.test/e"} {
		if strings.Count(target, "to=") > 1 { // each hop unwraps one level
			target = "https://cdn.test/a?to=https%3A%2F%2Fcdn.test%2Fb%3Fto%3Dhttps%253A%252F%252Fcdn.test%252Fc%253Fto%253Dhttps%25253A%25252F%25252Fcdn.test%25252Fd"
			response, _ := fixture.do(t, "GET", "http://api.github.com/x?to="+strings.NewReplacer("%", "%25", "?", "%3F", "=", "%3D").Replace(target), nil)
			if response.StatusCode != 502 {
				t.Errorf("four redirects = %d", response.StatusCode)
			}
			continue
		}
		if status, body := ask("GET", "api.github.com", target); status != 502 || strings.Contains(body, target) {
			t.Errorf("target %s = %d %q", target, status, body)
		}
	}
	if status, _ := ask("POST", "api.github.com", "https://cdn.test/a"); status != 502 {
		t.Errorf("write followed a redirect: %d", status)
	}
	if status, _ := ask("GET", "uploads.github.com", "https://cdn.test/a"); status != 502 {
		t.Errorf("upload host followed a redirect: %d", status)
	}
	if status, _ := ask("GET", "api.github.com", "https://api.github.com/repositories/1"); status != 302 {
		t.Errorf("redirect on the same host = %d", status)
	}
	if strings.Contains(fixture.journal.String(), "SIGNED") || strings.Contains(fixture.journal.String(), "cdn") {
		t.Fatalf("journal names a redirect target: %s", fixture.journal.String())
	}
}

func TestPublicAddress(t *testing.T) {
	for value, want := range map[string]bool{"140.82.121.3": true, "2606:50c0:8000::154": true, "::ffff:140.82.121.3": true,
		"0.0.0.0": false, "100.64.1.1": false, "172.16.0.1": false, "192.168.1.1": false, "224.0.0.1": false, "255.255.255.255": false, "203.0.113.1": false,
		"::": false, "fd00::1": false, "fe80::1": false, "64:ff9b::7f00:1": false, "2002:7f00:1::": false, "::127.0.0.1": false, "::ffff:10.0.0.1": false} {
		if got := publicAddress(netip.MustParseAddr(value)); got != want {
			t.Errorf("publicAddress(%s) = %v", value, got)
		}
	}
}

func TestProxyHoldsOneTokenPerRepositoryAndConnection(t *testing.T) {
	fixture := newProxyFixture(t)
	get := func() int {
		response, _ := fixture.do(t, "GET", "http://api.github.com/user", nil)
		return response.StatusCode
	}
	expect := func(step string, status, mints int) {
		t.Helper()
		if got := get(); got != status || fixture.minted() != mints {
			t.Fatalf("%s: status=%d mints=%d, want %d and %d", step, got, fixture.minted(), status, mints)
		}
	}
	fixture.set(func() { fixture.mintDelay = 50 * time.Millisecond })
	var group sync.WaitGroup
	for range 10 {
		group.Go(func() { get() })
	}
	group.Wait()
	expect("parallel first use", 200, 1)
	fixture.set(func() { fixture.now = fixture.now.Add(54 * time.Minute) })
	expect("six minutes before expiry", 200, 1)
	fixture.set(func() { fixture.now = fixture.now.Add(2 * time.Minute) })
	expect("four minutes before expiry", 200, 2)
	fixture.set(func() { fixture.config.InstallationID = 9 })
	expect("changed App connection", 200, 3)
	fixture.set(func() { fixture.loadErr = errors.New("gone") })
	expect("removed App connection", 503, 3)
	fixture.set(func() { fixture.loadErr = nil })
	expect("restored App connection", 200, 4)
	fixture.set(func() { fixture.valid = nil })
	expect("a read repeats after 401", 200, 5)

	fixture.set(func() { fixture.valid = nil })
	before := len(fixture.requests())
	response, _ := fixture.do(t, "POST", "http://api.github.com/graphql", strings.NewReader("{}"))
	if response.StatusCode != 401 || len(fixture.requests()) != before+1 || fixture.minted() != 5 {
		t.Fatalf("a write was repeated: %d", response.StatusCode)
	}
	expect("the next request gets a new token", 200, 6)

	for index := range heldTokens + 5 {
		if _, err := fixture.proxy.tokens.get(t.Context(), mustLoad(t, fixture), fmt.Sprintf("owner/r%d", index), ""); err != nil {
			t.Fatal(err)
		}
	}
	if held := len(fixture.proxy.tokens.held); held > heldTokens {
		t.Fatalf("%d tokens held", held)
	}
}

func mustLoad(t *testing.T, fixture *proxyFixture) *Issuer {
	t.Helper()
	issuer, err := fixture.proxy.load()
	if err != nil {
		t.Fatal(err)
	}
	issuer.client.Transport = fixture.proxy.github
	fixture.set(func() { fixture.mintDelay = 0 })
	return issuer
}

func TestProxyNamesTheMissingInstallation(t *testing.T) {
	fixture := newProxyFixture(t)
	fixture.set(func() { fixture.installed = func(string) bool { return false } })
	response, body := fixture.do(t, "GET", "http://api.github.com/user", nil)
	if response.StatusCode != 404 || !strings.Contains(body, `"message":"subyard-github: GitHub App is not installed`) || !strings.HasPrefix(response.Header.Get(refusalHeader), "no-repo-access ") {
		t.Fatalf("answer = %d %q", response.StatusCode, body)
	}
}

func TestProxyEndsStalledCutAndCancelledTransfers(t *testing.T) {
	fixture := newProxyFixture(t)
	fixture.proxy.idle = 300 * time.Millisecond
	gone := make(chan struct{}, 8)
	fixture.serve(func(w http.ResponseWriter, r *http.Request) {
		flush := http.NewResponseController(w)
		switch r.URL.Path {
		case "/silent":
			<-r.Context().Done()
			gone <- struct{}{}
			// An answer now could overtake the end of the connection.
			panic(http.ErrAbortHandler)
		case "/half":
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "partial")
			_ = flush.Flush()
			<-r.Context().Done()
		case "/cut":
			_, _ = io.WriteString(w, "partial")
			_ = flush.Flush()
			panic(http.ErrAbortHandler)
		case "/slow": // moves, but takes longer than the idle limit
			for range 8 {
				_, _ = io.WriteString(w, ".")
				_ = flush.Flush()
				time.Sleep(100 * time.Millisecond)
			}
		case "/flood":
			_, _ = io.Copy(w, zeros{})
			gone <- struct{}{}
		default:
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				gone <- struct{}{}
				panic(http.ErrAbortHandler)
			}
		}
	})
	wait := func(what string) {
		t.Helper()
		select {
		case <-gone:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: GitHub still sees the request", what)
		}
	}
	if response, body := fixture.do(t, "GET", "http://api.github.com/silent", nil); response.StatusCode != 504 || !strings.Contains(body, "no data moved") {
		t.Fatalf("silent GitHub = %d %q", response.StatusCode, body)
	}
	wait("idle")
	if response, body := fixture.do(t, "GET", "http://api.github.com/slow", nil); response.StatusCode != 200 || body != "........" {
		t.Fatalf("slow transfer = %d %q", response.StatusCode, body)
	}
	for _, path := range []string{"/half", "/cut"} {
		request, _ := http.NewRequest("GET", "http://api.github.com"+path, nil)
		request.Header.Set("Authorization", selectorFor("owner/repo"))
		response, err := fixture.client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.ReadAll(response.Body); err == nil {
			t.Fatalf("%s: a cut transfer looks complete", path)
		}
		response.Body.Close()
	}
	// The yard stops sending, then stops reading.
	reader, writer := io.Pipe()
	defer writer.Close()
	go func() { _, _ = io.WriteString(writer, "start") }()
	if response, _ := fixture.do(t, "POST", "http://api.github.com/upload", reader); response.StatusCode != 504 {
		t.Fatalf("stalled upload = %d", response.StatusCode)
	}
	wait("stalled upload")
	connection, err := net.Dial("unix", fixture.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	fmt.Fprintf(connection, "GET /flood HTTP/1.1\r\nHost: api.github.com\r\nAuthorization: %s\r\n\r\n", selectorFor("owner/repo"))
	wait("stalled reader")

	fixture = newProxyFixture(t) // with the ordinary idle limit
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fixture.serve(func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
		gone <- struct{}{}
	})
	request, _ := http.NewRequestWithContext(ctx, "GET", "http://api.github.com/silent", nil)
	request.Header.Set("Authorization", selectorFor("owner/repo"))
	if _, err := fixture.client().Do(request); err == nil {
		t.Fatal("cancelled request succeeded")
	}
	wait("cancellation")
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { return len(p), nil }
