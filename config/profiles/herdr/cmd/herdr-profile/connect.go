package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/adapters/transport"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerinventory"
	"github.com/Subyard/Subyard/internal/shellquote"
)

const guestHelper = "/usr/local/libexec/subyard/herdr-profile"

// The selected yard's settings and the engine's implied consent stay in this
// process: other yards, the SSH trust question and terminals of a Herdr Core
// that hc starts here must not inherit them.
var operatorEnvironment = []string{
	"HOME", "USER", "LOGNAME", "SHELL", "TERM", "COLORTERM", "LANG", "LC_ALL", "PATH",
	"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "SSH_AUTH_SOCK",
}

func command(ctx context.Context, extra []string, program string, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, program, args...)
	command.Env = []string{}
	for _, name := range append(extra, operatorEnvironment...) {
		if value, ok := os.LookupEnv(name); ok {
			command.Env = append(command.Env, name+"="+value)
		}
	}
	return command
}

// yardCommand re-enters yard in the same installation.
func (connector connector) yardCommand(ctx context.Context, args ...string) *exec.Cmd {
	return command(ctx, []string{"SUBYARD_OPERATOR_HOME", "SUBYARD_CONFIG_HOME", "SUBYARD_HOME", "YARD_RUNTIME_ROOT",
		"SUBYARD_OWNER_LOCK_ROOT"}, connector.yard, args...)
}

var machineName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// machine is an entry of `hc machine ls --json`.
type machine struct {
	ID, Name, Target, State string
	// Via marks a machine reached by a command, which Target then holds.
	Via bool
}

// yardRow is the part of `yard yards --json` that connect needs.
type yardRow struct {
	YardRef struct {
		HostID   string `json:"hostId"`
		YardName string `json:"yardName"`
	} `json:"yardRef"`
	AccessKind, YardKind, YardInstanceName, State, Role string
}

func (row yardRow) selector() string { return row.YardRef.HostID + "/" + row.YardRef.YardName }

// connector adds yards to the Herdr Desktop of this computer. hc owns the
// machine list and the yard is only observed over its SSH alias. The yard
// command resolves yards, routes and SSH trust.
type connector struct {
	yard, home, configHome string
	sockets                []string // Where Herdr Core of this computer can listen.
	check                  bool
	disabled               bool // The selected local yard has no herdr profile.
	incus                  bool // This computer has Incus.
	ssh                    string
	stdout, stderr         io.Writer
}

type connectOptions struct{ all, check bool }

func parseConnect(args []string) (connectOptions, error) {
	var options connectOptions
	for _, argument := range args {
		switch argument {
		case "--all":
			options.all = true
		case "--check":
			options.check = true
		case "-y", "--yes":
		default:
			return options, fmt.Errorf("unexpected connect argument %q; use connect [--all] [--check]", argument)
		}
	}
	return options, nil
}

// connect serves the prepare and apply phases of the controller session.
func connect(args []string) error {
	if len(args) == 0 || args[0] != "prepare" && args[0] != "apply" {
		return errors.New("expected a connect phase")
	}
	options, err := parseConnect(args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "Herdr:", err)
		os.Exit(2)
	}
	if args[0] == "prepare" {
		consequences := []string{"add Herdr machines on this computer"}
		if options.check {
			consequences = []string{}
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"schema": "yard.resource-action-assessment.v1",
			"action": "connect", "changed": !options.check, "consequences": consequences})
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	connector := connector{yard: os.Getenv("SUBYARD_DISPATCH_PATH"), home: home, configHome: os.Getenv("SUBYARD_CONFIG_HOME"), check: options.check, ssh: "ssh",
		sockets: localCoreSockets(home), stdout: os.Stdout, stderr: os.Stderr}
	// Only the owner knows the profiles of a remote yard.
	connector.disabled = os.Getenv("ACCESS_KIND") != "remote" && !slices.Contains(strings.Fields(os.Getenv("ENVIRONMENT_PROFILES")), "herdr")
	_, incusErr := exec.LookPath("incus")
	connector.incus = incusErr == nil
	if options.all {
		return connector.connectAll()
	}
	return connector.connectSelected()
}

// yards lists every known yard. An unavailable owner is reported by the yard
// command itself and makes the list incomplete.
func (connector connector) yards() (rows []yardRow, complete bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command := connector.yardCommand(ctx, "yards", "--json")
	command.Stderr = connector.stderr
	output, err := command.Output()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, false, fmt.Errorf("list yards: %w", err)
	}
	if json.Unmarshal(output, &rows) != nil {
		return nil, false, errors.New("the yard list is unavailable")
	}
	return rows, err == nil, nil
}

