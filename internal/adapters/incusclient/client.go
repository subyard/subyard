package incusclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ports"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

type Client struct {
	// PreserveReportingVMConfig is for starts that bypass admission (boot and
	// hard cleanup): retained releases cannot read headless-plus-reporting values.
	PreserveReportingVMConfig bool

	socket             string
	requiredExtensions []string
	// absent reports a cold installation: it owns no native state, so no
	// connection is attempted and every read observes nothing.
	absent bool
}

func New(socket string, requiredExtensions ...string) *Client {
	return &Client{socket: socket, requiredExtensions: slices.Clone(requiredExtensions)}
}

// NewAbsent returns a client for an installation that provably owns no native
// state. It never dials and answers exactly like a host without Incus.
func NewAbsent() *Client {
	return &Client{absent: true}
}

// LocalInstallationAbsent proves a cold local install, not merely an unavailable
// daemon. Package removal can leave its database behind. Custom sockets do not
// establish where the server keeps that database, so they remain inconclusive.
func (client *Client) LocalInstallationAbsent() bool {
	if client.absent {
		return true
	}
	if client.socket != "" || os.Getenv("INCUS_SOCKET") != "" {
		return false
	}
	if _, err := exec.LookPath("incus"); !errors.Is(err, exec.ErrNotFound) {
		return false
	}
	paths := []string{"/var/lib/incus", "/run/incus"}
	// Match the native client's INCUS_DIR override, including during rechecks.
	if directory := os.Getenv("INCUS_DIR"); directory != "" {
		if !filepath.IsAbs(directory) {
			return false
		}
		paths = []string{filepath.Clean(directory)}
	}
	for _, path := range paths {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func (client *Client) Server(ctx context.Context) (ports.ServerInfo, error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return ports.ServerInfo{}, err
	}
	info, _, err := server.GetServer()
	if err != nil {
		return ports.ServerInfo{}, normalizeError("get server", err)
	}
	if err := client.validateExtensions(info); err != nil {
		return ports.ServerInfo{}, err
	}
	return ports.ServerInfo{
		Environment:   info.Environment.Server,
		Version:       info.Environment.ServerVersion,
		APIExtensions: slices.Clone(info.APIExtensions),
	}, nil
}

func (client *Client) Instance(ctx context.Context, project, name string) (ports.InstanceInfo, error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return ports.InstanceInfo{}, err
	}
	if err := client.validateServerExtensions(server); err != nil {
		return ports.InstanceInfo{}, err
	}
	instance, _, err := server.UseProject(project).GetInstance(name)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return ports.InstanceInfo{}, fmt.Errorf("%w: %s/%s", ports.ErrInstanceNotFound, project, name)
		}
		return ports.InstanceInfo{}, normalizeError("get instance", err)
	}
	return instanceInfo(project, instance), nil
}

func (client *Client) ListInstances(ctx context.Context) ([]ports.InstanceInfo, error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return nil, err
	}
	if err := client.validateServerExtensions(server); err != nil {
		return nil, err
	}
	instances, err := server.GetInstancesAllProjects(api.InstanceTypeAny)
	if err != nil {
		return nil, normalizeError("list instances", err)
	}
	result := make([]ports.InstanceInfo, 0, len(instances))
	for index := range instances {
		result = append(result, instanceInfo(instances[index].Project, &instances[index]))
	}
	return result, nil
}

func (client *Client) SetInstancePower(
	ctx context.Context,
	project string,
	name string,
	action string,
	force bool,
) error {
	if action != "start" && action != "stop" {
		return fmt.Errorf("invalid instance power action %q", action)
	}
	if force && action != "stop" {
		return errors.New("forced instance power is valid only for stop")
	}
	server, err := client.connect(ctx, true)
	if err != nil {
		return err
	}
	if err := client.validateServerExtensions(server); err != nil {
		return err
	}
	if action == "start" {
		if err := client.prepareVMStart(ctx, server, project, name); err != nil {
			return err
		}
	}
	operation, err := server.UseProject(project).UpdateInstanceState(name, api.InstanceStatePut{
		Action: action, Timeout: -1, Force: force,
	}, "")
	if err != nil {
		return normalizeError(action+" instance", err)
	}
	if err := operation.Wait(); err != nil {
		return normalizeOperationError("wait for "+action+" instance", operation.Get(), err)
	}
	if action == "start" {
		if err := client.applyVMCPU(ctx, project, name); err != nil {
			stopContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
			defer cancel()
			return errors.Join(err, client.SetInstancePower(stopContext, project, name, "stop", true))
		}
	}
	return nil
}

