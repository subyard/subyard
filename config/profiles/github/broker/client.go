package githubbroker

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSocketSuffix = ".local/share/subyard/github.sock"
	maxProtocolInput    = 16 << 10
	maxResponseBody     = 1 << 20
)

// Client talks to the owner-side GitHub broker over its Unix socket.
type Client struct {
	SocketPath string
	Proxy      bool // the yard's wrappers were installed for proxy mode
}

func (client Client) socketPath() (string, error) {
	if client.SocketPath != "" {
		path, err := filepath.Abs(client.SocketPath)
		if err != nil {
			return "", errors.New("cannot resolve GitHub broker socket path")
		}
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("cannot discover home directory")
	}
	return filepath.Join(home, defaultSocketSuffix), nil
}

func (client Client) httpClient(ctx context.Context) (*http.Client, error) {
	socket, err := client.socketPath()
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(dialCtx, "unix", socket)
		},
	}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

func (client Client) request(ctx context.Context, method, path string, body io.Reader) ([]byte, int, error) {
	httpClient, err := client.httpClient(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer httpClient.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, method, "http://github-broker"+path, body)
	if err != nil {
		return nil, 0, errors.New("create broker request")
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, 0, errors.New("connect to GitHub broker")
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBody+1))
	if err != nil {
		return nil, response.StatusCode, errors.New("read broker response")
	}
	if len(payload) > maxResponseBody {
		return nil, response.StatusCode, errors.New("broker response is too large")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// Only broker-owned diagnostics may pass through; never upstream bodies.
		for _, safe := range []error{errRepositoryUnavailable, errInstallationLookup, errTokenRejected, errProxyMode} {
			if strings.TrimSpace(string(payload)) == safe.Error() {
				return nil, response.StatusCode, safe
			}
		}
		return nil, response.StatusCode, errors.New("GitHub broker rejected the request")
	}
	return payload, response.StatusCode, nil
}

func (client Client) token(ctx context.Context, repository string) (Token, error) {
	var selection io.Reader
	if repository != "" {
		if !validRepository(repository) {
			return Token{}, errors.New("invalid GitHub repository; use owner/repo")
		}
		body, _ := json.Marshal(map[string]string{"repository": repository})
		selection = strings.NewReader(string(body))
	}
	body, _, err := client.request(ctx, http.MethodPost, "/token", selection)
	if err != nil {
		return Token{}, err
	}
	var token Token
	if err := json.Unmarshal(body, &token); err != nil {
		return Token{}, errors.New("invalid GitHub broker token response")
	}
	if len(token.Value) > 4096 || !tokenPattern.MatchString(token.Value) || token.ExpiresAt.IsZero() || !token.ExpiresAt.After(time.Now()) {
		return Token{}, errors.New("GitHub broker returned an expired token")
	}
	return token, nil
}

// gitIsRouted reports whether Git sends GitHub addresses to our remote helper.
// The command may enter other directories, so the current one does not count.
func gitIsRouted(ctx context.Context) bool {
	probe := gitCommand(ctx, "ls-remote", "--get-url", "https://github.com/owner/repo")
	probe.Dir = "/"
	address, err := probe.Output()
	return err == nil && strings.HasPrefix(string(address), "subyard-github::")
}

// originalAddresses undoes the managed rewrites for one command, because gh
// recognizes a remote only by the address that Git shows. Git prefers the
// longest insteadOf and, between equal ones, the one in the file. So each rule
// is longer by the first character of the owner. Behind the proxy, HTTPS leads
// to the bridge as in commandSettings. Otherwise the first two settings keep
// .netrc (since Git 2.46) and general authorization headers of the user from
// replacing the broker; a header for a narrower address and a helper passed
// with git -c still can.
func originalAddresses(proxy bool) (settings [][2]string) {
	https := "http://github.com/"
	if !proxy {
		https = "https://github.com/"
		settings = [][2]string{{"http.https://github.com/.proactiveAuth", "basic"}, {"http.https://github.com/.extraHeader", ""}}
	}
	for _, rule := range [][2]string{{https, "https://github.com/"}, {"git@github.com:", "git@github.com:"}, {"ssh://git@github.com/", "ssh://git@github.com/"}} {
		for _, first := range "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz" {
			settings = append(settings, [2]string{"url." + rule[0] + string(first) + ".insteadOf", rule[1] + string(first)})
		}
	}
	return settings
}

// selector stands in for a token in GH_TOKEN and only names the repository. It
// asks first which mode the running broker loaded: one that reports none
// predates the proxy, and this client then stops instead of taking a token.
func (client Client) selector(ctx context.Context, repository string) (string, error) {
	body, _, err := client.request(ctx, http.MethodGet, "/status", nil)
	if err != nil {
		return "", errors.New(bridgeNoBroker)
	}
	var status struct {
		Configured bool   `json:"configured"`
		Mode       string `json:"mode"`
	}
	if json.Unmarshal(body, &status) != nil || status.Mode != accessProxy {
		return "", errors.New(bridgeWrongBroker)
	}
	if !status.Configured {
		return "", errors.New(proxyUnconfigured)
	}
	return selectorPrefix + base64.RawURLEncoding.EncodeToString([]byte(repository)), nil
}

