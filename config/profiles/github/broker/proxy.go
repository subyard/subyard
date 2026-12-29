package githubbroker

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// In proxy mode the yard sends its GitHub requests here and never receives a
// credential. The broker picks the App token; GitHub enforces what it may do.
const (
	accessToken = "token"
	accessProxy = "proxy"

	// gh accepts attachments only with a token of a known type, hence gho_.
	selectorPrefix = "gho_subyard-proxy."

	proxyHeader       = "Subyard-Proxy"             // on every answer of a broker in proxy mode
	refusalHeader     = "Subyard-Refusal"           // "STATE TEXT": the broker's own refusal
	permissionsHeader = "Subyard-Check-Permissions" // the Git router wants a verdict before refs

	proxyUnconfigured = "GitHub App is not configured on the owner host; run yard profile setup github there"

	// What gh release download --archive accepts, and no other gh command.
	ghArchiveAccept = "application/octet-stream, application/json"

	proxyIdle     = 5 * time.Minute
	proxyGrace    = 10 * time.Second // for the rest of a request after its answer
	proxyRequests = 32
	// Some more connections than requests, so that the owner's check of the broker
	// still gets one when all requests are taken. With every connection taken, idle
	// ones included, it is refused too. Each may hold 2 MiB of unread data.
	proxyConnections = 48
	proxyHeaderBytes = 32 << 10
	proxyRedirects   = 3
	heldTokens       = 64
)

var (
	errRedirectTarget = errors.New("redirect target refused")
	errProxyIdle      = errors.New("no data")
	errProxyMode      = errors.New("this yard's GitHub broker is in proxy mode and gives out no tokens; run yard migrate on the owner host, then repeat the command")
	proxyMethods      = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}
	proxyRequest      = []string{"Accept", "Accept-Encoding", "Content-Type", "Content-Encoding", "User-Agent", "X-Github-Api-Version",
		"Graphql-Features", "X-Github-Next-Global-Id", "Git-Protocol", "Time-Zone", "Prefer", "Content-Md5", "Digest", "Content-Digest", "Repr-Digest"}
	// Without these a request would mean something else; downloads get them too.
	proxyConditions = []string{"Range", "If-Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"}
	// These change what a request does and no GitHub client needs them.
	proxyRefused      = []string{"Content-Range", "X-Http-Method-Override", "X-Http-Method", "X-Method-Override"}
	proxyResponseDrop = []string{"Set-Cookie", "Www-Authenticate", "Alt-Svc", "Strict-Transport-Security", proxyHeader, refusalHeader}
	// A percent sign never matches, so no encoded dot or slash reaches GitHub.
	proxyGitPath = regexp.MustCompile(`^/([A-Za-z0-9-]+/[A-Za-z0-9._-]+)/(info/refs|git-upload-pack|git-receive-pack)$`)
	// Addresses that netip counts as global unicast but no public server uses.
	reservedAddresses = func() (list []netip.Prefix) {
		for _, value := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15",
			"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "::/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/32",
			"2001:db8::/32", "2002::/16", "fec0::/10"} {
			list = append(list, netip.MustParsePrefix(value))
		}
		return list
	}()
)

func publicAddress(address netip.Addr) bool {
	address = address.Unmap()
	return address.IsGlobalUnicast() && !address.IsPrivate() && address.Zone() == "" &&
		!slices.ContainsFunc(reservedAddresses, func(prefix netip.Prefix) bool { return prefix.Contains(address) })
}

// upstreamTransport ignores the proxy variables of the owner's process. The
// guard sees the address of every single dial, after name resolution.
func upstreamTransport(publicOnly bool) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if publicOnly {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			target, err := netip.ParseAddrPort(address)
			if err != nil || !publicAddress(target.Addr()) {
				return errRedirectTarget
			}
			return nil
		}
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Transport{DialContext: dialer.DialContext, Protocols: protocols, TLSHandshakeTimeout: 10 * time.Second,
		DisableCompression: true, IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10}
}