// WaitInstanceIdle waits up to limit for a task that an interrupted command left to Incus. A guest
// command and a stop, which can be repeated or forced, do not count. A failed read is the caller's.
func (client *Client) WaitInstanceIdle(ctx context.Context, project, name string, limit time.Duration, progress io.Writer) error {
	server, err := client.connect(ctx, true)
	for waited := time.Duration(0); err == nil && ctx.Err() == nil; waited += time.Second / 2 {
		operations, _ := server.UseProject(project).GetOperations()
		busy := slices.IndexFunc(operations, func(task api.Operation) bool {
			return !task.StatusCode.IsFinal() && task.Class == api.OperationClassTask && task.Description != "Executing command" &&
				task.Description != "Stopping instance" && slices.Contains(task.Resources["instances"], "/1.0/instances/"+name+"?project="+project)
		})
		if busy < 0 {
			return nil
		} else if waited >= limit {
			return fmt.Errorf("Incus is still working on this yard (%s); wait until it finishes, then repeat the command", operations[busy].Description)
		} else if waited == 0 {
			fmt.Fprintf(progress, "  [ .. ] waiting for Incus: %s\n", operations[busy].Description)
		}
		time.Sleep(time.Second / 2)
	}
	return ctx.Err()
}

func (client *Client) ReconcileState(
	ctx context.Context,
	projectName string,
	instanceName string,
	pool string,
	volume string,
	network string,
) (ports.ReconcileState, error) {
	server, err := client.reconcileServer(ctx)
	if err != nil {
		return ports.ReconcileState{}, err
	}
	state := ports.ReconcileState{}
	_, _, err = server.GetStoragePool(pool)
	if err != nil {
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			return state, normalizeError("get storage pool", err)
		}
	} else {
		state.HostPoolFound = true
	}
	hostNetwork, _, err := server.UseProject(api.ProjectDefaultName).GetNetwork(network)
	if err != nil {
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			return state, normalizeError("get network", err)
		}
	} else {
		state.HostNetworkFound = true
		state.HostNetworkStatus = hostNetwork.Status
		state.HostBridgeConfig = cloneMap(managedBridgeConfig(hostNetwork))
	}
	project, _, err := server.GetProject(projectName)
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return state, nil
		}
		return state, normalizeError("get project", err)
	}
	state.ProjectFound = true
	state.ProjectConfig = cloneMap(project.Config)
	projectServer := server.UseProject(projectName)
	profile, _, err := projectServer.GetProfile("default")
	if err != nil {
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			return state, normalizeError("get profile", err)
		}
	} else {
		state.ProfileFound = true
		state.ProfileConfig = cloneMap(profile.Config)
		state.ProfileDevices = cloneDevices(profile.Devices)
		state.ProfileConfig = cloneMap(profile.Config)
	}
	instance, _, err := projectServer.GetInstance(instanceName)
	if err != nil {
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			return state, normalizeError("get instance", err)
		}
	} else {
		state.InstanceFound = true
		state.Instance = instanceInfo(projectName, instance)
	}
	_, _, err = projectServer.GetStoragePoolVolume(pool, "custom", volume)
	if err != nil {
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			return state, normalizeError("get storage volume", err)
		}
	} else {
		state.VolumeFound = true
	}
	return state, nil
}

func (client *Client) Exec(
	ctx context.Context,
	project string,
	name string,
	request ports.InstanceExecRequest,
) (ports.InstanceExecResult, error) {
	return client.exec(ctx, project, name, request, bytes.NewReader(request.Stdin))
}

func (client *Client) StreamExec(
	ctx context.Context,
	project string,
	name string,
	request ports.InstanceExecRequest,
	stdin io.Reader,
) (ports.InstanceExecResult, error) {
	return client.exec(ctx, project, name, request, stdin)
}

