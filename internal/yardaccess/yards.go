package yardaccess

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"golang.org/x/crypto/ssh"
)

const (
	// yardMarker starts the comment of a line that lets another yard of the
	// host in. It differs from marker, whose lines yard init rewrites to the
	// relay's address, also in releases that do not know this one.
	yardMarker  = "subyard-yard-access:"
	yardOptions = `",no-agent-forwarding,no-port-forwarding,no-X11-forwarding `

	// guestSSHRoot holds the two files that Subyard keeps as a whole in a yard
	// that may enter others. The client reads the configuration before
	// 50-subyard-agent.conf, whose agent would otherwise win.
	guestSSHRoot   = "/etc/ssh"
	configFile     = "ssh_config.d/40-subyard-yards.conf"
	knownHostsFile = "subyard-yards.known_hosts"
	// ClientConfig is the configuration file inside the yard.
	ClientConfig = guestSSHRoot + "/" + configFile
)

var (
	yardLinePattern = regexp.MustCompile(`^from="([0-9.]{7,15})` + regexp.QuoteMeta(yardOptions))
	aliasPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	targetPattern   = regexp.MustCompile(`(?m)^# yard (\S{36}) (ssh-ed25519 [A-Za-z0-9+/=]{1,128})\nHost (\S{1,128})\n    HostName (\S{7,15})\n    User (\S{1,32})\n`)
)

// YardKey is the name of the key file in ~/.ssh that one yard uses to enter
// the yard with this stable ID.
func YardKey(target string) string { return "subyard-" + target }

// yardRef is what the comment of a line names; source is set only for a line
// this package could have written.
type yardRef struct{ id, name, source string }

// YardEntry is one line that admits another yard, safe to show.
type YardEntry struct {
	// Yard is the yard's name when access was given, or its current one.
	Yard        string `json:"yard"`
	Fingerprint string `json:"fingerprint"`
	Type        string `json:"type"`
	// Source is absent when the line was changed.
	Source string `json:"source,omitempty"`
	Status string `json:"status"`
	// ID is the yard's stable ID, empty when the line has none.
	ID string `json:"-"`
}

func renderYard(source, id, name string, key Key) string {
	return `from="` + source + yardOptions + key.text + " " + yardMarker + id + ":" + name
}

func (line *line) readYard(comment string) {
	named, marked := strings.CutPrefix(comment, yardMarker)
	if !marked {
		return
	}
	id, name, _ := strings.Cut(named, ":")
	line.yard = &yardRef{name: name}
	if domain.YardIDShape(id) {
		line.yard.id = id
	}
	options := yardLinePattern.FindSubmatch(line.raw)
	if options == nil || line.yard.id == "" || !domain.SafeName(name) {
		return
	}
	source := string(options[1])
	if address, err := netip.ParseAddr(source); err == nil && address.Is4() &&
		string(bytes.TrimSuffix(line.raw, []byte("\n"))) == renderYard(source, id, name, *line.key) {
		line.yard.source = source
	}
}

func (line line) yardEntry() YardEntry {
	entry := YardEntry{Yard: Printable(line.yard.name), ID: line.yard.id, Fingerprint: line.key.Fingerprint,
		Type: line.key.Type, Source: line.yard.source, Status: StatusActive}
	if line.yard.source == "" {
		entry.Status = StatusChanged
	}
	return entry
}

// Yards lists the lines that admit other yards, up to a fixed number. Whether
// an intact line still works depends on the host, which the caller knows.
func (file File) Yards() []YardEntry {
	entries := []YardEntry{}
	for _, line := range file.lines("") {
		if line.yard != nil && len(entries) < maxEntries {
			entries = append(entries, line.yardEntry())
		}
	}
	return entries
}

// YardChange is the planned contents of the file for one source yard.
type YardChange struct {
	Change
	// Yards are the yard's lines before the change.
	Yards []YardEntry
}

// WithoutYard plans the removal of the lines that owns selects. The change is
// Unmarked when a line that stays, whatever its marker, has one of their keys
// or fingerprint, the yard's own key, which is empty when unknown.
func (file File) WithoutYard(owns func(YardEntry) bool, fingerprint string) YardChange {
	var change YardChange
	var kept []string
	for _, line := range file.lines("") {
		if line.yard != nil && owns(line.yardEntry()) {
			change.Yards = append(change.Yards, line.yardEntry())
			continue
		}
		change.next = append(change.next, line.raw...)
		if line.key != nil {
			kept = append(kept, line.key.Fingerprint)
		}
	}
	change.Changed = len(change.Yards) != 0
	change.Unmarked = slices.Contains(kept, fingerprint) || slices.ContainsFunc(change.Yards, func(entry YardEntry) bool {
		return slices.Contains(kept, entry.Fingerprint)
	})
	return change
}