type githubProxy struct {
	load             func() (*Issuer, error)
	github, download http.RoundTripper
	idle             time.Duration
	journal          io.Writer
	tokens           tokenStore
	active           chan struct{} // one entry per request to GitHub
}

func newGitHubProxy(load func() (*Issuer, error)) *githubProxy {
	return &githubProxy{load: load, github: upstreamTransport(false), download: upstreamTransport(true), idle: proxyIdle, journal: os.Stderr, active: make(chan struct{}, proxyRequests)}
}

// refusal is an answer of the broker itself: one line that names the next step.
type refusal struct {
	status      int
	state, text string
}

func (r *refusal) Error() string { return r.text }

func policyRefusal(text string) *refusal { return &refusal{http.StatusForbidden, "refused", text} }

func (proxy *githubProxy) refuse(w http.ResponseWriter, r *http.Request, answer *refusal) {
	method, host := r.Method, r.Host
	if !slices.Contains(proxyMethods, method) {
		method = "other"
	}
	if !slices.Contains([]string{"api.github.com", "uploads.github.com", "github.com", "github-broker"}, host) {
		host = "other"
	}
	fmt.Fprintf(proxy.journal, "github proxy: %s %s: %d %s\n", method, host, answer.status, answer.state)
	w.Header().Set(refusalHeader, answer.state+" "+answer.text)
	if host == "github-broker" {
		http.Error(w, answer.text, answer.status) // the client compares and prefixes it
		return
	}
	if host == "github.com" {
		http.Error(w, "subyard-github: "+answer.text, answer.status)
		return
	}
	writeJSON(w, answer.status, map[string]string{"message": "subyard-github: " + answer.text})
}

// target validates everything the yard controls before a credential is chosen.
func (proxy *githubProxy) target(r *http.Request) (repository, operation string, denied *refusal) {
	if r.URL.IsAbs() || r.URL.Host != "" || !strings.HasPrefix(r.URL.Path, "/") || r.Header.Get("Upgrade") != "" || !slices.Contains(proxyMethods, r.Method) {
		return "", "", policyRefusal("this kind of request is not proxied; use gh or git over HTTPS")
	}
	for _, name := range proxyRefused {
		if len(r.Header.Values(name)) > 0 {
			return "", "", policyRefusal("the header " + name + " is not proxied; send the request without it")
		}
	}
	switch r.Host {
	case "api.github.com", "uploads.github.com":
		for _, segment := range strings.Split(r.URL.Path, "/") {
			if segment == "." || segment == ".." {
				return "", "", policyRefusal("the path contains a dot segment; use the plain API path")
			}
		}
		_, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		encoded, ours := strings.CutPrefix(value, selectorPrefix)
		raw, err := base64.RawURLEncoding.DecodeString(encoded)
		if !ours || err != nil || len(raw) > 0 && !validRepository(string(raw)) {
			return "", "", policyRefusal("the request has no repository selection of the broker; run it as subyard-github run -- gh ...")
		}
		return string(raw), "", nil
	case "github.com":
		match := proxyGitPath.FindStringSubmatch(r.URL.EscapedPath())
		if match == nil {
			return "", "", policyRefusal("only Git fetch and push are proxied on github.com, not Git LFS or web pages; use gh for the API")
		}
		repository, operation = strings.TrimSuffix(match[1], ".git"), "read"
		service, method := match[2], http.MethodPost
		if service == "info/refs" {
			service, _ = strings.CutPrefix(r.URL.RawQuery, "service=")
			if service == r.URL.RawQuery {
				service = ""
			}
			method = http.MethodGet
		} else if r.URL.RawQuery != "" {
			service = ""
		}
		if service == "git-receive-pack" {
			operation = "push"
		} else if service != "git-upload-pack" {
			return "", "", policyRefusal("only the smart Git protocol is proxied; update Git")
		}
		if r.Method != method || !validRepository(repository) {
			return "", "", policyRefusal("invalid Git request; use https://github.com/OWNER/REPO.git")
		}
		if r.Header.Get(permissionsHeader) == "" {
			operation = ""
		}
		return repository, operation, nil
	}
	return "", "", policyRefusal("this host is not proxied; only GitHub itself is")
}

