package githubbroker

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (send roundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return send(request) }

// connectionIssuer mints tokens that name the installation of its connection.
func connectionIssuer(t *testing.T, installation int64, before func()) *Issuer {
	t.Helper()
	key, err := proxyTestKey()
	if err != nil {
		t.Fatal(err)
	}
	issuer := newIssuerWithKey(Config{AppID: "42", InstallationID: installation, PrivateKeyFile: "/unused"}, key)
	issuer.client.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		before()
		body := fmt.Sprintf(`{"token":"ghs_app%d","expires_at":%q}`, installation, time.Now().Add(time.Hour).Format(time.RFC3339))
		return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return issuer
}

func TestProxyNeverMixesAppConnections(t *testing.T) {
	store := &tokenStore{}
	issuers := []*Issuer{connectionIssuer(t, 1, func() {}), connectionIssuer(t, 2, func() {})}
	var group sync.WaitGroup
	stop := time.Now().Add(2 * time.Second)
	for worker := range 16 {
		group.Go(func() {
			want := fmt.Sprintf("ghs_app%d", worker%2+1)
			for time.Now().Before(stop) && !t.Failed() {
				if token, err := store.get(t.Context(), issuers[worker%2], "", ""); err != nil || token.Value != want {
					t.Errorf("a request got the token of another App: %v", err)
				}
			}
		})
	}
	group.Wait()

	// A mint that began before the change ends after it.
	started, finish := make(chan struct{}), make(chan struct{})
	slow := connectionIssuer(t, 3, func() { close(started); <-finish })
	done := make(chan Token)
	go func() { token, _ := store.get(context.Background(), slow, "", ""); done <- token }()
	<-started
	if token, err := store.get(t.Context(), issuers[0], "", ""); err != nil || token.Value != "ghs_app1" {
		t.Fatalf("a mint of the old connection holds the new one up: %v", err)
	}
	close(finish)
	if token := <-done; token.Value != "ghs_app3" {
		t.Fatal("the old request lost its own token")
	}
	if token, err := store.get(t.Context(), issuers[0], "", ""); err != nil || token.Value != "ghs_app1" {
		t.Fatalf("the old mint filled the entry of the new connection: %v", err)
	}
}

func TestProxyEndsAnUnfinishedRequestAfterItsAnswer(t *testing.T) {
	fixture := newProxyFixture(t)
	fixture.proxy.idle = 500 * time.Millisecond
	fixture.set(func() { fixture.installed = func(string) bool { return false } })
	connection, err := net.Dial("unix", fixture.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	fmt.Fprintf(connection, "POST /graphql HTTP/1.1\r\nHost: api.github.com\r\nContent-Length: 100\r\nAuthorization: %s\r\n\r\nhalf", selectorFor("owner/repo"))
	_ = connection.SetReadDeadline(time.Now().Add(10 * time.Second))
	answer, err := io.ReadAll(connection)
	if err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 404") {
		t.Fatalf("the connection stays open: %v %q", err, answer)
	}
}

func TestProxyDropsInformationalAnswersAndTrailers(t *testing.T) {
	fixture := newProxyFixture(t)
	fixture.serve(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "early=1")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Set-Cookie")
		w.Header().Set("Trailer", "Set-Cookie")
		_, _ = io.WriteString(w, "body")
		w.Header().Set("Set-Cookie", "late=1")
		w.Header().Set(http.TrailerPrefix+"X-Late", "1")
	})
	informational := 0
	trace := &httptrace.ClientTrace{Got1xxResponse: func(int, textproto.MIMEHeader) error { informational++; return nil }}
	request, _ := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), "GET", "http://api.github.com/user", nil)
	request.Header.Set("Authorization", selectorFor("owner/repo"))
	response, err := fixture.client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "body" || informational != 0 || len(response.Trailer) != 0 || response.Header.Get(proxyHeader) != "1" {
		t.Fatalf("%v %q: %d informational answers, trailer %v, header %v", err, body, informational, response.Trailer, response.Header)
	}
}

