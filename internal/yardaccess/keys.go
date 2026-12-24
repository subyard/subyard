// Package yardaccess manages the public keys that let other computers into a
// yard through its SSH relay. Its lines in the developer's authorized_keys
// carry a marker; every other line belongs to someone else and stays as it is.
// The guest can edit the file, so everything read from it is untrusted.
package yardaccess

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/Subyard/Subyard/internal/domain"
	"golang.org/x/crypto/ssh"
)

const (
	marker         = "subyard-access:"
	loopbackSource = "127.0.0.1,::1"
	maxKeyBytes    = 16 << 10
	maxFileBytes   = 256 << 10
	maxLabelRunes  = 64

	// StatusActive is a line that admits its key through the yard's relay.
	StatusActive = "active"
	// StatusStale is a line for another source address; yard init renews it.
	StatusStale = "stale"
	// StatusChanged is a marked line someone edited; its limits are unknown.
	StatusChanged = "changed"
)

var (
	labelPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$`)
	fingerprintPattern = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)
	optionsPattern     = regexp.MustCompile(`^from="([0-9A-Fa-f.:,]{1,128})",no-agent-forwarding `)
	keyTypes           = []string{ssh.KeyAlgoED25519, ssh.KeyAlgoSKED25519, ssh.KeyAlgoECDSA256,
		ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoSKECDSA256, ssh.KeyAlgoRSA}
)

// Key is one public key without options or comment.
type Key struct{ Type, Fingerprint, text string }

// ParseKey reads one bare OpenSSH public key; its comment is dropped.
func ParseKey(input string) (Key, error) {
	refusal := errors.New("the key must be one line with a bare OpenSSH public key, such as the contents of id_ed25519.pub, without options")
	if len(input) > maxKeyBytes || strings.ContainsFunc(input, unicode.IsControl) {
		return Key{}, refusal
	}
	fields := strings.Fields(input)
	if len(fields) < 2 || !slices.Contains(keyTypes, fields[0]) {
		return Key{}, refusal
	}
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return Key{}, refusal
	}
	public, err := ssh.ParsePublicKey(blob)
	if err != nil || public.Type() != fields[0] {
		return Key{}, refusal
	}
	return newKey(public), nil
}

func newKey(public ssh.PublicKey) Key {
	return Key{Type: public.Type(), Fingerprint: ssh.FingerprintSHA256(public),
		text: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public)))}
}

// CheckLabel refuses a label that cannot stand in a line of the file.
func CheckLabel(label string) error {
	if !labelPattern.MatchString(label) {
		return errors.New("the label must have 1-64 letters, digits, dots, underscores, hyphens or @, and start with a letter or digit")
	}
	return nil
}

// CheckFingerprint refuses anything but one SHA-256 key fingerprint.
func CheckFingerprint(fingerprint string) error {
	if !fingerprintPattern.MatchString(fingerprint) {
		return errors.New("give one fingerprint from access list, such as SHA256:...")
	}
	return nil
}

// Source is the address the yard's sshd sees behind the owner's relay. A
// container's proxy connects inside the guest; a VM's relay connects from the
// owner's address on the yard bridge.
func Source(kind domain.YardKind, bridge map[string]string) (string, error) {
	if kind != domain.YardVM {
		return loopbackSource, nil
	}
	prefix, err := netip.ParsePrefix(bridge["ipv4.address"])
	if err != nil || !prefix.Addr().Is4() {
		return "", errors.New("Incus reports no IPv4 address of this host on the yard's bridge; run yard init")
	}
	return prefix.Addr().String(), nil
}

// Entry is one marked line, safe to show.
type Entry struct {
	Fingerprint string `json:"fingerprint"`
	Type        string `json:"type"`
	Label       string `json:"label"`
	// Source is absent when the line was changed.
	Source string `json:"source,omitempty"`
	Status string `json:"status"`
}

// File is one read of the developer's authorized_keys.
type File struct {
	contents []byte
	present  bool
}

type line struct {
	raw    []byte
	key    *Key
	marked bool
	// label is the comment behind the marker as the file has it.
	label string
	// source is set only for a line this package could have written.
	source string
}

func render(source, label string, key Key) string {
	return `from="` + source + `",no-agent-forwarding ` + key.text + " " + marker + label
}

func (file File) lines() []line {
	var lines []line
	for _, raw := range bytes.SplitAfter(file.contents, []byte("\n")) {
		if len(raw) == 0 {
			continue
		}
		parsed := line{raw: raw}
		if public, comment, _, _, err := ssh.ParseAuthorizedKey(raw); err == nil {
			key := newKey(public)
			parsed.key = &key
			parsed.label, parsed.marked = strings.CutPrefix(comment, marker)
			options := optionsPattern.FindSubmatch(raw)
			if parsed.marked && options != nil && labelPattern.MatchString(parsed.label) &&
				string(bytes.TrimSuffix(raw, []byte("\n"))) == render(string(options[1]), parsed.label, key) {
				parsed.source = string(options[1])
			}
		}
		lines = append(lines, parsed)
	}
	return lines
}

func (line line) entry(source string) Entry {
	entry := Entry{Fingerprint: line.key.Fingerprint, Type: line.key.Type, Label: Printable(line.label), Source: line.source}
	switch line.source {
	case "":
		entry.Status = StatusChanged
	case source:
		entry.Status = StatusActive
	default:
		entry.Status = StatusStale
	}
	return entry
}

// Printable bounds guest text and drops what a terminal could act on.
func Printable(text string) string {
	runes := []rune(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) && r != unicode.ReplacementChar {
			return r
		}
		return -1
	}, text))
	return strings.TrimSpace(string(runes[:min(len(runes), maxLabelRunes)]))
}

// Entries lists the marked lines, and counts the other keys besides the owner's.
func (file File) Entries(source, owner string) (entries []Entry, others int) {
	entries = []Entry{}
	for _, line := range file.lines() {
		switch {
		case line.key == nil:
		case line.marked:
			entries = append(entries, line.entry(source))
		case line.key.Fingerprint != owner:
			others++
		}
	}
	return entries, others
}

// Change is the planned contents of the file for one key.
type Change struct {
	Changed bool
	// Marked are the key's marked lines before the change.
	Marked []Entry
	// Unmarked reports a line for the same key that stays untouched.
	Unmarked bool
	next     []byte
}

// Without plans the removal of the key's marked lines.
func (file File) Without(fingerprint, source string) Change {
	var change Change
	for _, line := range file.lines() {
		if line.key != nil && line.key.Fingerprint == fingerprint {
			if line.marked {
				change.Marked = append(change.Marked, line.entry(source))
				continue
			}
			change.Unmarked = true
		}
		change.next = append(change.next, line.raw...)
	}
	change.Changed = len(change.Marked) != 0
	return change
}

// With plans exactly one marked line for the key: a repeated add changes
// nothing, and another label or source replaces the line.
func (file File) With(key Key, label, source string) Change {
	change := file.Without(key.Fingerprint, source)
	if len(change.Marked) == 1 && change.Marked[0].Status == StatusActive && change.Marked[0].Label == label {
		change.Changed, change.next = false, file.contents
		return change
	}
	if len(change.next) != 0 && !bytes.HasSuffix(change.next, []byte("\n")) {
		change.next = append(change.next, '\n')
	}
	change.next = append(change.next, render(source, label, key)+"\n"...)
	change.Changed = true
	return change
}

// Renewed plans the current source in the lines this package wrote. An edited
// marked line stays: rewriting it could widen what someone narrowed.
func (file File) Renewed(source string) Change {
	var change Change
	for _, line := range file.lines() {
		if line.source != "" && line.source != source {
			change.Changed = true
			line.raw = []byte(render(source, line.label, *line.key) + "\n")
		}
		change.next = append(change.next, line.raw...)
	}
	return change
}

func (file File) digest() string {
	if !file.present {
		return "absent"
	}
	return digest(file.contents)
}

func digest(contents []byte) string {
	sum := sha256.Sum256(contents)
	return hex.EncodeToString(sum[:])
}

// Describe is one line about the entries for an operation plan.
func Describe(entries []Entry) string {
	if len(entries) == 0 {
		return "no managed line for this key"
	}
	text := fmt.Sprintf("label %q, %s", entries[0].Label, entries[0].Status)
	if entries[0].Source != "" {
		text += ", source " + entries[0].Source
	}
	if len(entries) > 1 {
		text += fmt.Sprintf(", and %d more lines for this key", len(entries)-1)
	}
	return text
}