// WithYard plans exactly one line for the yard, in place of those owns selects.
func (file File) WithYard(id, name, source string, key Key, owns func(YardEntry) bool) YardChange {
	change := file.WithoutYard(owns, key.Fingerprint)
	want := renderYard(source, id, name, key) + "\n"
	if len(change.Yards) == 1 && bytes.Contains(append([]byte("\n"), file.contents...), []byte("\n"+want)) {
		change.Changed, change.next = false, file.contents
		return change
	}
	if len(change.next) != 0 && !bytes.HasSuffix(change.next, []byte("\n")) {
		change.next = append(change.next, '\n')
	}
	change.next = append(change.next, want...)
	change.Changed = true
	return change
}

// Target is one yard that another yard may enter.
type Target struct {
	ID, Alias, Address, User string
	HostKey                  Key
}

// CheckAlias refuses an SSH alias that cannot stand in another yard's client
// configuration.
func CheckAlias(alias string) error {
	if !aliasPattern.MatchString(alias) {
		return fmt.Errorf("SSH_HOST %q cannot be an alias in another yard; use letters, digits, dots, underscores and hyphens", Printable(alias))
	}
	return nil
}

// Check refuses a value that cannot stand in the client configuration.
func (target Target) Check() error {
	address, err := netip.ParseAddr(target.Address)
	switch {
	case !domain.YardIDShape(target.ID) || !domain.SafeName(target.User) || err != nil || !address.Is4():
		return errors.New("the yard's ID, address or developer account is invalid")
	case target.HostKey.Type != ssh.KeyAlgoED25519:
		return errors.New("the yard has no ed25519 SSH host key")
	}
	return CheckAlias(target.Alias)
}

func (target Target) render() string {
	return "# yard " + target.ID + " " + target.HostKey.text + `
Host ` + target.Alias + `
    HostName ` + target.Address + `
    User ` + target.User + `
    Port 22
    IdentityFile ~/.ssh/` + YardKey(target.ID) + `
    IdentitiesOnly yes
    IdentityAgent none
    PreferredAuthentications publickey
    ForwardAgent no
    HostKeyAlias ` + YardKey(target.ID) + `
    StrictHostKeyChecking yes
    UserKnownHostsFile ` + guestSSHRoot + "/" + knownHostsFile + `
    GlobalKnownHostsFile /dev/null
    UpdateHostKeys no
`
}

// Client is one read of the files through which a yard enters others.
type Client struct {
	config, knownHosts rootFile
	// Targets are the blocks this package wrote; anything else in the files is
	// dropped by the next write.
	Targets []Target
}

type rootFile struct {
	contents []byte
	present  bool
}

func (file rootFile) digest() string { return File(file).digest() }

func parseTargets(contents []byte) []Target {
	var targets []Target
	for _, match := range targetPattern.FindAllSubmatchIndex(contents, maxEntries) {
		field := func(index int) string { return string(contents[match[2*index]:match[2*index+1]]) }
		key, err := ParseKey(field(2))
		target := Target{ID: field(1), HostKey: key, Alias: field(3), Address: field(4), User: field(5)}
		if err == nil && target.Check() == nil && bytes.HasPrefix(contents[match[0]:], []byte(target.render())) &&
			!slices.ContainsFunc(targets, func(other Target) bool { return other.ID == target.ID || other.Alias == target.Alias }) {
			targets = append(targets, target)
		}
	}
	return targets
}

// renderClient returns both files for the targets; no target needs no file.
func renderClient(targets []Target) (config, knownHosts []byte) {
	if len(targets) == 0 {
		return nil, nil
	}
	targets = slices.Clone(targets)
	slices.SortFunc(targets, func(a, b Target) int { return strings.Compare(a.ID, b.ID) })
	config = []byte("# Managed by Subyard as a whole. Change it with yard access add and revoke --from-yard.\n")
	for _, target := range targets {
		config = append(config, target.render()...)
		knownHosts = append(knownHosts, YardKey(target.ID)+" "+target.HostKey.text+"\n"...)
	}
	return append(config, "Match all\n"...), knownHosts
}

// Holds reports whether both files have exactly the targets.
func (client Client) Holds(targets []Target) bool {
	config, knownHosts := renderClient(targets)
	return bytes.Equal(client.config.contents, config) && client.config.present == (config != nil) &&
		bytes.Equal(client.knownHosts.contents, knownHosts) && client.knownHosts.present == (knownHosts != nil)
}