func (client *Client) exec(
	ctx context.Context,
	project string,
	name string,
	request ports.InstanceExecRequest,
	stdin io.Reader,
) (ports.InstanceExecResult, error) {
	if len(request.Command) == 0 {
		return ports.InstanceExecResult{}, errors.New("instance exec command is required")
	}
	server, err := client.connect(ctx, true)
	if err != nil {
		return ports.InstanceExecResult{}, err
	}
	if err := client.validateServerExtensions(server); err != nil {
		return ports.InstanceExecResult{}, err
	}
	stdout, stderr := cappedBuffer{limit: request.MaxOutput}, cappedBuffer{limit: request.MaxOutput}
	dataDone := make(chan bool)
	operation, err := server.UseProject(project).ExecInstance(name, api.InstanceExecPost{
		Command: request.Command, Environment: cloneMap(request.Environment),
		WaitForWS: true, Interactive: false, User: request.User, Group: request.Group,
	}, &incus.InstanceExecArgs{
		Stdin: stdin, Stdout: &stdout, Stderr: &stderr,
		DataDone: dataDone,
	})
	if err != nil {
		return ports.InstanceExecResult{}, normalizeError("start instance command", err)
	}
	wait := make(chan error, 1)
	go func() { wait <- operation.Wait() }()
	select {
	case <-ctx.Done():
		_ = operation.Cancel()
		<-wait
		<-dataDone
		return ports.InstanceExecResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()},
			fmt.Errorf("wait for instance command: %w", context.Cause(ctx))
	case err := <-wait:
		<-dataDone
		exitCode, validExit := nativeGuestExitCode(operation.Get().Metadata["return"])
		result := ports.InstanceExecResult{
			Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: exitCode,
		}
		if err != nil {
			return result, normalizeOperationError("wait for instance command", operation.Get(), err)
		}
		if !validExit {
			return result, errors.New("instance command returned malformed exit metadata")
		}
		if exitCode != 0 {
			return result, &ports.GuestExitError{Code: exitCode}
		}
		return result, nil
	}
}

// cappedBuffer bounds what an untrusted guest can make the owner keep. It
// accepts and drops the rest, so the command's streams still end normally.
type cappedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (capped *cappedBuffer) Write(data []byte) (int, error) {
	kept := data
	if capped.limit > 0 {
		kept = data[:min(len(data), capped.limit-capped.buffer.Len())]
	}
	capped.buffer.Write(kept)
	return len(data), nil
}

func (capped *cappedBuffer) Bytes() []byte { return capped.buffer.Bytes() }

func (client *Client) EnsureDiskDevice(
	ctx context.Context,
	project string,
	instanceName string,
	deviceName string,
	source string,
	target string,
) (bool, error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return false, err
	}
	if err := client.validateServerExtensions(server); err != nil {
		return false, err
	}
	projectServer := server.UseProject(project)
	instance, etag, err := projectServer.GetInstance(instanceName)
	if err != nil {
		return false, normalizeError("get instance", err)
	}
	desired := map[string]string{"type": "disk", "source": source, "path": target, "shift": "true"}
	if current, exists := instance.Devices[deviceName]; exists {
		if equalDevice(current, desired) {
			return false, nil
		}
		return false, fmt.Errorf("instance device %q already exists with different configuration", deviceName)
	}
	if instance.Devices == nil {
		instance.Devices = make(map[string]map[string]string)
	}
	instance.Devices[deviceName] = desired
	if err := updateInstanceDevices(ctx, projectServer, instanceName, instance, etag); err != nil {
		return false, err
	}
	return true, nil
}

func (client *Client) RemoveDevice(
	ctx context.Context,
	project string,
	instanceName string,
	deviceName string,
) (bool, error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return false, err
	}
	if err := client.validateServerExtensions(server); err != nil {
		return false, err
	}
	instance, etag, err := server.UseProject(project).GetInstance(instanceName)
	if err != nil {
		return false, normalizeError("get instance", err)
	}
	if _, exists := instance.Devices[deviceName]; !exists {
		return false, nil
	}
	delete(instance.Devices, deviceName)
	if err := updateInstanceDevices(ctx, server.UseProject(project), instanceName, instance, etag); err != nil {
		return false, err
	}
	return true, nil
}

func (client *Client) SetInstanceConfig(
	ctx context.Context,
	project string,
	instanceName string,
	values map[string]string,
) error {
	server, err := client.connect(ctx, true)
	if err != nil {
		return err
	}
	if err := client.validateServerExtensions(server); err != nil {
		return err
	}
	projectServer := server.UseProject(project)
	instance, etag, err := projectServer.GetInstance(instanceName)
	if err != nil {
		return normalizeError("get instance", err)
	}
	changed := false
	if instance.Config == nil {
		instance.Config = make(map[string]string)
	}
	for key, value := range values {
		if instance.Config[key] != value {
			instance.Config[key] = value
			changed = true
		}
	}
	if !changed {
		return nil
	}
	operation, err := projectServer.UpdateInstance(instanceName, instance.Writable(), etag)
	if err != nil {
		return normalizeError("update instance config", err)
	}
	if err := operation.Wait(); err != nil {
		return normalizeOperationError("wait for instance config update", operation.Get(), err)
	}
	return nil
}