func issueRefusal(err error) *refusal {
	var denied *gitAccessError
	switch {
	case errors.Is(err, errRepositoryUnavailable):
		return &refusal{http.StatusNotFound, "no-repo-access", err.Error() + "; install the App on it or check the name"}
	case errors.As(err, &denied):
		return &refusal{http.StatusForbidden, denied.state, "the GitHub App has no sufficient Contents permission on the repository; grant it in the App settings"}
	case errors.Is(err, errInstallationLookup), errors.Is(err, errTokenRejected):
		return &refusal{http.StatusBadGateway, "unavailable", err.Error() + "; check the App connection on the owner host, then repeat"}
	}
	return &refusal{http.StatusBadGateway, "unavailable", "GitHub did not issue an App token; check the owner host's network and App connection, then repeat"}
}

func (proxy *githubProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(proxyHeader, "1")
	issuer, loadErr := proxy.load()
	if loadErr != nil {
		proxy.tokens.reset("")
	} else {
		issuer.client.Transport = proxy.github
	}
	if r.Host == "github-broker" {
		if r.Method == http.MethodGet && r.URL.Path == "/status" && r.URL.RawQuery == "" {
			serveStatus(w, loadErr == nil, accessProxy)
			return
		}
		proxy.refuse(w, r, &refusal{http.StatusForbidden, "proxy-mode", errProxyMode.Error()})
		return
	}
	repository, operation, denied := proxy.target(r)
	if denied == nil && loadErr != nil {
		denied = &refusal{http.StatusServiceUnavailable, "unavailable", proxyUnconfigured}
	}
	if denied != nil {
		proxy.refuse(w, r, denied)
		return
	}
	select {
	case proxy.active <- struct{}{}:
		defer func() { <-proxy.active }()
	default:
		proxy.refuse(w, r, &refusal{http.StatusServiceUnavailable, "unavailable", fmt.Sprintf("this yard already has %d GitHub requests in progress; repeat the command when some have finished", proxyRequests)})
		return
	}
	controller := http.NewResponseController(w)
	if errors.Join(controller.SetReadDeadline(time.Time{}), controller.SetWriteDeadline(time.Time{})) != nil {
		panic(http.ErrAbortHandler)
	}
	// The server still reads the rest of an unfinished request, and sends the
	// answer only after that.
	defer func() {
		grace := min(proxy.idle, proxyGrace)
		_ = controller.SetReadDeadline(time.Now().Add(grace))
		_ = controller.SetWriteDeadline(time.Now().Add(2 * grace))
	}()
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	timer := time.AfterFunc(proxy.idle, func() {
		cancel(errProxyIdle)
		// The yard's side may be the one that stalls: end its read and write too.
		_ = controller.SetReadDeadline(time.Unix(1, 0))
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
	})
	defer timer.Stop()
	moved := func() { timer.Reset(proxy.idle) }

	exchange := &proxyExchange{proxy: proxy, issuer: issuer, repository: repository, operation: operation, host: r.Host, ctx: ctx}
	request := r.WithContext(ctx)
	request.Body = &movingBody{r.Body, moved}
	(&httputil.ReverseProxy{
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0), // its texts may contain signed URLs
		Transport:     exchange,
		Rewrite: func(out *httputil.ProxyRequest) {
			out.Out.URL = &url.URL{Scheme: "https", Host: r.Host, Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: r.URL.RawQuery}
			out.Out.Host, out.Out.Trailer, out.Out.Header = r.Host, nil, http.Header{}
			for _, name := range slices.Concat(proxyRequest, proxyConditions) {
				if values := r.Header.Values(name); len(values) > 0 {
					out.Out.Header[name] = values
				}
			}
		},
		ModifyResponse: func(response *http.Response) error {
			for _, name := range proxyResponseDrop {
				response.Header.Del(name)
			}
			response.Body = &movingBody{response.Body, moved}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			var answer *refusal
			switch {
			case errors.As(err, &answer):
			case errors.Is(context.Cause(ctx), errProxyIdle):
				answer = &refusal{http.StatusGatewayTimeout, "unavailable", "no data moved for " + proxy.idle.String() + "; check the result on GitHub, then repeat"}
			case r.Context().Err() != nil:
				panic(http.ErrAbortHandler)
			case errors.Is(err, errRedirectTarget):
				answer = &refusal{http.StatusBadGateway, "refused", "GitHub redirected to an address that is not proxied; for a renamed repository use its new name"}
			default:
				answer = &refusal{http.StatusBadGateway, "unavailable", "the owner host lost or could not open the connection to " + exchange.host + "; check the result on GitHub, then repeat"}
			}
			proxy.refuse(w, r, answer)
		},
	}).ServeHTTP(w, request)
}

