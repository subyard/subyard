package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Subyard/Subyard/internal/audit"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	"golang.org/x/term"
)

const (
	serviceLiveWorkTimeout = 10 * time.Second
	serviceLiveWorkOutput  = 16 << 10
	// serviceLiveWorkShown bounds the items named in a plan or question.
	serviceLiveWorkShown = 8
	serviceLiveWorkText  = 360
	// serviceLiveWorkAssumeYes carries the operator's --yes ("1") or its
	// absence ("0") from the update controller into the release engine, which
	// asks the live work question.
	serviceLiveWorkAssumeYes = "SUBYARD_MIGRATION_ASSUME_YES"
)

// serviceLiveWorkUnreadable stands for live work that could not be read; it
// counts as live work.
var serviceLiveWorkUnreadable = audit.ServiceLiveWork{Kind: "live-work", ID: "handler", State: "unreadable"}

type serviceLiveWorkDocument struct {
	Schema int                     `json:"schema_version"`
	Items  []audit.ServiceLiveWork `json:"items"`
}

// observeServiceLiveWork runs the service's read-only live work handler for
// the selected runtime. A stopped runtime has none; any failure or invalid
// output is reported as one unreadable item, never as idle.
func (cli *CLI) observeServiceLiveWork(ctx context.Context, selection *serviceSelection) []audit.ServiceLiveWork {
	handler := selection.definition.InfrastructureService.LiveWorkHandler
	if handler == "" {
		return nil
	}
	incus, _ := cli.statusPorts()
	instance, err := incus.Instance(ctx, selection.record.Project, selection.record.Instance)
	if err == nil && !strings.EqualFold(instance.Status, "running") {
		return nil
	}
	items, err := cli.runServiceLiveWork(ctx, filepath.Join(selection.definition.Root, handler), selection.record.Project, selection.record.Instance)
	if err != nil {
		return []audit.ServiceLiveWork{serviceLiveWorkUnreadable}
	}
	return items
}

func (cli *CLI) runServiceLiveWork(ctx context.Context, path, project, instance string) ([]audit.ServiceLiveWork, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	deadline, cancel := context.WithTimeout(ctx, serviceLiveWorkTimeout)
	defer cancel()
	output := &boundedResourceBuffer{limit: serviceLiveWorkOutput}
	command := exec.CommandContext(deadline, "/proc/self/fd/3", "--project", project, "--instance", instance)
	command.ExtraFiles, command.Env = []*os.File{file}, environmentList(cli.baseEnv, nil)
	command.Stdout, command.Stderr = output, io.Discard
	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("service live work handler: %w", err)
	}
	if output.overflow {
		return nil, errors.New("service live work output exceeds its bound")
	}
	return parseServiceLiveWork(output.buffer.Bytes())
}

func parseServiceLiveWork(payload []byte) ([]audit.ServiceLiveWork, error) {
	var document serviceLiveWorkDocument
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&document) != nil || decoder.Decode(new(any)) != io.EOF || document.Schema != 1 ||
		document.Items == nil || len(document.Items) > audit.ServiceLiveWorkLimit {
		return nil, errors.New("invalid service live work")
	}
	for _, item := range document.Items {
		// Handlers name yards only; the owner records stable IDs.
		if !audit.ValidLiveWork(item) || item.YardID != "" {
			return nil, errors.New("invalid service live work item")
		}
	}
	return document.Items, nil
}

func describeLiveWorkItem(item audit.ServiceLiveWork) string {
	text := item.Kind + " " + item.ID + " " + item.State
	if item.Yard != "" {
		text += " for yard " + item.Yard
	}
	return text
}

// describeLiveWork names the first items and counts the rest, within the
// bound of one plan fact beside its suffix.
func describeLiveWork(service, yard string, items []audit.ServiceLiveWork) string {
	noun := "items"
	if len(items) == 1 {
		noun = "item"
	}
	text := fmt.Sprintf("service %s in yard %s has %d live %s: ", service, yard, len(items), noun)
	for index, item := range items {
		separator := ""
		if index != 0 {
			separator = "; "
		}
		name := describeLiveWorkItem(item)
		if index == serviceLiveWorkShown || len(text)+len(separator)+len(name) > serviceLiveWorkText {
			return text + separator + fmt.Sprintf("and %d more", len(items)-index)
		}
		text += separator + name
	}
	return text
}

// liveWorkConsent answers the separate live work question: --yes agrees,
// otherwise an interactive answer decides and its default is no.
type liveWorkConsent struct {
	assumeYes bool
	prompt    ports.Prompter
}

func (consent liveWorkConsent) interrupt(ctx context.Context, description string) (bool, error) {
	if consent.assumeYes {
		return true, nil
	}
	if consent.prompt == nil {
		return false, nil
	}
	accepted, err := consent.prompt.Confirm(ctx, domain.ConfirmationRequest{
		Summary: "Update a service with live work now?",
		Consequences: []string{
			description,
			"yes: update it now; its leases, VMs and SSH sessions stay, and an acquire in progress may need a retry",
			"no: keep its previous engine and running work; the rest of the update continues",
		},
		Default: domain.ConfirmationDefaultNo,
	})
	switch {
	case err == nil:
		return accepted, nil
	case errors.Is(err, domain.ErrOperationDeclined), errors.Is(err, domain.ErrConfirmationRequired):
		return false, nil
	default:
		return false, err
	}
}

// migrationLiveWorkConsent is the engine's consent source: the controller's
// --yes ("1") or its absence ("0"), with the operator terminal it passes to
// the engine. A released controller sends neither value: its non-interactive
// update already required --yes, and an interactive one is asked.
func (cli *CLI) migrationLiveWorkConsent() liveWorkConsent {
	consent := liveWorkConsent{assumeYes: cli.env[serviceLiveWorkAssumeYes] == "1"}
	fd := cli.migrationOperatorInput
	interactive := fd >= 3 && term.IsTerminal(fd)
	if _, sent := cli.env[serviceLiveWorkAssumeYes]; !sent && !interactive {
		consent.assumeYes = true
	}
	if fd >= 3 {
		consent.prompt = streamPrompt{input: descriptorReader(fd), output: cli.options.Stderr, interactive: func() bool { return term.IsTerminal(fd) }}
	}
	return consent
}

// descriptorReader reads the inherited operator descriptor without an
// *os.File, whose finalizer would close a descriptor it does not own.
type descriptorReader int

func (fd descriptorReader) Read(buffer []byte) (int, error) {
	count, err := syscall.Read(int(fd), buffer)
	for errors.Is(err, syscall.EINTR) {
		count, err = syscall.Read(int(fd), buffer)
	}
	if count < 0 {
		count = 0
	}
	if count == 0 && err == nil && len(buffer) != 0 {
		return 0, io.EOF
	}
	return count, err
}