// SetProjectConfig merges values into a project's config under the ETag of
// the read that compared them.
func (client *Client) SetProjectConfig(ctx context.Context, project string, values map[string]string) error {
	server, err := client.reconcileServer(ctx)
	if err != nil {
		return err
	}
	current, etag, err := server.GetProject(project)
	if err != nil {
		return normalizeError("get project", err)
	}
	desired := cloneMap(current.Config)
	maps.Copy(desired, values)
	if maps.Equal(desired, current.Config) {
		return nil
	}
	request := current.Writable()
	request.Config = desired
	if err := server.UpdateProject(project, request, etag); err != nil {
		return normalizeError("update project config", err)
	}
	return nil
}

func updateInstanceDevices(
	ctx context.Context,
	server incus.InstanceServer,
	name string,
	instance *api.Instance,
	etag string,
) error {
	operation, err := server.UpdateInstance(name, instance.Writable(), etag)
	if err != nil {
		return normalizeError("update instance devices", err)
	}
	if err := operation.Wait(); err != nil {
		return normalizeOperationError("wait for instance device update", operation.Get(), err)
	}
	return nil
}

func equalDevice(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

func (client *Client) Events(ctx context.Context, types []string) (<-chan domain.OperationEvent, <-chan error) {
	events := make(chan domain.OperationEvent, 64)
	errorsOut := make(chan error, 1)
	server, err := client.connect(ctx, false)
	if err != nil {
		close(events)
		errorsOut <- err
		close(errorsOut)
		return events, errorsOut
	}
	if err := client.validateServerExtensions(server); err != nil {
		close(events)
		errorsOut <- err
		close(errorsOut)
		return events, errorsOut
	}
	listener, err := server.GetEventsAllProjects()
	if err != nil {
		close(events)
		errorsOut <- normalizeError("open event stream", err)
		close(errorsOut)
		return events, errorsOut
	}
	var sequence atomic.Uint64
	var callbacksMu sync.Mutex
	callbacksDone := sync.NewCond(&callbacksMu)
	callbacksActive := 0
	callbacksStopping := false
	_, err = listener.AddHandler(types, func(event api.Event) {
		callbacksMu.Lock()
		if callbacksStopping {
			callbacksMu.Unlock()
			return
		}
		callbacksActive++
		callbacksMu.Unlock()
		defer func() {
			callbacksMu.Lock()
			callbacksActive--
			callbacksDone.Broadcast()
			callbacksMu.Unlock()
		}()
		data := make(map[string]any)
		if len(event.Metadata) != 0 {
			_ = json.Unmarshal(event.Metadata, &data)
		}
		data = publicEventData(data)
		current := sequence.Add(1)
		operationID, _ := data["id"].(string)
		normalized := domain.OperationEvent{
			OperationID: operationID,
			Sequence:    current,
			Revision:    current,
			Kind:        event.Type,
			At:          event.Timestamp.UTC(),
			Data:        data,
		}
		select {
		case events <- normalized:
		default:
			select {
			case errorsOut <- errors.New("Incus event consumer exceeded bounded buffer"):
			default:
			}
			listener.Disconnect()
		}
	})
	if err != nil {
		listener.Disconnect()
		close(events)
		errorsOut <- fmt.Errorf("register event handler: %w", err)
		close(errorsOut)
		return events, errorsOut
	}
	go func() {
		stopped := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				listener.Disconnect()
			case <-stopped:
			}
		}()
		err := listener.Wait()
		close(stopped)
		callbacksMu.Lock()
		callbacksStopping = true
		for callbacksActive != 0 {
			callbacksDone.Wait()
		}
		callbacksMu.Unlock()
		if err != nil && ctx.Err() == nil {
			select {
			case errorsOut <- normalizeError("event stream", err):
			default:
			}
		}
		close(events)
		close(errorsOut)
	}()
	return events, errorsOut
}

func publicEventData(source map[string]any) map[string]any {
	result := make(map[string]any)
	for _, key := range []string{"id", "action", "source", "project", "location", "requestor"} {
		if value, ok := source[key]; ok {
			result[key] = value
		}
	}
	return result
}

