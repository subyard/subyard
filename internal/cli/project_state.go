package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Subyard/Subyard/internal/application/projects"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/state"
)

func (cli *CLI) projects() projects.Service {
	return projects.Service{
		RepositoryRoot: cli.options.RepositoryRoot, WorkingDir: cli.options.WorkingDir,
		Owners: cli.owners(), ExplicitYard: cli.yardExplicit,
	}
}

func (cli *CLI) runProjectState(
	ctx context.Context,
	loaded config.Loaded,
	arguments []string,
	ownerEndpoint bool,
) int {
	// Refuse malformed abort IDs before opening the store can repair legacy state.
	if ownerEndpoint && len(arguments) == 2 && arguments[0] == "abort" &&
		arguments[1] != "" && !domain.SafeID(arguments[1]) {
		cli.errorf("abort owner project identity: invalid project reservation operation ID")
		return 1
	}
	if ownerEndpoint && len(arguments) > 0 && arguments[0] == "check-role" {
		if len(arguments) != 1 {
			cli.errorf("internal: _project-state check-role takes no arguments")
			return 2
		}
		if err := projects.RequireRole(loaded); err != nil {
			cli.errorf("project state: %v", err)
			return 1
		}
		return 0
	}
	if loaded.Environment["ALLOWS_PROJECTS"] == "false" && projectStateRequiresProjects(arguments, ownerEndpoint) {
		cli.errorf("project state: selected yard role does not accept work projects")
		return 1
	}
	yard := loaded.Context
	var store *state.FileStore
	var err error
	if ownerEndpoint && len(arguments) > 0 && arguments[0] == "preview" {
		store, err = state.NewFileStore(yard.Paths.StateDir)
	} else {
		release, admissionErr := cli.admitOwnerWrite(ctx, loaded)
		if admissionErr != nil {
			cli.errorf("project state: %v", admissionErr)
			return 1
		}
		defer release()
		store, err = state.OpenProjects(ctx, yard.Paths.StateDir)
	}
	if err != nil {
		cli.errorf("open project state: %v", err)
		return 1
	}
	service := state.Service{Store: store}
	if ownerEndpoint {
		return cli.runOwnerProjectState(ctx, service, yard, arguments)
	}
	if len(arguments) == 0 {
		cli.errorf("internal: _state needs an action")
		return 2
	}
	action := arguments[0]
	arguments = arguments[1:]
	fail := func(err error) int {
		cli.errorf("project state %s: %v", action, err)
		return 1
	}
	usage := func(err error) int {
		cli.errorf("project state %s: %v", action, err)
		return 2
	}
	switch action {
	case "validate":
		if len(arguments) != 0 {
			return usage(errors.New("validate takes no arguments"))
		}
		if err := service.Validate(ctx); err != nil {
			return fail(err)
		}
	case "ids":
		if len(arguments) != 0 {
			return usage(errors.New("ids takes no arguments"))
		}
		records, err := store.List(ctx)
		if err != nil {
			return fail(err)
		}
		for _, record := range records {
			fmt.Fprintln(cli.options.Stdout, record.ProjectID)
		}
	case "validate-file":
		if len(arguments) != 2 {
			return usage(errors.New("validate-file needs path and expected ID"))
		}
		if err := store.ValidateFile(arguments[0], arguments[1]); err != nil {
			return fail(err)
		}
	case "project-id":
		if len(arguments) != 1 {
			return usage(errors.New("project-id needs a path"))
		}
		path := arguments[0]
		if !filepath.IsAbs(path) && cli.options.WorkingDir != "" {
			path = filepath.Join(cli.options.WorkingDir, path)
		}
		realPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			return fail(err)
		}
		realPath, err = filepath.Abs(realPath)
		if err != nil {
			return fail(err)
		}
		records, err := store.List(ctx)
		if err != nil {
			return fail(err)
		}
		matches := projects.RecordsBySource(records, realPath)
		if len(matches) != 1 {
			if len(matches) == 0 {
				return fail(fmt.Errorf("project path %q is not registered", arguments[0]))
			}
			return fail(fmt.Errorf("%w: project path %q has %d records",
				state.ErrAmbiguous, arguments[0], len(matches)))
		}
		fmt.Fprintln(cli.options.Stdout, matches[0].ProjectID)
	case "yard-path":
		if len(arguments) != 1 || !domain.SafeID(arguments[0]) {
			return usage(errors.New("yard-path needs a valid project ID"))
		}
		fmt.Fprintln(cli.options.Stdout, state.YardPath(arguments[0]))
	case "device":
		if len(arguments) != 1 || !domain.SafeID(arguments[0]) {
			return usage(errors.New("device needs a valid project ID"))
		}
		record, err := store.Get(ctx, arguments[0])
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(cli.options.Stdout, state.WorkspaceDeviceFor(record))
	case "valid":
		if len(arguments) != 2 || !validStateValue(arguments[0], arguments[1]) {
			return 1
		}
	case "resolve-local", "resolve-local-soft":
		if len(arguments) != 1 {
			return usage(errors.New("resolve-local needs a selector"))
		}
		match, err := cli.projects().ResolveLocal(ctx, yard, store, arguments[0])
		if err != nil {
			if action == "resolve-local-soft" {
				return 1
			}
			return fail(err)
		}
		fmt.Fprintln(cli.options.Stdout, match.Record.ProjectID)
	case "resolve-global":
		if len(arguments) != 1 {
			return usage(errors.New("resolve-global needs a selector"))
		}
		match, err := cli.projects().ResolveGlobal(ctx, yard, arguments[0])
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(cli.options.Stdout, "%s\t%s\n", match.Yard, match.Record.ProjectID)
	case "route-sync":
		if len(arguments) != 2 {
			return usage(errors.New("route-sync needs a canonical source and target yard"))
		}
		target, err := cli.projects().RouteSource(ctx, yard, arguments[0], arguments[1])
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(cli.options.Stdout, target)
	case "exists":
		if len(arguments) != 1 {
			return 2
		}
		if _, err := store.Get(ctx, arguments[0]); err != nil {
			if errors.Is(err, state.ErrNotFound) {
				return 1
			}
			return fail(err)
		}
	case "get":
		if len(arguments) != 2 {
			return usage(errors.New("get needs ID and field"))
		}
		record, err := store.Get(ctx, arguments[0])
		if err != nil {
			return fail(err)
		}
		value, err := state.Field(record, arguments[1])
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(cli.options.Stdout, value)
	case "remove":
		if len(arguments) != 1 {
			return usage(errors.New("remove needs ID"))
		}
		if err := store.Delete(ctx, arguments[0]); err != nil {
			return fail(err)
		}
	case "write":
		if len(arguments) != 6 {
			return usage(errors.New("write needs ID, name, host path, yard path, mode and SSH host"))
		}
		if err := service.Write(ctx, arguments[0], arguments[1], arguments[2], arguments[3],
			domain.ProjectMode(arguments[4]), arguments[5], time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fail(err)
		}
	case "set":
		if len(arguments) != 3 {
			return usage(errors.New("set needs ID, field and value"))
		}
		if err := service.Set(ctx, arguments[0], arguments[1], arguments[2]); err != nil {
			return fail(err)
		}
	case "upsert-yard":
		if len(arguments) != 5 {
			return usage(errors.New("upsert-yard needs ID, name, mode, target and SSH host"))
		}
		if err := service.UpsertYard(ctx, arguments[0], arguments[1], domain.ProjectMode(arguments[2]),
			arguments[3], arguments[4]); err != nil {
			return fail(err)
		}
	default:
		return usage(fmt.Errorf("unknown action %q", action))
	}
	return 0
}