func runChild(ctx context.Context, client Client, command []string, token, repository string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(command) == 0 {
		fmt.Fprintln(stderr, "github-broker: run requires a command")
		return 2
	}
	count := 0
	if raw := os.Getenv("GIT_CONFIG_COUNT"); raw != "" {
		var err error
		count, err = strconv.Atoi(raw)
		if err != nil || count < 0 || count > 256 {
			fmt.Fprintln(stderr, "github-broker: invalid inherited Git configuration count")
			return 2
		}
	}
	environment := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if ok && (key == "GH_TOKEN" || key == "GITHUB_TOKEN" || key == "GIT_CONFIG_COUNT" || (repository != "" && key == "GH_REPO")) {
			continue
		}
		environment = append(environment, entry)
	}
	// Git reads these only for this command and its children. No credential store
	// or user configuration is changed. Store/erase are deliberately no-ops.
	executable, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, "github-broker: cannot locate Git credential client")
		return 1
	}
	socket, err := client.socketPath()
	if err != nil {
		fmt.Fprintln(stderr, "github-broker:", err)
		return 1
	}
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
	helper := "!" + quote(executable) + " _github-client --socket " + quote(socket) + " credential"
	settings := [][2]string{{"credential.https://github.com.helper", ""}, {"credential.https://github.com.helper", helper},
		{"credential.https://github.com.useHttpPath", "true"}}
	var bridge *gitBridge
	if client.Proxy {
		bridge, err = startGitBridge(client, "", false)
		if err != nil {
			fmt.Fprintln(stderr, "github-broker:", err)
			return 1
		}
		defer bridge.close()
		if token != "" { // Git alone gets no gh access
			directory, remove, err := ghConfig(socket)
			if err != nil {
				fmt.Fprintln(stderr, "github-broker:", err)
				return 1
			}
			defer remove()
			environment = append(slices.DeleteFunc(environment, func(entry string) bool { return strings.HasPrefix(entry, "GH_CONFIG_DIR=") }), "GH_CONFIG_DIR="+directory)
		}
		settings = bridge.commandSettings()
		environment = commandEnvironment(environment)
	}
	if filepath.Base(command[0]) != "git" && gitIsRouted(ctx) {
		settings = append(settings, originalAddresses(client.Proxy)...)
	}
	context, _ := json.Marshal(gitRunContext{Version: 1, Socket: socket})
	environment = append(environment, runContext+"="+string(context), "GH_TOKEN="+token, "GIT_CONFIG_COUNT="+strconv.Itoa(count+len(settings)))
	for index, setting := range settings {
		number := strconv.Itoa(count + index)
		environment = append(environment, "GIT_CONFIG_KEY_"+number+"="+setting[0], "GIT_CONFIG_VALUE_"+number+"="+setting[1])
	}
	if repository != "" {
		environment = append(environment, "GH_REPO="+repository)
	}

	process := exec.CommandContext(ctx, command[0], command[1:]...)
	process.Env = environment
	process.Stdin, process.Stdout, process.Stderr = stdin, stdout, stderr
	if err := process.Run(); err != nil {
		if ctx.Err() != nil {
			return 124
		}
		bridge.explain(stderr)
		if client.Proxy && len(command) > 2 && filepath.Base(command[0]) == "gh" &&
			(command[1] == "attestation" || command[1] == "release" && strings.HasPrefix(command[2], "verify")) {
			fmt.Fprintln(stderr, "subyard-github: gh "+command[1]+" "+command[2]+" needs the Sigstore servers, which the broker does not proxy; run it on the owner host or in a yard in token mode")
		}
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return exitError.ExitCode()
		}
		fmt.Fprintln(stderr, "github-broker: command failed")
		return 1
	}
	return 0
}

type credentialInput struct {
	protocol string
	host     string
	path     string
}

func readCredentialInput(input io.Reader) (credentialInput, error) {
	limited := &io.LimitedReader{R: input, N: maxProtocolInput + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 256), maxProtocolInput)
	result := credentialInput{}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			break
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.ContainsAny(key+value, "\r\x00") {
			return credentialInput{}, errors.New("invalid Git credential request")
		}
		switch key {
		case "protocol":
			result.protocol = value
		case "host":
			result.host = value
		case "path":
			result.path = value
		}
	}
	if err := scanner.Err(); err != nil || limited.N == 0 {
		return credentialInput{}, errors.New("Git credential request is too large")
	}
	if result.protocol != "https" || result.host != "github.com" {
		return credentialInput{}, errors.New("GitHub credential helper only supports https://github.com")
	}
	return result, nil
}

func printHelp(output io.Writer) {
	fmt.Fprintln(output, "usage: subyard-github [--socket PATH] run [--repo OWNER/REPO] -- COMMAND [ARGS...]")
	fmt.Fprintln(output, "       subyard-github [--socket PATH] credential get|store|erase")
	fmt.Fprintln(output, "       subyard-github [--socket PATH] status [--runtime|--git]")
	fmt.Fprintln(output, "run supplies GitHub CLI and Git HTTPS authorization only to COMMAND.")
}