func TestProxyKeepsTheConditionsOfARequest(t *testing.T) {
	fixture := newProxyFixture(t)
	fixture.serve(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "api.github.com" && r.Method == "GET" {
			http.Redirect(w, r, "https://cdn.test/file", http.StatusFound)
		}
	})
	conditions := map[string]string{"If-Match": `"a"`, "If-None-Match": `"b"`, "If-Range": `"c"`, "Range": "bytes=1-",
		"If-Modified-Since": "Mon, 28 Dec 2026 00:00:00 GMT", "If-Unmodified-Since": "Mon, 28 Dec 2026 00:00:01 GMT"}
	for _, method := range []string{"PATCH", "GET"} {
		request, _ := http.NewRequest(method, "http://api.github.com/file", nil)
		request.Header.Set("Authorization", selectorFor("owner/repo"))
		for name, value := range conditions {
			request.Header.Set(name, value)
		}
		response, err := fixture.client().Do(request)
		if err != nil || response.StatusCode != 200 {
			t.Fatal(err, response)
		}
		response.Body.Close()
	}
	if requests := fixture.requests(); len(requests) != 3 {
		t.Fatalf("%d requests", len(requests))
	}
	for _, request := range fixture.requests() {
		for name, value := range conditions {
			if request.Header.Get(name) != value {
				t.Errorf("%s %s lost %s", request.Method, request.Host, name)
			}
		}
	}
}

func TestProxyLimitsRequestsButAnswersStatus(t *testing.T) {
	fixture := newProxyFixture(t)
	release := make(chan struct{})
	fixture.serve(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	var group sync.WaitGroup
	for range 32 {
		group.Go(func() { fixture.do(t, "GET", "http://api.github.com/user", nil) })
	}
	for deadline := time.Now().Add(20 * time.Second); len(fixture.requests()) < 32; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("32 requests do not run at once")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, "GET", "http://api.github.com/user", nil)
	request.Header.Set("Authorization", selectorFor("owner/repo"))
	response, err := fixture.client().Do(request)
	if err != nil || response.StatusCode != 503 || !strings.HasPrefix(response.Header.Get(refusalHeader), "unavailable ") {
		close(release)
		t.Fatalf("one request more = %v %v", response, err)
	}
	response.Body.Close()
	if response, body := fixture.do(t, "GET", "http://github-broker/status", nil); response.StatusCode != 200 || !strings.Contains(body, `"mode":"proxy"`) {
		t.Errorf("status = %d %q", response.StatusCode, body)
	}
	close(release)
	group.Wait()
	if response, _ := fixture.do(t, "GET", "http://api.github.com/user", nil); response.StatusCode != 200 {
		t.Fatalf("finished requests still count: %d", response.StatusCode)
	}
}

func TestProxyReadsWithoutATokenOnlyWhereTheAppIsNotInstalled(t *testing.T) {
	fixture := newProxyFixture(t)
	fixture.set(func() {
		fixture.public = "owner/public"
		fixture.installed = func(string) bool { return false }
	})
	const fetch, push = "service=git-upload-pack", "service=git-receive-pack"
	for _, test := range []struct {
		method, url         string
		lookup              int
		verdict             bool
		want, reachesGitHub int
	}{
		{"GET", "http://github.com/owner/public.git/info/refs?" + fetch, 0, false, 200, 1},
		{"POST", "http://github.com/owner/public.git/git-upload-pack", 0, false, 200, 1},
		{"GET", "http://github.com/owner/secret.git/info/refs?" + fetch, 0, false, 404, 1},
		{"GET", "http://github.com/owner/public.git/info/refs?" + fetch, 0, true, 404, 0},
		{"GET", "http://github.com/owner/public.git/info/refs?" + push, 0, false, 404, 0},
		{"POST", "http://github.com/owner/public.git/git-receive-pack", 0, false, 404, 0},
		{"GET", "http://api.github.com/repos/owner/public?" + fetch, 0, false, 404, 0},
		{"GET", "http://github.com/owner/public.git/info/refs?" + fetch, 500, false, 502, 0},
		{"GET", "http://github.com/owner/public.git/info/refs?" + fetch, 401, false, 502, 0},
	} {
		fixture.set(func() { fixture.lookupStatus = test.lookup })
		before := len(fixture.requests())
		request, _ := http.NewRequest(test.method, test.url, nil)
		request.Header.Set("Authorization", selectorFor("owner/public"))
		if test.verdict {
			request.Header.Set(permissionsHeader, "1")
		}
		response, err := fixture.client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if reached := len(fixture.requests()) - before; response.StatusCode != test.want || reached != test.reachesGitHub || (test.want != 200) != (response.Header.Get(refusalHeader) != "") {
			t.Errorf("%+v = %d, %d requests to GitHub, refusal %q", test, response.StatusCode, reached, response.Header.Get(refusalHeader))
		}
	}
	for _, request := range fixture.requests() {
		if len(request.Header.Values("Authorization")) != 0 {
			t.Fatal("a request without a token carries a credential")
		}
	}
	if fixture.minted() != 0 {
		t.Fatal("a token was minted")
	}
}