type movingBody struct {
	io.ReadCloser
	moved func()
}

func (body *movingBody) Read(buffer []byte) (int, error) {
	count, err := body.ReadCloser.Read(buffer)
	if count > 0 {
		body.moved()
	}
	return count, err
}

// proxyExchange sends one rebuilt request with the App token.
type proxyExchange struct {
	proxy                       *githubProxy
	issuer                      *Issuer
	repository, operation, host string
	ctx                         context.Context // without the trace that would pass 1xx answers on
}

func (exchange *proxyExchange) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := exchange.send(request.WithContext(exchange.ctx))
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusSwitchingProtocols {
		response.Body.Close()
		return nil, errors.New("unexpected protocol switch")
	}
	// The transport writes late trailers into its own response, not into a copy.
	answer := *response
	answer.Trailer = nil
	return &answer, nil
}

// anonymous reads a repository without the App as Git itself would. Only a
// public one answers; every other keeps the reason why there is no token. The
// router's permission check is no such read: its next step is the user's login.
func (exchange *proxyExchange) anonymous(request *http.Request) (*http.Response, error) {
	response, err := exchange.proxy.github.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	switch response.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		response.Body.Close()
		return nil, issueRefusal(errRepositoryUnavailable)
	}
	return exchange.follow(request, response)
}

func (exchange *proxyExchange) send(request *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		token, err := exchange.proxy.tokens.get(request.Context(), exchange.issuer, exchange.repository, exchange.operation)
		if err != nil {
			if request.Context().Err() != nil {
				return nil, err
			}
			reads := request.URL.RawQuery == "service=git-upload-pack" || strings.HasSuffix(request.URL.Path, "/git-upload-pack")
			if errors.Is(err, errRepositoryUnavailable) && exchange.host == "github.com" && exchange.operation == "" && reads {
				request.Header.Del("Authorization") // of a first attempt
				return exchange.anonymous(request)
			}
			return nil, issueRefusal(err)
		}
		if exchange.host == "github.com" {
			request.SetBasicAuth("x-access-token", token.Value)
		} else {
			request.Header.Set("Authorization", "Bearer "+token.Value)
		}
		response, err := exchange.proxy.github.RoundTrip(request)
		if err != nil {
			return nil, err
		}
		if response.StatusCode != http.StatusUnauthorized {
			return exchange.follow(request, response)
		}
		exchange.proxy.tokens.drop(token)
		// A body is gone once it was sent, so only a plain read is repeated.
		if attempt == 0 && request.Body == nil && (request.Method == http.MethodGet || request.Method == http.MethodHead) {
			response.Body.Close()
			continue
		}
		if exchange.host == "github.com" { // a 401 would make Git ask for a password
			response.Body.Close()
			return nil, &refusal{http.StatusBadGateway, "unavailable", "GitHub rejected the App token; repeat the command, then check the App connection on the owner host"}
		}
		return response, nil
	}
}