func (client *Client) connect(ctx context.Context, skipEvents bool) (incus.InstanceServer, error) {
	if client.absent {
		return nil, fmt.Errorf("connect to Incus: %w", os.ErrNotExist)
	}
	server, err := incus.ConnectIncusUnixWithContext(ctx, client.socket, &incus.ConnectionArgs{
		SkipGetEvents: skipEvents,
		SkipGetServer: true,
		UserAgent:     "subyard-engine",
	})
	if err != nil {
		return nil, normalizeError("connect to Incus", err)
	}
	return server, nil
}

func (client *Client) reconcileServer(ctx context.Context) (incus.InstanceServer, error) {
	server, err := client.connect(ctx, true)
	if err != nil {
		return nil, err
	}
	if err := client.validateServerExtensions(server); err != nil {
		return nil, err
	}
	return server, nil
}

func (client *Client) validateServerExtensions(server incus.InstanceServer) error {
	if len(client.requiredExtensions) == 0 {
		return nil
	}
	info, _, err := server.GetServer()
	if err != nil {
		return normalizeError("get server extensions", err)
	}
	return client.validateExtensions(info)
}

func (client *Client) validateExtensions(info *api.Server) error {
	for _, extension := range client.requiredExtensions {
		if !slices.Contains(info.APIExtensions, extension) {
			return fmt.Errorf("Incus API extension %q is required", extension)
		}
	}
	return nil
}

func normalizeError(operation string, err error) error {
	if api.StatusErrorCheck(err, http.StatusServiceUnavailable) {
		return fmt.Errorf("%s: %w: %w", operation, ports.ErrIncusUnavailable, err)
	}
	// A socket this account cannot open is not a missing or busy server.
	// Only the dial is typed; other permission errors keep their own meaning.
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" && dial.Net == "unix" && errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("%s: %w: %w", operation, domain.ErrIncusAccessDenied, err)
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func normalizeOperationError(description string, operation api.Operation, err error) error {
	// Incus reports pool readiness as HTTP 503, but async operations retain only
	// the message in Err and the SDK returns errors.New(Err) from Wait. Recover
	// this exact server error without retrying arbitrary operation failures.
	pool, prefix := strings.CutPrefix(operation.Err, `Storage pool "`)
	pool, suffix := strings.CutSuffix(pool, `" unavailable on this server`)
	if prefix && suffix && pool != "" && !strings.ContainsAny(pool, "\"\\\r\n") {
		return fmt.Errorf("%s: %w: %w", description, ports.ErrIncusUnavailable, err)
	}
	if hint := ProxyPortHint(operation.Err); hint != "" {
		err = fmt.Errorf("%w; %s", err, hint)
	}
	return normalizeError(description, err)
}

var proxyPortTaken = regexp.MustCompile(`Failed to listen on (\S+:\d+): .*address already in use`)

// ProxyPortHint explains the Incus error about a proxy device whose host port is taken, and
// returns "" for any other text. Incus 7 does not find the proxy processes that Incus 6.0
// started for devices with a hyphen in the name, so they keep their ports until a reboot.
// Only root can see who holds the port, so the hint names the cause as probable.
func ProxyPortHint(message string) string {
	match := proxyPortTaken.FindStringSubmatch(message)
	if match == nil {
		return ""
	}
	return "the yard needs host port " + match[1] + ", which is already in use. " +
		"If Incus was upgraded since the last boot of this host, processes of the old version " +
		"probably still hold it: reboot the host, then repeat the command. " +
		"Otherwise another program uses the port; ss -tulnp as root names it"
}

func cloneMap(source map[string]string) map[string]string {
	result := make(map[string]string, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

func cloneDevices(source map[string]map[string]string) map[string]map[string]string {
	result := make(map[string]map[string]string, len(source))
	for name, values := range source {
		result[name] = cloneMap(values)
	}
	return result
}

func instanceInfo(project string, instance *api.Instance) ports.InstanceInfo {
	instanceType := domain.YardKind(instance.Type)
	if instanceType == "virtual-machine" {
		instanceType = domain.YardVM
	}
	return ports.InstanceInfo{
		Name: instance.Name, Project: project, Type: instanceType, Status: instance.Status,
		Config: cloneMap(instance.ExpandedConfig), Devices: cloneDevices(instance.ExpandedDevices),
		LocalConfig: cloneMap(instance.Config), LocalDevices: cloneDevices(instance.Devices),
	}
}

func nativeGuestExitCode(raw any) (int, bool) {
	value, ok := raw.(float64)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 255 || value != math.Trunc(value) {
		return 0, false
	}
	return int(value), true
}