// connectAll runs connect for each yard as its own command, so every yard gets
// its own route and trust checks and a failed one does not stop the others.
func (connector connector) connectAll() error {
	rows, complete, err := connector.yards()
	if err != nil {
		return err
	}
	failed := 0
	if !complete {
		failed++
	}
	for _, row := range rows {
		if reason := connector.notConnectable(row); reason != "" {
			fmt.Fprintf(connector.stdout, "%s: skipped: %s\n", row.selector(), reason)
			continue
		}
		arguments := []string{"-Y", row.selector(), "herdr", "connect"}
		if connector.check {
			arguments = append(arguments, "--check")
		}
		command := connector.yardCommand(context.Background(), arguments...)
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, connector.stdout, connector.stderr
		if err := command.Run(); err != nil {
			failed++
			fmt.Fprintf(connector.stderr, "%s: failed\n", row.selector())
		}
	}
	if failed != 0 {
		return errors.New("some yards were not connected")
	}
	return nil
}

// notConnectable names a listed yard that has nothing to connect to. Every
// computer lists its default yard, also one that only controls remote yards.
func (connector connector) notConnectable(row yardRow) string {
	switch {
	case row.Role != "":
		return "infrastructure service yard"
	case row.YardKind != "container":
		return "Herdr supports container yards only"
	case row.State == "NOT_CREATED":
		return "yard is not created"
	case connector.absent(row):
		return "this computer has no Incus and no yard of its own"
	}
	return ""
}

// absent recognizes the default yard of a computer that has none. A yard that
// was ever set up here has an identity record: such a yard, or one whose Incus
// is only broken, is not absent.
func (connector connector) absent(row yardRow) bool {
	if row.AccessKind != "local" || row.State != "UNKNOWN" || connector.incus {
		return false
	}
	id, err := config.ReadYardID(connector.configHome, row.YardRef.YardName)
	return err == nil && id == ""
}

func (connector connector) connectSelected() error {
	rows, _, err := connector.yards()
	if err != nil {
		return err
	}
	name, host := os.Getenv("YARD_NAME"), ""
	if os.Getenv("ACCESS_KIND") == "remote" {
		name = os.Getenv("OWNER_YARD_NAME")
		if host, err = ownerHostID(); err != nil {
			return fmt.Errorf("identify the owner of the selected yard: %w", err)
		}
	}
	if name == "" {
		name = "default"
	}
	for _, row := range rows {
		if row.YardRef.YardName == name && (host == "" && row.AccessKind == "local" || row.YardRef.HostID == host) {
			result, err := connector.connectYard(row, os.Getenv("SSH_HOST"))
			if err != nil {
				return fmt.Errorf("%s: %w", row.selector(), err)
			}
			fmt.Fprintf(connector.stdout, "%s: %s\n", row.selector(), result)
			return nil
		}
	}
	return errors.New("the selected yard is not in the current yard list; see yard yards")
}

// ownerHostID asks the owner of the selected remote yard who it is, over the
// route that yard selected and trusts. The yard list names the owner's address
// only for some registrations, and one owner can have several addresses.
func ownerHostID() (string, error) {
	var owner []string
	if err := json.Unmarshal([]byte(os.Getenv("SUBYARD_RESOURCE_SESSION_TRANSPORT")), &owner); err != nil || len(owner) < 2 {
		return "", errors.New("the owner transport is unavailable")
	}
	// The last word is the remote command.
	owner[len(owner)-1] = shellquote.Word("exec yard rpc --stdio")
	client := ownerinventory.Client{Transport: transport.Process{Program: owner[0], Arguments: owner[1:],
		Env: command(context.Background(), nil, owner[0]).Env, Timeout: 20 * time.Second}}
	inventory, err := client.Fetch(context.Background(), "")
	return inventory.HostID, err
}