func projectStateRequiresProjects(arguments []string, ownerEndpoint bool) bool {
	if len(arguments) == 0 {
		return false
	}
	if ownerEndpoint {
		switch arguments[0] {
		case "preview", "reserve", "upsert":
			return true
		}
		return false
	}
	switch arguments[0] {
	case "write", "set", "upsert-yard":
		return true
	default:
		return false
	}
}

func validStateValue(kind, value string) bool {
	switch kind {
	case "id":
		return domain.SafeID(value)
	case "mode":
		return value == string(domain.ProjectSync) || value == string(domain.ProjectGit) ||
			value == string(domain.ProjectBind)
	case "target":
		return value == "" || value == "yard" || domain.SafeName(value)
	case "name":
		return domain.SafeProjectName(value)
	default:
		return false
	}
}

func (cli *CLI) runOwnerProjectState(
	ctx context.Context,
	service state.Service,
	yard domain.Context,
	arguments []string,
) int {
	if len(arguments) == 0 {
		cli.errorf("internal: _project-state expects preview, reserve, finalize, abort, upsert, remove or unregister")
		return 2
	}
	switch arguments[0] {
	case "preview":
		if len(arguments) < 5 {
			cli.errorf("internal: _project-state preview needs <source> <mode> <name> <explicit>")
			return 2
		}
		store, ok := service.Store.(*state.FileStore)
		if !ok {
			cli.errorf("internal: owner project preview requires the file store")
			return 1
		}
		admission, err := store.PreviewAdmission(
			ctx, arguments[1], domain.ProjectMode(arguments[2]),
			arguments[3], arguments[4] == "1", arguments[5:]...,
		)
		if err != nil {
			cli.errorf("preview owner project identity: %v", err)
			return 1
		}
		response := map[string]any{
			"projectId": admission.ProjectID,
			"name":      admission.Name,
			"existing":  admission.Existing,
		}
		if err := json.NewEncoder(cli.options.Stdout).Encode(response); err != nil {
			cli.errorf("encode owner project preview: %v", err)
			return 1
		}
	case "reserve":
		if len(arguments) < 6 {
			cli.errorf("internal: _project-state reserve needs <operation> <source> <mode> <name> <explicit>")
			return 2
		}
		store, ok := service.Store.(*state.FileStore)
		if !ok {
			cli.errorf("internal: owner project reservation requires the file store")
			return 1
		}
		admission, err := store.Admit(
			ctx, arguments[1], arguments[2], domain.ProjectMode(arguments[3]),
			arguments[4], arguments[5] == "1", arguments[6:]...,
		)
		if err != nil {
			cli.errorf("reserve owner project identity: %v", err)
			return 1
		}
		response := map[string]any{
			"projectId": admission.ProjectID,
			"name":      admission.Name,
			"reserved":  admission.Reservation != nil,
			"existing":  admission.Existing,
		}
		if err := json.NewEncoder(cli.options.Stdout).Encode(response); err != nil {
			cli.errorf("encode owner project reservation: %v", err)
			return 1
		}
	case "finalize":
		if len(arguments) != 9 {
			cli.errorf("internal: _project-state finalize needs <operation> <id> <name> <mode> <target> <source> <imported-at> <identity-version>")
			return 2
		}
		store, ok := service.Store.(*state.FileStore)
		if !ok {
			cli.errorf("internal: owner project finalize requires the file store")
			return 1
		}
		identityVersion, err := strconv.Atoi(arguments[8])
		if err != nil {
			cli.errorf("internal: invalid project identity version")
			return 2
		}
		record := domain.ProjectRecord{
			Schema: 1, IdentityVersion: identityVersion,
			ProjectID: arguments[2], Name: arguments[3],
			Mode: domain.ProjectMode(arguments[4]), Target: arguments[5],
			HostPath: arguments[6], SourceKey: state.SourceKey(arguments[6]),
			ImportedAt: arguments[7], YardPath: state.YardPath(arguments[2]),
			SSHHost: yard.SSHHost,
		}
		if record.Target != "" && record.Target != "yard" {
			record.Profile = record.Target
		}
		if err := store.FinalizeOperation(ctx, arguments[1], record); err != nil {
			cli.errorf("finalize owner project identity: %v", err)
			return 1
		}
	case "abort":
		if len(arguments) != 2 {
			cli.errorf("internal: _project-state abort needs <operation>")
			return 2
		}
		store, ok := service.Store.(*state.FileStore)
		if !ok {
			cli.errorf("internal: owner project abort requires the file store")
			return 1
		}
		if err := store.AbortAdmission(ctx, arguments[1]); err != nil {
			cli.errorf("abort owner project identity: %v", err)
			return 1
		}
	case "upsert":
		if len(arguments) != 5 && len(arguments) != 8 {
			cli.errorf("internal: _project-state upsert needs <id> <name> <mode> <target> [<source> <imported-at> <identity-version>]")
			return 2
		}
		hostPath, importedAt, identityVersion := "", "", 0
		if len(arguments) == 8 {
			hostPath, importedAt = arguments[5], arguments[6]
			parsedVersion, parseErr := strconv.Atoi(arguments[7])
			if parseErr != nil {
				cli.errorf("internal: invalid project identity version")
				return 2
			}
			identityVersion = parsedVersion
		}
		if err := service.UpsertProject(
			ctx, arguments[1], arguments[2], domain.ProjectMode(arguments[3]),
			arguments[4], yard.SSHHost, hostPath, importedAt, identityVersion,
		); err != nil {
			cli.errorf("converge owner project state: %v", err)
			return 1
		}
	case "remove":
		if len(arguments) != 3 {
			cli.errorf("internal: _project-state remove needs <id> <source-key>")
			return 2
		}
		if err := service.RemoveProject(ctx, arguments[1], arguments[2]); err != nil {
			cli.errorf("remove owner project state: %v", err)
			return 1
		}
	case "unregister":
		if len(arguments) != 2 {
			cli.errorf("internal: _project-state unregister needs <id>")
			return 2
		}
		if err := service.UnregisterYard(ctx, arguments[1]); err != nil {
			cli.errorf("converge owner project state: %v", err)
			return 1
		}
	default:
		cli.errorf("internal: _project-state expects preview, reserve, finalize, abort, upsert, remove or unregister")
		return 2
	}
	return 0
}