// follow fetches a download that GitHub keeps on another host, without
// credentials. Every other redirect to another host is refused.
func (exchange *proxyExchange) follow(request *http.Request, response *http.Response) (*http.Response, error) {
	for hop := 0; ; hop++ {
		location := response.Header.Get("Location")
		if response.StatusCode < 300 || response.StatusCode > 399 || response.StatusCode == http.StatusNotModified || location == "" {
			return response, nil
		}
		target, err := response.Request.URL.Parse(location)
		if err == nil && hop == 0 && exchange.host != "github.com" && target.Scheme == "https" && target.Host == exchange.host {
			return response, nil // gh follows this one through the broker
		}
		response.Body.Close()
		if err != nil || exchange.host != "api.github.com" || request.Method != http.MethodGet && request.Method != http.MethodHead ||
			hop == proxyRedirects || target.Scheme != "https" || target.User != nil || target.Port() != "" && target.Port() != "443" {
			return nil, errRedirectTarget
		}
		// gh release download --archive recognizes this address and corrects it
		// itself, but only when it follows the redirect.
		if target.Host == "codeload.github.com" && request.Header.Get("Accept") == ghArchiveAccept {
			for _, path := range []*string{&target.Path, &target.RawPath} { // the second keeps an encoded tag name
				segments := strings.SplitN(*path, "/", 5)
				if len(segments) == 5 && (segments[3] == "legacy.zip" || segments[3] == "legacy.tar.gz") {
					segments[3] = strings.TrimPrefix(segments[3], "legacy.")
					*path = strings.Join(segments, "/")
				}
			}
		}
		next := (&http.Request{Method: request.Method, URL: target, Host: target.Host, Header: http.Header{}}).WithContext(request.Context())
		for _, name := range append([]string{"User-Agent"}, proxyConditions...) {
			if values := request.Header.Values(name); len(values) > 0 {
				next.Header[name] = values
			}
		}
		if response, err = exchange.proxy.download.RoundTrip(next); err != nil {
			return nil, err
		}
	}
}

// tokenStore keeps App tokens in memory only, because gh opens a connection
// per request. They belong to one App connection and leave with it.
type tokenStore struct {
	mu         sync.Mutex
	connection string
	held       map[string]*heldToken
}

type heldToken struct {
	minting chan struct{} // one mint at a time
	token   Token
}

func (store *tokenStore) reset(connection string) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.use(connection)
}

// use needs the lock.
func (store *tokenStore) use(connection string) {
	if store.connection != connection {
		store.connection, store.held = connection, nil
	}
}

func (store *tokenStore) get(ctx context.Context, issuer *Issuer, repository, operation string) (Token, error) {
	key := strings.ToLower(repository) + " " + operation
	store.mu.Lock()
	// The connection check and the lookup are one step: a mint of an earlier
	// connection keeps its own entry, which nothing finds any more.
	store.use(issuer.connection)
	entry := store.held[key]
	if entry == nil {
		if store.held == nil || len(store.held) >= heldTokens {
			store.held = map[string]*heldToken{}
		}
		entry = &heldToken{minting: make(chan struct{}, 1)}
		store.held[key] = entry
	}
	store.mu.Unlock()
	select {
	case entry.minting <- struct{}{}:
		defer func() { <-entry.minting }()
	case <-ctx.Done():
		return Token{}, ctx.Err()
	}
	store.mu.Lock()
	token := entry.token
	store.mu.Unlock()
	if token.ExpiresAt.After(issuer.now().Add(5 * time.Minute)) {
		return token, nil
	}
	token, err := issuer.issueRepository(ctx, repository, operation)
	if err == nil {
		store.mu.Lock()
		entry.token = token
		store.mu.Unlock()
	}
	return token, err
}

func (store *tokenStore) drop(token Token) {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, entry := range store.held {
		if entry.token.Value == token.Value {
			entry.token = Token{}
		}
	}
}

func serveStatus(w http.ResponseWriter, configured bool, mode string) {
	status, err := runtimeStatus(configured, mode)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, status)
}