// Digest identifies the observed files.
func (client Client) Digest() string { return client.config.digest() + client.knownHosts.digest() }

const (
	// The root scripts change only files of directories that root alone can
	// write, and replace a file by a rename, which follows no link.
	locateRoot = `
file="$1/$2"; dir="$(dirname -- "$file")"
for parent in "$1" "$dir"; do
  { [ ! -L "$parent" ] && [ -d "$parent" ] && [ -O "$parent" ] && [ -z "$(find "$parent" -maxdepth 0 -perm /022)" ]; } || exit 41
done
if [ -L "$file" ]; then exit 40; fi
if [ -e "$file" ]; then { [ -f "$file" ] && [ -O "$file" ]; } || exit 41; fi
shift 2
`
	readRootScript = locateRoot + `
[ -e "$file" ] || exit 42
head -c "$1" -- "$file"`
	writeRootScript = locateRoot + `
umask 022
` + replaceFile
	removeRootScript = locateRoot + `rm -f -- "$file"`

	locateKey = locateDir + `
key="$dir/$1"
`
	// A key that ssh-keygen cannot read without a passphrase counts as absent.
	// Only its public half leaves the yard.
	readKeyScript = locateKey + `
if [ -L "$key" ]; then exit 40; fi
[ -f "$key" ] && [ -O "$key" ] || exit 42
public="$(ssh-keygen -y -P '' -f "$key" < /dev/null 2>/dev/null)" || exit 42
printf %s "$public" | head -c 16384`
	createKeyScript = locateKey + `
umask 077
[ -d "$dir" ] || mkdir -- "$dir"
next="$dir/.$1.new"
rm -f -- "$next" "$next.pub"
trap 'rm -f -- "$next" "$next.pub"' EXIT
ssh-keygen -q -t ed25519 -N '' -C "$1" -f "$next" < /dev/null > /dev/null
mv -fT -- "$next.pub" "$key.pub"
mv -fT -- "$next" "$key"`
	removeKeyScript = locateKey + `rm -f -- "$key" "$key.pub"`

	hostKeyScript = `head -c 1024 /etc/ssh/ssh_host_ed25519_key.pub`
	loginScript   = `exec ssh -n -T -o BatchMode=yes -o ConnectTimeout=5 -o ControlMaster=no -o ControlPath=none -o LogLevel=ERROR -- "$1" true > /dev/null`
)

func guestError(what string, result ports.InstanceExecResult, err error) error {
	switch result.ExitCode {
	case exitLink:
		return fmt.Errorf("%s is a symbolic link, which is not followed", what)
	case exitForeign:
		return fmt.Errorf("%s has another owner or type, or its directory cannot be opened or is open to changes by others", what)
	case exitChanged:
		return domain.ErrPlanStale
	case 0:
		if err == nil {
			return nil
		}
		return fmt.Errorf("manage %s: %w", what, err)
	}
	return fmt.Errorf("manage %s: %w", what, &ports.GuestExitError{Code: result.ExitCode})
}

func readRoot(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, name string) (rootFile, error) {
	what := "the yard's " + guestSSHRoot + "/" + name
	result, err := runAs(ctx, executor, yard, "", nil, readRootScript, guestSSHRoot, name, strconv.Itoa(maxFileBytes+1))
	if result.ExitCode == exitAbsent {
		return rootFile{}, nil
	}
	if err := guestError(what, result, err); err != nil {
		return rootFile{}, err
	}
	if len(result.Stdout) > maxFileBytes {
		return rootFile{}, fmt.Errorf("%s is larger than 256 KiB; delete it", what)
	}
	return rootFile{contents: result.Stdout, present: true}, nil
}

func (file rootFile) write(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, name string, next []byte) error {
	if bytes.Equal(file.contents, next) && file.present == (next != nil) {
		return nil
	}
	what := "the yard's " + guestSSHRoot + "/" + name
	script, arguments := writeRootScript, []string{guestSSHRoot, name, file.digest(), digest(next)}
	if next == nil {
		script, arguments = removeRootScript, []string{guestSSHRoot, name}
	} else if len(next) > maxFileBytes {
		return fmt.Errorf("%s would become larger than 256 KiB", what)
	}
	result, err := runAs(ctx, executor, yard, "", next, script, arguments...)
	return guestError(what, result, err)
}