// RunClient executes the small user-facing broker client. It never prints a token
// except for the Git credential get protocol's password field on stdout.
func RunClient(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	client := Client{}
	if len(args) > 0 && args[0] == "--proxy" {
		client.Proxy, args = true, args[1:]
	}
	for len(args) > 0 && args[0] == "--socket" {
		if len(args) < 2 || args[1] == "" {
			fmt.Fprintln(stderr, "github-broker: --socket requires a path")
			return 2
		}
		client.SocketPath, args = args[1], args[2:]
	}
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		printHelp(stdout)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	switch args[0] {
	case "run":
		args = args[1:]
		repository := ""
		if len(args) >= 2 && args[0] == "--repo" {
			repository, args = args[1], args[2:]
			if !validRepository(repository) {
				fmt.Fprintln(stderr, "github-broker: invalid GitHub repository; use owner/repo")
				return 2
			}
		}
		if len(args) < 2 || args[0] != "--" {
			fmt.Fprintln(stderr, "github-broker: run requires [--repo OWNER/REPO] -- COMMAND [ARGS...]")
			return 2
		}
		command := args[1:]
		repository, err := commandRepository(ctx, command, repository)
		if err != nil {
			fmt.Fprintln(stderr, "github-broker:", err)
			return 2
		}
		// Direct Git commands authorize at each credential URL. They must not
		// fail first on an unrelated default installation or checkout origin.
		token := Token{}
		if filepath.Base(command[0]) != "git" || repository != "" {
			if client.Proxy {
				token.Value, err = client.selector(ctx, repository)
			} else {
				token, err = client.token(ctx, repository)
			}
		}
		if err != nil {
			fmt.Fprintln(stderr, "github-broker:", err)
			return 1
		}
		return runChild(ctx, client, command, token.Value, repository, stdin, stdout, stderr)
	case "credential":
		if len(args) != 2 || (args[1] != "get" && args[1] != "store" && args[1] != "erase") {
			fmt.Fprintln(stderr, "github-broker: credential requires get, store, or erase")
			return 2
		}
		input, err := readCredentialInput(stdin)
		if err != nil {
			fmt.Fprintln(stderr, "github-broker:", err)
			return 1
		}
		if args[1] != "get" {
			return 0
		}
		// Inside run, Git must not go on to askpass or a prompt. Elsewhere the
		// user's own helpers may follow this one.
		refuse := func(reason any) int {
			fmt.Fprintln(stderr, "github-broker:", reason)
			if os.Getenv(runContext) != "" {
				fmt.Fprintln(stdout, "quit=1")
			}
			return 1
		}
		if client.Proxy {
			return refuse("this yard receives no GitHub tokens; run the command as subyard-github run -- git ...")
		}
		repository := ""
		if input.path != "" {
			repository = strings.TrimSuffix(input.path, ".git")
			if !validRepository(repository) {
				return refuse("invalid GitHub credential repository")
			}
		}
		token, err := client.token(ctx, repository)
		if err != nil {
			return refuse(err)
		}
		fmt.Fprintln(stdout, "protocol=https")
		fmt.Fprintln(stdout, "host=github.com")
		fmt.Fprintln(stdout, "username=x-access-token")
		fmt.Fprintln(stdout, "password="+token.Value)
		fmt.Fprintln(stdout)
		return 0
	case "status":
		if len(args) == 2 && args[1] == "--git" {
			return gitStatus(ctx, stdout)
		}
		if len(args) != 1 && (len(args) != 2 || args[1] != "--runtime") {
			fmt.Fprintln(stderr, "github-broker: status accepts only --runtime")
			return 2
		}
		body, _, err := client.request(ctx, http.MethodGet, "/status", nil)
		if err != nil {
			fmt.Fprintln(stderr, "github-broker:", err)
			return 1
		}
		var status struct {
			Configured *bool  `json:"configured"`
			Protocol   int    `json:"protocol"`
			Executable string `json:"executable_sha256"`
			Mode       string `json:"mode"`
		}
		if json.Unmarshal(body, &status) != nil || status.Configured == nil {
			fmt.Fprintln(stderr, "github-broker: invalid broker status")
			return 1
		}
		if len(args) == 2 {
			clientDigest, identityErr := loadedRuntime()
			if identityErr != nil || status.Protocol != runtimeProtocol || !validRuntimeDigest(status.Executable) {
				fmt.Fprintln(stderr, "github-broker: incompatible broker runtime")
				return 1
			}
			if status.Mode == "" { // a broker older than the proxy
				status.Mode = accessToken
			}
			_ = json.NewEncoder(stdout).Encode(map[string]any{"protocol": status.Protocol, "broker_sha256": status.Executable, "client_sha256": clientDigest, "mode": status.Mode})
		} else {
			_ = json.NewEncoder(stdout).Encode(map[string]any{"configured": status.Configured})
		}
		return 0
	default:
		fmt.Fprintln(stderr, "github-broker: unknown command")
		return 2
	}
}