// connectYard compares the yard's Core with this computer's machines and adds
// the yard. An existing machine is never changed or replaced.
func (connector connector) connectYard(row yardRow, alias string) (string, error) {
	var profileErr error
	if connector.disabled {
		profileErr = fmt.Errorf("the herdr profile is disabled in this yard; yard -Y %s herdr up enables it and starts Herdr", row.selector())
	}
	if reason := connector.notConnectable(row); reason != "" {
		if connector.absent(row) {
			return "", errors.New(reason + "; select a yard with -Y HOST/YARD, or use --all")
		}
		return "", domain.CollectRefusals(errors.New(reason), profileErr)
	}
	var core *coreStatus
	var coreErr error
	if row.State == "UNKNOWN" {
		coreErr = fmt.Errorf("the yard's state is unknown, because Incus on its owner does not answer; see yard -Y %s status", row.selector())
	} else if row.State != "RUNNING" {
		coreErr = fmt.Errorf("the yard is %s; run yard -Y %s start", row.State, row.selector())
	} else if !connector.disabled {
		core, coreErr = connector.yardCore(row, alias)
	}
	// hc starts a stopped local Core, so --check does not ask it then.
	hc, hcErr := findHC(connector.home)
	known := hcErr == nil && (!connector.check || slices.ContainsFunc(connector.sockets, listening))
	var machines []machine
	var listErr error
	if known {
		machines, listErr = listMachines(hc, connector.home)
	}
	if core != nil {
		for _, entry := range machines {
			if entry.ID == core.Core.ID {
				return fmt.Sprintf("unchanged: already Herdr machine %s through %s", entry.Name, entry.Target), nil
			}
		}
	}
	name := strings.ToLower(row.YardRef.HostID + "-" + row.YardRef.YardName)
	var nameErr error
	if !machineName.MatchString(name) {
		nameErr = fmt.Errorf("%q is not a Herdr machine name (at most 32 characters of a-z, 0-9, '.', '_' and '-'); add the yard under another name: hc machine add %s --name NAME", name, alias)
	}
	var conflicts []error
	if core != nil {
		for _, entry := range machines {
			switch {
			case !entry.Via && entry.Target == alias:
				conflicts = append(conflicts, fmt.Errorf("Herdr machine %s uses this yard's SSH alias but was added for an earlier Core; remove it with hc machine rm %s, then retry", entry.Name, entry.Name))
			case entry.Name == name:
				conflicts = append(conflicts, fmt.Errorf("Herdr machine %s already connects to %s; rename it with hc machine rename %s NAME, then retry", name, entry.Target, name))
			}
		}
	}
	if err := domain.CollectRefusals(append(conflicts, hcErr, profileErr, coreErr, listErr, nameErr)...); err != nil {
		return "", err
	}
	if connector.check {
		note := ""
		if !known {
			note = "; existing machines are checked when connect starts Herdr Core on this computer"
		}
		return fmt.Sprintf("would add Herdr machine %s through SSH alias %s%s", name, alias, note), nil
	}
	if _, err := runHC(hc, connector.home, "machine", "add", alias, "--name", name, "--json"); err != nil {
		return "", fmt.Errorf("add Herdr machine %s: %w", name, err)
	}
	return fmt.Sprintf("added Herdr machine %s through SSH alias %s", name, alias), nil
}

// localCoreSockets lists where hc starts a Core: in the runtime directory, or in
// the state directory of a login without one. While Core runs at any of them, hc
// connects to it or names the mismatch, and starts no other.
func localCoreSockets(home string) []string {
	sockets := []string{
		fmt.Sprintf("/run/user/%d/herdr-core/default.sock", os.Getuid()),
		filepath.Join(home, ".local", "state", "herdr-core", "default", "default.sock"),
	}
	if runtime := os.Getenv("XDG_RUNTIME_DIR"); runtime != "" {
		sockets = append(sockets, filepath.Join(runtime, "herdr-core", "default.sock"))
	}
	return sockets
}

// listening reports a running local Core, whatever its protocol: only hc talks to it.
func listening(socket string) bool {
	connection, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		return false
	}
	connection.Close()
	return true
}