// ReadClient returns the files through which the yard enters others.
func ReadClient(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context) (Client, error) {
	var client Client
	var configErr, hostsErr error
	client.config, configErr = readRoot(ctx, executor, yard, configFile)
	client.knownHosts, hostsErr = readRoot(ctx, executor, yard, knownHostsFile)
	client.Targets = parseTargets(client.config.contents)
	return client, domain.CollectRefusals(configErr, hostsErr)
}

// Write replaces both files. The host keys come first, so a new block never
// stands without its pin.
func (client Client) Write(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, targets []Target) error {
	config, knownHosts := renderClient(targets)
	if err := client.knownHosts.write(ctx, executor, yard, knownHostsFile, knownHosts); err != nil {
		return err
	}
	return client.config.write(ctx, executor, yard, configFile, config)
}

func keyFile(target string) string { return "the yard's ~/.ssh or its " + YardKey(target) }

// ReadYardKey returns the public half of the yard's key for target, or false
// when it has no usable one.
func ReadYardKey(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, target string) (Key, bool, error) {
	result, err := runAs(ctx, executor, yard, yard.DevUser, nil, readKeyScript, YardKey(target))
	if result.ExitCode == exitAbsent {
		return Key{}, false, nil
	}
	if err := guestError(keyFile(target), result, err); err != nil {
		return Key{}, false, err
	}
	key, err := ParseKey(string(bytes.TrimSuffix(result.Stdout, []byte("\n"))))
	if err != nil || key.Type != ssh.KeyAlgoED25519 {
		return Key{}, false, nil
	}
	return key, true, nil
}

// CreateYardKey makes the key pair in the yard, as its developer, in place of
// an unusable one.
func CreateYardKey(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, target string) (Key, error) {
	result, err := runAs(ctx, executor, yard, yard.DevUser, nil, createKeyScript, YardKey(target))
	if err := guestError(keyFile(target), result, err); err != nil {
		return Key{}, err
	}
	key, found, err := ReadYardKey(ctx, executor, yard, target)
	if err == nil && !found {
		err = errors.New("the yard's new SSH key cannot be read back")
	}
	return key, err
}

// RemoveYardKey deletes the key pair.
func RemoveYardKey(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, target string) error {
	result, err := runAs(ctx, executor, yard, yard.DevUser, nil, removeKeyScript, YardKey(target))
	return guestError(keyFile(target), result, err)
}

// ReadHostKey returns the yard's SSH host key through Incus.
func ReadHostKey(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context) (Key, error) {
	refusal := fmt.Errorf("yard %s has no readable ed25519 SSH host key; run yard init", yard.YardName)
	result, err := runAs(ctx, executor, yard, "", nil, hostKeyScript)
	if err != nil {
		return Key{}, fmt.Errorf("%w: %w", refusal, err)
	}
	line, _, _ := bytes.Cut(result.Stdout, []byte("\n"))
	key, err := ParseKey(string(line))
	if err != nil || key.Type != ssh.KeyAlgoED25519 {
		return Key{}, refusal
	}
	return key, nil
}

// Login proves that the yard's developer enters target through its alias,
// with the client configuration that every program there uses. A restarted
// target needs time, so it tries until the limit.
func Login(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, alias string, limit time.Duration) error {
	return poll(ctx, limit, func(ctx context.Context) error {
		result, err := runAs(ctx, executor, yard, yard.DevUser, nil, loginScript, alias)
		if err == nil && result.ExitCode == 0 {
			return nil
		}
		// Both yards can choose this text.
		lines := strings.Split(strings.TrimSpace(string(result.Stderr)), "\n")
		if reason := Printable(lines[len(lines)-1]); reason != "" {
			return fmt.Errorf("ssh %s fails in the yard: %q", alias, reason)
		}
		return fmt.Errorf("ssh %s fails in the yard: %w", alias, err)
	})
}

// WaitGuest waits until commands run in a yard that was just started.
func WaitGuest(ctx context.Context, executor ports.InstanceExecutor, yard domain.Context, limit time.Duration) error {
	return poll(ctx, limit, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		_, err := executor.Exec(ctx, yard.IncusProject, yard.YardInstanceName, ports.InstanceExecRequest{Command: []string{"true"}})
		if err != nil {
			return fmt.Errorf("yard %s runs no commands after its start: %w", yard.YardName, err)
		}
		return nil
	})
}

func poll(ctx context.Context, limit time.Duration, try func(context.Context) error) error {
	deadline := time.Now().Add(limit)
	for {
		err := try(ctx)
		if err == nil || ctx.Err() != nil || !time.Now().Before(deadline) {
			return errors.Join(err, ctx.Err())
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}