// yardCore observes the yard's Core without starting it: an hc that connects
// would start one outside the developer's login environment.
func (connector connector) yardCore(row yardRow, alias string) (*coreStatus, error) {
	if !domain.SafeSSHTarget(alias) {
		return nil, errors.New("the yard has no SSH alias on this computer")
	}
	output, err := connector.probe(alias)
	if err != nil && strings.Contains(err.Error(), "Host key verification failed") {
		if connector.check {
			return nil, fmt.Errorf("the yard's SSH key is not trusted yet; connect without --check asks to trust it, or run yard -Y %s shell", row.selector())
		}
		// The yard command shows the key and asks, as for any first connection.
		command := connector.yardCommand(context.Background(), "-Y", row.selector(), "shell", "--", "true")
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, connector.stderr, connector.stderr
		if err := command.Run(); err != nil {
			return nil, errors.New("the yard's SSH key was not trusted")
		}
		output, err = connector.probe(alias)
	}
	up := "run yard -Y " + row.selector() + " herdr up"
	host, status, _ := bytes.Cut(output, []byte("\n"))
	var exit *exec.ExitError
	switch {
	case len(host) != 0 && string(host) != row.YardInstanceName:
		return nil, fmt.Errorf("SSH alias %s reaches %q instead of the yard", alias, host)
	case errors.As(err, &exit) && exit.ExitCode() == 78:
		return nil, errors.New("Herdr is not installed in the yard; " + up)
	case err != nil && strings.Contains(err.Error(), "Could not resolve hostname "+alias) && row.AccessKind == "remote":
		return nil, fmt.Errorf("this computer has no route into the yard; run yard remote add NAME %s --yard %s", os.Getenv("OWNER_ENDPOINT"), row.YardRef.YardName)
	case err != nil:
		return nil, fmt.Errorf("observe the yard's Herdr Core over SSH: %w", err)
	}
	var core *coreStatus
	if err := json.Unmarshal(status, &core); err != nil {
		return nil, errors.New("the yard returned an invalid Herdr Core status")
	}
	if core == nil {
		if row.AccessKind == "remote" {
			return nil, errors.New("Herdr Core is stopped in the yard, or its herdr profile is disabled; " + up)
		}
		return nil, errors.New("Herdr Core is stopped in the yard; " + up)
	}
	if core.Core.ID == "" {
		return nil, errors.New("the yard returned an incomplete Herdr Core status")
	}
	return core, nil
}

func (connector connector) probe(alias string) ([]byte, error) {
	return runBounded("", 20*time.Second, connector.ssh, "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5",
		"-o", "ForwardAgent=no", "-o", "ForwardX11=no", "-o", "ClearAllForwardings=yes", alias, "--",
		"hostname; test -x "+guestHelper+" || exit 78; exec "+guestHelper+" observe")
}

// findHC prefers the location that Herdr's installers use.
func findHC(home string) (string, error) {
	candidates := []string{filepath.Join(home, ".local/bin/hc")}
	if path, err := exec.LookPath("hc"); err == nil {
		candidates = append(candidates, path)
	}
	for _, path := range candidates {
		if output, err := runBounded(home, 10*time.Second, path, "--version"); err == nil && bytes.HasPrefix(output, []byte("hc ")) {
			return path, nil
		}
	}
	return "", errors.New("Herdr (hc) is not installed on this computer; run yard herdr connect on the computer with Herdr Desktop, or install Herdr here")
}

func listMachines(hc, home string) ([]machine, error) {
	output, err := runHC(hc, home, "machine", "ls", "--json")
	if err != nil {
		return nil, fmt.Errorf("list Herdr machines: %w", err)
	}
	var list struct{ Machines *[]machine }
	if err := json.Unmarshal(output, &list); err != nil || list.Machines == nil {
		return nil, errors.New("hc returned an invalid machine list")
	}
	return *list.Machines, nil
}

// runHC returns hc's own reason and hint for a refused command.
func runHC(hc, home string, args ...string) ([]byte, error) {
	output, err := runBounded(home, 90*time.Second, hc, args...)
	if err == nil {
		return output, nil
	}
	var reply struct {
		Error struct{ Message, Hint string }
	}
	// hc writes a refusal to stderr as JSON.
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(bytes.TrimSpace(output)) == 0 {
		output = exit.Stderr
	}
	if json.Unmarshal(output, &reply) == nil && reply.Error.Message != "" {
		if reply.Error.Hint != "" {
			return nil, fmt.Errorf("%s (%s)", reply.Error.Message, reply.Error.Hint)
		}
		return nil, errors.New(reply.Error.Message)
	}
	return nil, err
}

func runBounded(dir string, timeout time.Duration, program string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	command := command(ctx, nil, program, args...)
	command.Dir = dir
	command.WaitDelay = time.Second
	output, err := command.Output()
	if ctx.Err() != nil {
		return nil, errors.New("timed out")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if detail := lastLine(exit.Stderr); detail != "" {
			return output, fmt.Errorf("%s: %w", detail, err)
		}
	}
	return output, err
}

func lastLine(text []byte) string {
	lines := strings.Split(strings.TrimSpace(strings.ToValidUTF8(string(text), "?")), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
