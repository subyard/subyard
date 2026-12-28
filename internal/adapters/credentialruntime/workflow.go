package credentialruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Subyard/Subyard/internal/credential"
	"github.com/Subyard/Subyard/internal/domain"
)

type Prepared struct {
	Action       domain.ActionID
	Changed      bool
	Consequences []string
	Steps        []domain.OperationStep
	Binding      string `json:"-"`
	run          func(context.Context) error
}

// withPlan projects the native workflow's captured public metadata without
// exposing ciphertext, protected input or executable handler instructions.
func (prepared Prepared) withPlan(target, observed, desired, verify string, facts any) Prepared {
	decision := domain.StepApply
	if !prepared.Changed {
		decision = domain.StepSkip
	}
	consequence := ""
	if len(prepared.Consequences) != 0 {
		consequence = prepared.Consequences[0]
	}
	prepared.Steps = []domain.OperationStep{{ID: "credential", Target: target, Observed: observed, Desired: desired, Decision: decision, Preconditions: []string{"captured ledger and peer metadata remain unchanged"}, Verify: verify, Consequence: consequence}}
	payload, err := json.Marshal(struct {
		Action domain.ActionID
		Steps  []domain.OperationStep
		Facts  any
	}{prepared.Action, prepared.Steps, facts})
	if err != nil {
		panic("credential assessment must be JSON encodable")
	}
	digest := sha256.Sum256(payload)
	prepared.Binding = hex.EncodeToString(digest[:])
	return prepared
}

// withReaders shows how a new value is classified and every host that can read
// it. The plan binds what it shows through the operation digest.
func (prepared Prepared) withReaders(scope ledgerScope, spec revisionSpec) Prepared {
	step := prepared.Steps[0]
	show := func(id, desired, consequence string) {
		prepared.Consequences = append(prepared.Consequences, consequence)
		prepared.Steps = append(prepared.Steps, domain.OperationStep{ID: id, Target: step.Target, Observed: step.Observed,
			Desired: desired, Decision: step.Decision, Verify: step.Verify, Consequence: consequence})
	}
	sharing, exclusive := "shared through the synchronized ledger", "not exclusive"
	if scope == localLedger {
		sharing = "local-only: never leaves this host's ledger"
	}
	if spec.Exclusive {
		exclusive = "exclusive to yard " + spec.AssignedYard
	}
	show("classification", "approved classification", fmt.Sprintf("kind %s, zone %s, consumer %s; %s; %s",
		spec.Kind, spec.Zone, spec.Consumer, sharing, exclusive))
	for index, actor := range spec.Readers {
		show(fmt.Sprintf("reader-%d", index+1), "encrypted for host "+actor, "host "+actor+" can read the value")
	}
	return prepared
}

func (prepared Prepared) Execute(ctx context.Context) error {
	if prepared.run == nil {
		return errors.New("credential operation is not executable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return prepared.run(ctx)
}

func (runtime *Runtime) Prepare(ctx context.Context, entry string, arguments []string) (Prepared, error) {
	arguments = append([]string(nil), arguments...)
	switch entry {
	case "":
		return runtime.preparePublic(ctx, arguments)
	case "_exchange":
		return runtime.prepareExchange(arguments)
	case "_auto-worker":
		return runtime.prepareAutoWorker(arguments)
	case "_init-store":
		if len(arguments) != 0 {
			return Prepared{}, errors.New("credential store initializer takes no arguments")
		}
		pending, err := runtime.PQIdentityPending()
		if err != nil {
			return Prepared{}, err
		}
		changed := !runtime.Initialized() || pending
		return runtime.mutation(
			"keys.init-store", changed,
			[]string{"initialize the host-only encrypted credential ledger and its post-quantum identity"},
			func(ctx context.Context) error {
				if !changed {
					return nil
				}
				return runtime.Initialize(ctx)
			},
		), nil
	default:
		return Prepared{}, fmt.Errorf("unknown credential entrypoint %q", entry)
	}
}

func (runtime *Runtime) preparePublic(ctx context.Context, arguments []string) (Prepared, error) {
	if len(arguments) == 0 || arguments[0] == "-h" || arguments[0] == "--help" {
		return runtime.readOperation("keys.help", runtime.help), nil
	}
	subcommand := arguments[0]
	arguments = arguments[1:]
	switch subcommand {
	case "list":
		if err := onlyYes(arguments); err != nil {
			return Prepared{}, domain.UsageError{Cause: fmt.Errorf("keys list: %w", err)}
		}
		return runtime.readOperation("keys.list", runtime.list), nil
	case "status":
		if err := onlyYes(arguments); err != nil {
			return Prepared{}, domain.UsageError{Cause: fmt.Errorf("keys status: %w", err)}
		}
		return runtime.readOperation("keys.status", runtime.status), nil
	case "history":
		wanted, err := optionalValue(arguments)
		if err != nil {
			return Prepared{}, domain.UsageError{Cause: fmt.Errorf("keys history: %w", err)}
		}
		return runtime.readOperation("keys.history", func(ctx context.Context) error { return runtime.history(ctx, wanted) }), nil
	case "check-exclusive":
		zone, err := requiredValue(arguments, "check-exclusive needs a zone")
		if err != nil || !validZone(zone) {
			return Prepared{}, domain.UsageError{Cause: errors.New("check-exclusive needs a valid zone")}
		}
		return runtime.readOperation("keys.check-exclusive", func(ctx context.Context) error { return runtime.checkExclusive(ctx, zone) }), nil
	case "add":
		return runtime.prepareAdd(ctx, arguments)
	case "import":
		return runtime.prepareImport(ctx, arguments)
	case "rotate":
		return runtime.prepareRotate(ctx, arguments)
	case "rollback":
		return runtime.prepareRollback(ctx, arguments)
	case "revoke", "delete":
		return runtime.prepareTerminal(ctx, subcommand, arguments)
	case "resolve":
		return runtime.prepareResolve(ctx, arguments)
	case "materialize":
		return runtime.prepareMaterialize(ctx, arguments)
	case "sync":
		return runtime.prepareSync(ctx, arguments)
	case "auto-sync":
		return runtime.prepareAutoSync(arguments)
	case "trust":
		return runtime.prepareTrust(ctx, arguments)
	case "untrust":
		return runtime.prepareUntrust(ctx, arguments)
	case "move":
		return runtime.prepareMove(ctx, arguments)
	default:
		return Prepared{}, domain.UsageError{Cause: fmt.Errorf("unknown keys command %q (run: yard keys --help)", subcommand)}
	}
}

// PublicQuery classifies only valid credential readers, using their preparers' parsers.
func PublicQuery(arguments []string) bool {
	arguments = withoutYes(arguments)
	if len(arguments) == 0 {
		return false
	}
	verb, values := arguments[0], arguments[1:]
	switch verb {
	case "list", "status":
		return onlyYes(values) == nil
	case "history":
		wanted, err := optionalValue(values)
		return err == nil && (wanted == "" || validCredentialID(wanted))
	case "check-exclusive":
		zone, err := requiredValue(values, "check-exclusive needs a zone")
		return err == nil && validZone(zone)
	case "auto-sync":
		action, _, err := parseAutoSync(values)
		return err == nil && action == "status"
	case "import":
		return ImportPreview(values)
	default:
		return false
	}
}

func (runtime *Runtime) readOperation(action domain.ActionID, run func(context.Context) error) Prepared {
	return Prepared{Action: action, run: run}
}

func (runtime *Runtime) mutation(
	action domain.ActionID,
	changed bool,
	consequences []string,
	run func(context.Context) error,
) Prepared {
	if !changed {
		consequences = nil
	}
	return Prepared{Action: action, Changed: changed, Consequences: consequences, run: run}
}

func (runtime *Runtime) help(context.Context) error {
	fmt.Fprint(runtime.config.Stdout, `Usage: yard keys <command> [args]

Host-side encrypted credential ledger:
  trust @<HostID>|@peer [--manual-only]
  untrust @peer
  add <label> [--kind K] [--zone Z] [--consumer C] [--file PATH] [--local-only] [--exclusive]
  import <file> [--label L] [--kind K] [--zone Z] [--consumer C] [--dry-run]
  list | status | history [credential-id]
  sync [@peer|--all] [--now]
  auto-sync status|pause|resume [@peer|--all]
  materialize [zone|--all]
  rotate <credential-id> [--file PATH]
  rollback <credential-id> <revision-id>
  revoke <credential-id> | delete <credential-id>
  resolve <credential-id> --choose <revision>|--rotate [--file PATH]
  move <credential-id> @peer

Consumer none keeps credentials encrypted without materializing a file.
Secret values are read only after confirmation from a protected file, stdin or a silent TTY.
`)
	for _, consumer := range runtime.consumers {
		fmt.Fprintf(runtime.config.Stdout, "Profile consumer: %s (%s zone).\n", consumer.ID, consumer.Zone)
	}
	return nil
}

type addOptions struct {
	label, kind, zone, consumer, source string
	localOnly, exclusive                bool
	approval                            *protectedApproval
	readers                             []string // the hosts the plan showed
}

func parseAdd(arguments []string) (addOptions, error) {
	options := addOptions{kind: "opaque", zone: "global", consumer: "none"}
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "--kind", "--zone", "--consumer", "--file":
			index++
			if index >= len(arguments) {
				return options, fmt.Errorf("%s needs a value", argument)
			}
			if strings.HasPrefix(arguments[index], "-") {
				if argument == "--kind" {
					return options, fmt.Errorf("invalid credential kind %q", arguments[index])
				}
				return options, fmt.Errorf("%s needs a value", argument)
			}
			switch argument {
			case "--kind":
				options.kind = arguments[index]
			case "--zone":
				options.zone = arguments[index]
			case "--consumer":
				options.consumer = arguments[index]
			case "--file":
				options.source = arguments[index]
			}
		case "--local-only":
			options.localOnly = true
		case "--exclusive":
			options.exclusive = true
		case "-y", "--yes":
		default:
			if strings.HasPrefix(argument, "-") {
				return options, fmt.Errorf("unknown option %q", argument)
			}
			if options.label != "" {
				return options, errors.New("add takes one label")
			}
			options.label = argument
		}
	}
	if options.label == "" {
		return options, errors.New("keys add needs a label")
	}
	if err := validateClassification(options.label, options.kind, options.zone, options.consumer); err != nil {
		return options, err
	}
	return options, nil
}

func (runtime *Runtime) prepareAdd(ctx context.Context, arguments []string) (Prepared, error) {
	options, err := parseAdd(arguments)
	if err != nil {
		return Prepared{}, domain.UsageError{Cause: err}
	}
	if err := runtime.checkNewConsumer(options.consumer, options.zone); err != nil {
		return Prepared{}, err
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	if options.source != "" {
		options.source, err = runtime.validateImportPath(options.source)
		if err != nil {
			return Prepared{}, err
		}
	}
	if conflict, err := runtime.consumerConflict(ctx, options.consumer, options.zone); err != nil {
		return Prepared{}, err
	} else if conflict != "" {
		return Prepared{}, fmt.Errorf("consumer %s/%s is already owned by %s; rotate that credential instead",
			options.consumer, options.zone, conflict)
	}
	consequences := []string{
		fmt.Sprintf("add encrypted credential %q", options.label),
		fmt.Sprintf("kind=%s zone=%s consumer=%s local-only=%t exclusive=%t",
			options.kind, options.zone, options.consumer, options.localOnly, options.exclusive),
		"read the protected value only after confirmation and publish one signed immutable revision",
	}
	options.approval, err = runtime.captureProtectedApproval(ctx, options.source, options.consumer, options.zone)
	if err != nil {
		return Prepared{}, err
	}
	scope, spec, err := runtime.addSpec(options)
	if err != nil {
		return Prepared{}, err
	}
	options.readers = spec.Readers
	return runtime.mutation("keys.add", true, consequences, func(ctx context.Context) error {
		return runtime.withLock(ctx, func() error {
			if err := options.approval.check(ctx, runtime); err != nil {
				return err
			}
			payload, err := runtime.capturePayload(options.source)
			if err != nil {
				return err
			}
			defer clear(payload)
			if err := runtime.rejectProductionPayload(payload); err != nil {
				return err
			}
			credentialID, err := runtime.add(ctx, options, payload)
			if err != nil {
				return err
			}
			fmt.Fprintf(runtime.config.Stderr, "  [ ok ] added credential %s (%s)\n", credentialID, options.label)
			return nil
		})
	}).withPlan("new credential/consumer/"+options.consumer+"/zone/"+options.zone, "captured recipient and consumer metadata; protected value unread", "publish one signed immutable revision with the approved classification and recipients", "native signed ledger readback has the approved classification and recipient set; protected source retained", []any{options, options.approval.binding}).withReaders(scope, spec), nil
}

func (runtime *Runtime) add(ctx context.Context, options addOptions, payload []byte) (string, error) {
	if !options.localOnly {
		if err := runtime.refreshShared(ctx); err != nil {
			return "", err
		}
	}
	if err := options.approval.check(ctx, runtime); err != nil {
		return "", err
	}
	scope, spec, err := runtime.addSpec(options)
	if err != nil {
		return "", err
	}
	spec.Readers = options.readers
	metadata, err := runtime.publish(ctx, scope, spec, payload)
	return metadata.CredentialID, err
}

// addSpec is the revision a confirmed add writes, with its current readers.
func (runtime *Runtime) addSpec(options addOptions) (ledgerScope, revisionSpec, error) {
	scope := sharedLedger
	if options.localOnly {
		scope = localLedger
	}
	identity, err := runtime.Identity()
	if err != nil {
		return "", revisionSpec{}, err
	}
	recipients := []string{identity.ActorID}
	if scope == sharedLedger {
		recipients, err = runtime.recipientActors()
		if err != nil {
			return "", revisionSpec{}, err
		}
	}
	spec := revisionSpec{
		Label: options.label, Kind: options.kind, Zone: options.zone, Consumer: options.consumer,
		State: "active", RecipientActors: recipients, Exclusive: options.exclusive,
		Syncable: scope == sharedLedger, NewValue: true,
	}
	if options.exclusive {
		spec.AuthorityHost = identity.ActorID
		spec.AssignedYard = runtime.ownKey()
		spec.AssignmentEpoch = 1
	}
	spec.Readers, err = runtime.withoutRetired(recipients)
	return scope, spec, err
}

type importOptions struct {
	addOptions
	dryRun bool
}

// ImportPreview reports a syntactically valid import dry run.
func ImportPreview(arguments []string) bool {
	options, err := parseImport(arguments)
	return err == nil && options.dryRun
}

func parseImport(arguments []string) (importOptions, error) {
	options := importOptions{addOptions: addOptions{kind: "file"}}
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch argument {
		case "--label", "--kind", "--zone", "--consumer":
			index++
			if index >= len(arguments) || strings.HasPrefix(arguments[index], "-") {
				return options, fmt.Errorf("%s needs a value", argument)
			}
			switch argument {
			case "--label":
				options.label = arguments[index]
			case "--kind":
				options.kind = arguments[index]
			case "--zone":
				options.zone = arguments[index]
			case "--consumer":
				options.consumer = arguments[index]
			}
		case "--local-only":
			options.localOnly = true
		case "--exclusive":
			options.exclusive = true
		case "--dry-run":
			options.dryRun = true
		case "-y", "--yes":
		default:
			if strings.HasPrefix(argument, "-") {
				return options, fmt.Errorf("unknown option %q", argument)
			}
			if options.source != "" {
				return options, errors.New("import takes one source file")
			}
			options.source = argument
		}
	}
	if options.source == "" {
		return options, errors.New("keys import needs a source file")
	}
	return options, nil
}

func (runtime *Runtime) prepareImport(ctx context.Context, arguments []string) (Prepared, error) {
	options, err := parseImport(arguments)
	if err != nil {
		return Prepared{}, domain.UsageError{Cause: err}
	}
	real, err := runtime.validateImportPath(options.source)
	if err != nil {
		return Prepared{}, err
	}
	options.source = real
	if options.label == "" {
		options.label = filepath.Base(real)
	}
	if options.consumer == "" {
		options.consumer = runtime.detectConsumer(real)
	}
	if options.zone == "" {
		options.zone = runtime.detectZone(real)
	}
	if err := validateClassification(options.label, options.kind, options.zone, options.consumer); err != nil {
		return Prepared{}, err
	}
	if err := runtime.checkNewConsumer(options.consumer, options.zone); err != nil {
		return Prepared{}, err
	}
	info, err := os.Stat(real)
	if err != nil {
		return Prepared{}, err
	}
	fmt.Fprintf(runtime.config.Stdout,
		"source: %s\nlabel: %s\nkind: %s\nzone: %s\nconsumer: %s\npolicy: %s\nexclusive: %t\nsize: %d bytes\n",
		real, options.label, options.kind, options.zone, options.consumer,
		map[bool]string{true: "local-only", false: "syncable"}[options.localOnly], options.exclusive, info.Size())
	if options.dryRun {
		return runtime.readOperation("keys.import-dry-run", func(context.Context) error {
			fmt.Fprintln(runtime.config.Stdout, "dry-run only; no value was read and no ledger changed")
			return nil
		}), nil
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	if conflict, err := runtime.consumerConflict(ctx, options.consumer, options.zone); err != nil {
		return Prepared{}, err
	} else if conflict != "" {
		return Prepared{}, fmt.Errorf("consumer %s/%s is already owned by %s; rotate it instead",
			options.consumer, options.zone, conflict)
	}
	options.approval, err = runtime.captureProtectedApproval(ctx, options.source, options.consumer, options.zone)
	if err != nil {
		return Prepared{}, err
	}
	scope, spec, err := runtime.addSpec(options.addOptions)
	if err != nil {
		return Prepared{}, err
	}
	options.readers = spec.Readers
	source := strconv.Quote(real)
	if len(source) > 200 { // Within the limit of a step fact the end names the file.
		source = "..." + strings.ToValidUTF8(source[len(source)-200:], "")
	}
	return runtime.mutation("keys.import", true, []string{
		fmt.Sprintf("import static credential file %s as %q", source, options.label),
		"read the protected source only after confirmation",
		"encrypt it into the host-only ledger and keep the source file",
	}, func(ctx context.Context) error {
		return runtime.withLock(ctx, func() error {
			if err := options.approval.check(ctx, runtime); err != nil {
				return err
			}
			payload, err := runtime.capturePayload(options.source)
			if err != nil {
				return err
			}
			defer clear(payload)
			if err := runtime.rejectProductionPayload(payload); err != nil {
				return err
			}
			credentialID, err := runtime.add(ctx, options.addOptions, payload)
			if err != nil {
				return err
			}
			fmt.Fprintf(runtime.config.Stderr, "  [ ok ] imported credential %s; source file was kept\n", credentialID)
			return nil
		})
	}).withPlan("new credential/consumer/"+options.consumer+"/zone/"+options.zone, "captured source and recipient metadata; protected value unread", "publish one signed immutable imported revision with the approved classification and recipients", "native signed ledger readback verifies the approved revision; original protected source retained", []any{options, options.approval.binding}).withReaders(scope, spec), nil
}

func (runtime *Runtime) prepareRotate(ctx context.Context, arguments []string) (Prepared, error) {
	credentialID, source, err := parseCredentialAndFile(arguments)
	if err != nil {
		return Prepared{}, domain.UsageError{Cause: fmt.Errorf("keys rotate: %w", err)}
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	expectedScope, expectedHead, err := runtime.singleHead(ctx, credentialID)
	if err != nil {
		return Prepared{}, fmt.Errorf("credential %q: %w", credentialID, err)
	}
	if expectedHead.State != "active" {
		return Prepared{}, errors.New("rotate cannot resurrect a revoked/deleted credential; add a new credential")
	}
	if source != "" {
		source, err = runtime.validateImportPath(source)
		if err != nil {
			return Prepared{}, err
		}
	}
	approval, err := runtime.captureProtectedApproval(ctx, source, expectedHead.Consumer, expectedHead.Zone)
	if err != nil {
		return Prepared{}, err
	}
	expected := specFromMetadata(expectedHead)
	if expected.Readers, err = runtime.withoutRetired(expected.RecipientActors); err != nil {
		return Prepared{}, err
	}
	return runtime.mutation("keys.rotate", true, []string{
		fmt.Sprintf("rotate credential %q (%s)", expectedHead.Label, credentialID),
		"read the replacement only after confirmation and publish a signed successor",
	}, func(ctx context.Context) error {
		return runtime.withLock(ctx, func() error {
			if err := approval.check(ctx, runtime); err != nil {
				return err
			}
			scope, head, err := runtime.singleHead(ctx, credentialID)
			if err != nil {
				return fmt.Errorf("credential %q has multiple heads; use resolve --rotate", credentialID)
			}
			if scope != expectedScope || head.RevisionID != expectedHead.RevisionID || head.State != "active" {
				return fmt.Errorf("%w: credential head changed while awaiting confirmation", domain.ErrPlanStale)
			}
			payload, err := runtime.capturePayload(source)
			if err != nil {
				return err
			}
			defer clear(payload)
			payload, err = runtime.preserveCredentialSettings(ctx, scope, head, payload)
			defer clear(payload)
			if err != nil {
				return err
			}
			if err := runtime.rejectProductionPayload(payload); err != nil {
				return err
			}
			spec := specFromMetadata(head)
			spec.State, spec.Parents, spec.NewValue = "active", []string{head.RevisionID}, true
			spec.Readers = expected.Readers
			if err := approval.check(ctx, runtime); err != nil {
				return err
			}
			if _, err := runtime.publish(ctx, scope, spec, payload); err != nil {
				return err
			}
			fmt.Fprintf(runtime.config.Stderr, "  [ ok ] rotated credential %q\n", credentialID)
			return nil
		})
	}).withPlan("credential/"+credentialID, "active revision "+expectedHead.RevisionID+"; replacement unread", "publish one successor of the approved revision with its original recipients", "native signed ledger readback verifies the approved parent, classification and recipients", []any{expectedScope, expectedHead, approval.binding}).withReaders(expectedScope, expected), nil
}

func parseRollback(arguments []string) (string, string, error) {
	values := withoutYes(arguments)
	if len(values) != 2 || !validCredentialID(values[0]) || !domain.SafeID(values[1]) {
		return "", "", errors.New("keys rollback needs a credential ID and revision ID")
	}
	credentialID, revisionID := values[0], values[1]
	return credentialID, revisionID, nil
}

func (runtime *Runtime) prepareRollback(ctx context.Context, arguments []string) (Prepared, error) {
	credentialID, revisionID, err := parseRollback(arguments)
	if err != nil {
		return Prepared{}, domain.UsageError{Cause: err}
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	expectedScope, expectedHead, err := runtime.singleHead(ctx, credentialID)
	if err != nil {
		return Prepared{}, err
	}
	if expectedHead.State != "active" {
		return Prepared{}, errors.New("rollback cannot resurrect a revoked/deleted credential; add a new credential")
	}
	targetPath := runtime.recordPath(expectedScope, credentialID, revisionID)
	expectedTarget, err := runtime.readRecordMetadata(targetPath)
	if err != nil || expectedTarget.CredentialID != credentialID {
		return Prepared{}, fmt.Errorf("unknown revision %q", revisionID)
	}
	if err := runtime.requireCounted(ctx, expectedScope, expectedTarget); err != nil {
		return Prepared{}, err
	}
	return runtime.mutation("keys.rollback", true, []string{
		fmt.Sprintf("roll back credential %q to revision %s", credentialID, revisionID),
		"decrypt the historical value and publish it as a new immutable successor",
	}, func(ctx context.Context) error {
		return runtime.withLock(ctx, func() error {
			scope, head, err := runtime.singleHead(ctx, credentialID)
			if err != nil {
				return err
			}
			if scope != expectedScope || head.RevisionID != expectedHead.RevisionID || head.State != "active" {
				return fmt.Errorf("%w: credential head changed while awaiting confirmation", domain.ErrPlanStale)
			}
			target, err := runtime.readRecordMetadata(targetPath)
			if err != nil || target.RevisionID != expectedTarget.RevisionID || target.CredentialID != credentialID {
				return fmt.Errorf("%w: rollback revision changed while awaiting confirmation", domain.ErrPlanStale)
			}
			payload, err := runtime.decrypt(ctx, scope, target)
			if err != nil {
				return errors.New("historical revision cannot be decrypted")
			}
			defer clear(payload)
			payload, err = runtime.preserveCredentialSettings(ctx, scope, head, payload)
			defer clear(payload)
			if err != nil {
				return err
			}
			if err := runtime.rejectProductionPayload(payload); err != nil {
				return err
			}
			spec := specFromMetadata(head)
			spec.State, spec.Parents, spec.NewValue = "active", []string{head.RevisionID}, true
			spec.ValueFrom = []string{target.RevisionID}
			if _, err := runtime.publish(ctx, scope, spec, payload); err != nil {
				return err
			}
			fmt.Fprintf(runtime.config.Stderr, "  [ ok ] rolled back credential %q to %s\n", credentialID, revisionID)
			return nil
		})
	}).withPlan("credential/"+credentialID, "active revision "+expectedHead.RevisionID, "publish successor of historical revision "+revisionID, "successor is active and has the selected historical encrypted value", []any{expectedScope, expectedHead, expectedTarget}), nil
}

func (runtime *Runtime) prepareTerminal(
	ctx context.Context,
	action string,
	arguments []string,
) (Prepared, error) {
	credentialID, err := requiredValue(arguments, action+" needs a credential ID")
	if err != nil || !validCredentialID(credentialID) {
		return Prepared{}, domain.UsageError{Cause: errors.New(action + " needs a valid credential ID")}
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	state := "revoked"
	if action == "delete" {
		state = "tombstone"
	}
	expectedScope, _, expectedHeads, err := runtime.credentialHeads(ctx, credentialID)
	if err != nil || len(expectedHeads) == 0 {
		return Prepared{}, firstError(err, errors.New("credential has no revisions"))
	}
	expectedHeadIDs := headIDs(expectedHeads)
	changed := len(expectedHeads) != 1 || expectedHeads[0].State != state
	actionID := domain.ActionID("keys.revoke")
	if action == "delete" {
		actionID = "keys.delete-tombstone"
	}
	return runtime.mutation(actionID, changed, []string{
		fmt.Sprintf("%s credential %q", action, credentialID),
		fmt.Sprintf("publish a %s revision and remove its materialized consumer", state),
	}, func(ctx context.Context) error {
		return runtime.withLock(ctx, func() error {
			scope, revisions, heads, err := runtime.credentialHeads(ctx, credentialID)
			if err != nil || len(heads) == 0 {
				return firstError(err, errors.New("credential has no revisions"))
			}
			if scope != expectedScope || !slices.Equal(headIDs(heads), expectedHeadIDs) {
				return fmt.Errorf("%w: credential heads changed while awaiting confirmation", domain.ErrPlanStale)
			}
			if !changed {
				return nil
			}
			_ = revisions
			recipients := credential.RecipientIntersection(heads)
			if len(recipients) == 0 {
				identity, err := runtime.Identity()
				if err != nil {
					return err
				}
				recipients = []string{identity.ActorID}
			}
			spec := specFromMetadata(heads[0])
			spec.State, spec.Parents, spec.RecipientActors = state, headIDs(heads), recipients
			if _, err := runtime.publish(ctx, scope, spec, nil); err != nil {
				return err
			}
			if err := runtime.materializeCredential(ctx, scope, credentialID, true); err != nil {
				return err
			}
			fmt.Fprintf(runtime.config.Stderr, "  [ ok ] credential %q is %s\n", credentialID, state)
			return nil
		})
	}).withPlan("credential/"+credentialID, "heads "+strings.Join(expectedHeadIDs, ","), "publish "+state+" successor and remove mapped consumer", "ledger head is "+state+" and mapped consumer is absent", []any{expectedScope, expectedHeads, state}), nil
}

func parseResolve(arguments []string) (string, string, string, string, error) {
	values := withoutYes(arguments)
	if len(values) < 2 || !validCredentialID(values[0]) {
		return "", "", "", "", errors.New("keys resolve needs a credential ID and --choose REV or --rotate")
	}
	credentialID := values[0]
	mode, chosen, source := "", "", ""
	for index := 1; index < len(values); index++ {
		switch values[index] {
		case "--choose":
			index++
			if index >= len(values) || strings.HasPrefix(values[index], "-") {
				return "", "", "", "", errors.New("--choose needs a revision")
			}
			mode, chosen = "choose", values[index]
		case "--rotate":
			mode = "rotate"
		case "--file":
			index++
			if index >= len(values) || strings.HasPrefix(values[index], "-") {
				return "", "", "", "", errors.New("--file needs a path")
			}
			source = values[index]
		default:
			return "", "", "", "", fmt.Errorf("unexpected argument %q", values[index])
		}
	}
	if mode == "" || mode == "choose" && !domain.SafeID(chosen) {
		return "", "", "", "", errors.New("resolve needs --choose REV or --rotate")
	}
	return credentialID, mode, chosen, source, nil
}

func (runtime *Runtime) prepareResolve(ctx context.Context, arguments []string) (Prepared, error) {
	credentialID, mode, chosen, source, err := parseResolve(arguments)
	if err != nil {
		return Prepared{}, domain.UsageError{Cause: err}
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	expectedScope, _, expectedHeads, err := runtime.credentialHeads(ctx, credentialID)
	if err != nil {
		return Prepared{}, err
	}
	if len(expectedHeads) <= 1 {
		return Prepared{}, fmt.Errorf("credential %q has no unresolved multi-head", credentialID)
	}
	recipients := credential.RecipientIntersection(expectedHeads)
	if len(recipients) == 0 {
		return Prepared{}, errors.New("heads have no common authorized recipient")
	}
	var expectedChosen domain.CredentialMetadata
	if mode == "choose" {
		expectedChosen, err = runtime.readRecordMetadata(runtime.recordPath(expectedScope, credentialID, chosen))
		if err != nil || expectedChosen.CredentialID != credentialID {
			return Prepared{}, fmt.Errorf("unknown revision %q", chosen)
		}
		if err := runtime.requireCounted(ctx, expectedScope, expectedChosen); err != nil {
			return Prepared{}, err
		}
	}
	if mode == "rotate" && source != "" {
		source, err = runtime.validateImportPath(source)
		if err != nil {
			return Prepared{}, err
		}
	}
	var approval *protectedApproval
	if mode == "rotate" {
		approval, err = runtime.captureProtectedApproval(ctx, source, expectedHeads[0].Consumer, expectedHeads[0].Zone)
		if err != nil {
			return Prepared{}, err
		}
	}
	expected := specFromMetadata(expectedHeads[0])
	if expected.Readers, err = runtime.withoutRetired(recipients); err != nil {
		return Prepared{}, err
	}
	expectedHeadIDs := headIDs(expectedHeads)
	actionID := domain.ActionID("keys.resolve-choose")
	if mode == "rotate" {
		actionID = "keys.resolve-rotate"
	}
	consequences := []string{
		fmt.Sprintf("resolve all heads of credential %q", credentialID),
		map[string]string{"choose": "publish the chosen encrypted value as one successor", "rotate": "read an explicit replacement after confirmation"}[mode],
	}
	for _, head := range expectedHeads {
		if head.RevisionID != chosen {
			consequences = append(consequences, fmt.Sprintf("supersede head %s written by %s", head.RevisionID, head.ActorID))
		}
	}
	prepared := runtime.mutation(actionID, true, consequences, func(ctx context.Context) error {
		return runtime.withLock(ctx, func() error {
			if err := approval.check(ctx, runtime); err != nil {
				return err
			}
			scope, _, heads, err := runtime.credentialHeads(ctx, credentialID)
			if err != nil {
				return err
			}
			if scope != expectedScope || !slices.Equal(headIDs(heads), expectedHeadIDs) {
				return fmt.Errorf("%w: credential heads changed while awaiting confirmation", domain.ErrPlanStale)
			}
			template := heads[0]
			var payload []byte
			if mode == "choose" {
				chosenMetadata, err := runtime.readRecordMetadata(runtime.recordPath(scope, credentialID, chosen))
				if err != nil || chosenMetadata.RevisionID != expectedChosen.RevisionID {
					return fmt.Errorf("%w: chosen revision changed while awaiting confirmation", domain.ErrPlanStale)
				}
				template = chosenMetadata
				payload, err = runtime.decrypt(ctx, scope, chosenMetadata)
				if err != nil {
					return errors.New("chosen revision cannot be decrypted")
				}
			} else {
				payload, err = runtime.capturePayload(source)
				if err != nil {
					return err
				}
				if err := runtime.rejectProductionPayload(payload); err != nil {
					clear(payload)
					return err
				}
			}
			defer clear(payload)
			payload, err = runtime.preserveResolvedSettings(ctx, scope, heads, payload)
			defer clear(payload)
			if err != nil {
				return err
			}
			spec := specFromMetadata(template)
			spec.State, spec.Parents, spec.RecipientActors = "active", headIDs(heads), recipients
			spec.NewValue, spec.Readers = true, expected.Readers
			if mode == "choose" {
				spec.ValueFrom = []string{chosen}
			}
			if err := approval.check(ctx, runtime); err != nil {
				return err
			}
			if _, err := runtime.publish(ctx, scope, spec, payload); err != nil {
				return err
			}
			fmt.Fprintf(runtime.config.Stderr, "  [ ok ] resolved credential %q\n", credentialID)
			return nil
		})
	})
	if mode == "choose" {
		prepared = prepared.withPlan("credential/"+credentialID, "heads "+strings.Join(expectedHeadIDs, ","), "publish chosen revision "+chosen+" as sole successor", "sole active successor contains selected historical encrypted value and approved parent heads", []any{expectedScope, expectedHeads, expectedChosen, recipients})
	} else {
		prepared = prepared.withPlan("credential/"+credentialID, "heads "+strings.Join(expectedHeadIDs, ",")+"; replacement unread", "publish sole successor with approved parents and common recipients", "native signed ledger readback verifies original parents and recipient intersection", []any{expectedScope, expectedHeads, recipients, approval.binding}).withReaders(expectedScope, expected)
	}
	return prepared, nil
}

func parseMaterialize(arguments []string) (string, error) {
	values := withoutYes(arguments)
	zone := ""
	if len(values) > 1 {
		return "", errors.New("materialize accepts one zone or --all")
	}
	if len(values) == 1 && values[0] != "--all" {
		if !validZone(values[0]) {
			return "", fmt.Errorf("invalid zone %q", values[0])
		}
		zone = values[0]
	}
	return zone, nil
}

func (runtime *Runtime) prepareMaterialize(ctx context.Context, arguments []string) (Prepared, error) {
	zone, err := parseMaterialize(arguments)
	if err != nil {
		return Prepared{}, domain.UsageError{Cause: err}
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	expected, err := runtime.materializationSnapshot(ctx, zone)
	if err != nil {
		return Prepared{}, err
	}
	changed, err := runtime.materializationChanged(ctx, zone)
	if err != nil {
		return Prepared{}, err
	}
	return runtime.mutation("keys.materialize", changed, []string{
		"materialize authorized active credential heads",
		"atomically replace only verified mode-0600 consumer files",
	}, func(ctx context.Context) error {
		return runtime.withLock(ctx, func() error {
			current, err := runtime.materializationSnapshot(ctx, zone)
			if err != nil || metadataDigest(current) != metadataDigest(expected) {
				return fmt.Errorf("%w: materialization targets changed while awaiting confirmation", domain.ErrPlanStale)
			}
			if !changed {
				return nil
			}
			return runtime.materializeAll(ctx, zone, false)
		})
	}).withMaterializationPlan(expected), nil
}

func (runtime *Runtime) materializationChanged(ctx context.Context, zone string) (bool, error) {
	all, err := runtime.allRecords(ctx)
	if err != nil {
		return false, err
	}
	var identity *Identity
	changed := false
	for _, scope := range []ledgerScope{sharedLedger, localLedger} {
		for _, credentialID := range credentialIDs(all[scope]) {
			heads := credential.Heads(all[scope], credentialID)
			if len(heads) != 1 {
				return false, fmt.Errorf("%s has %d heads; resolve before materializing", credentialID, len(heads))
			}
			head := heads[0]
			if zone != "" && head.Zone != zone {
				continue
			}
			destination, mapped, err := runtime.materializedPath(ctx, head)
			if err != nil {
				return false, err
			}
			if !mapped {
				continue
			}
			if runtime.removesConsumerFile(head) {
				if _, err := os.Lstat(destination); err == nil {
					changed = true
				} else if !errors.Is(err, os.ErrNotExist) {
					return false, err
				}
				continue
			}
			if identity == nil {
				value, err := runtime.Identity()
				if err != nil {
					return false, err
				}
				identity = &value
			}
			if contains(head.RecipientActors, identity.ActorID) {
				// Equality requires decryption, so active mapped consumers are
				// conservatively assessed as changed without opening plaintext.
				changed = true
			}
		}
	}
	return changed, nil
}

func (runtime *Runtime) prepareSync(ctx context.Context, arguments []string) (Prepared, error) {
	values := withoutYes(arguments)
	target := ""
	for _, value := range values {
		switch {
		case value == "--all" || value == "--now":
		case strings.HasPrefix(value, "@") && domain.SafeName(strings.TrimPrefix(value, "@")):
			if target != "" {
				return Prepared{}, domain.UsageError{Cause: errors.New("sync accepts at most one peer")}
			}
			target = strings.TrimPrefix(value, "@")
		default:
			return Prepared{}, domain.UsageError{Cause: fmt.Errorf("keys sync: unexpected %q", value)}
		}
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	selected := []domain.CredentialPeer{}
	if target != "" {
		peer, err := runtime.peer(target)
		if err != nil {
			return Prepared{}, err
		}
		role, err := peerRole(peer)
		if err != nil {
			return Prepared{}, err
		}
		if role != "active" {
			return Prepared{}, fmt.Errorf("peer %q is passive (respond-only); register a reverse route first", target)
		}
		selected = append(selected, peer)
	} else {
		peers, err := runtime.peers()
		if err != nil {
			return Prepared{}, err
		}
		for _, peer := range peers {
			role, err := peerRole(peer)
			if err != nil {
				return Prepared{}, err
			}
			if role == "active" {
				selected = append(selected, peer)
			}
		}
	}
	expectedHeads, err := runtime.headSnapshot(ctx)
	if err != nil {
		return Prepared{}, err
	}
	byName, err := runtime.nameAssignments(ctx)
	if err != nil {
		return Prepared{}, err
	}
	consequences := []string{
		map[bool]string{true: "synchronize the signed credential ledger with " + target, false: "synchronize all active credential peers"}[target != ""],
		"verify append-only history, signatures, ciphertext recipients and DAG policy before merge",
	}
	for _, head := range byName {
		consequences = append(consequences, fmt.Sprintf("assign exclusive credential %q to yard %s by its stable ID %s", head.CredentialID, runtime.config.Context, runtime.config.ContextID))
	}
	prepared := runtime.mutation("keys.sync", len(selected) != 0 || len(byName) != 0, consequences, func(ctx context.Context) error {
		if len(selected) == 0 && len(byName) == 0 {
			return nil
		}
		// The lock covers the checks and the local assignments; each peer
		// sync takes it only for its local steps.
		if err := runtime.withLock(ctx, func() error {
			if err := runtime.requireInitialized(); err != nil {
				return err
			}
			runtime.ensurePQIdentityBestEffort(ctx)
			currentHeads, err := runtime.headSnapshot(ctx)
			if err != nil || !slices.Equal(currentHeads, expectedHeads) {
				return fmt.Errorf("%w: credential heads changed while awaiting confirmation", domain.ErrPlanStale)
			}
			for _, expected := range selected {
				if peer, err := runtime.peer(expected.Name); err != nil || peer != expected {
					return fmt.Errorf("%w: credential peer %q changed while awaiting confirmation", domain.ErrPlanStale, expected.Name)
				}
			}
			return runtime.keyAssignmentsByID(ctx, byName)
		}); err != nil {
			return err
		}
		var failures []error
		for _, expected := range selected {
			if err := runtime.syncPreparedPeer(ctx, expected); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	})
	// Each re-keyed assignment is its own step, so a plan without active peers
	// still names what the sync changes.
	for index, head := range byName {
		prepared.Steps = append(prepared.Steps, domain.OperationStep{
			ID: fmt.Sprintf("assignment-%d", index), Target: "credential/" + head.CredentialID,
			Observed: "assigned to yard " + head.AssignedYard, Desired: "assigned to yard ID " + runtime.config.ContextID,
			Decision: domain.StepApply, Preconditions: []string{"captured credential head remains unchanged"},
			Verify:      "the credential has one head assigned to the yard ID",
			Consequence: fmt.Sprintf("assign exclusive credential %q to yard %s by its stable ID %s", head.CredentialID, runtime.config.Context, runtime.config.ContextID),
		})
	}
	return prepared.withPeerPlan(selected, "synchronize signed ledger with this captured active peer", "native signature, recipient and DAG verification succeeds", expectedHeads), nil
}

// nameAssignments lists the exclusive credentials this host's authority
// assigns to this yard by name while the yard has a stable ID. A credential
// with several heads waits for its conflict to be resolved.
func (runtime *Runtime) nameAssignments(ctx context.Context) ([]domain.CredentialMetadata, error) {
	if runtime.config.ContextID == "" {
		return nil, nil
	}
	all, err := runtime.allRecords(ctx)
	if err != nil {
		return nil, err
	}
	actor, named := runtime.actorID(), runtime.currentYardID()
	var result []domain.CredentialMetadata
	for _, credentialID := range credentialIDs(all[sharedLedger]) {
		heads := credential.Heads(all[sharedLedger], credentialID)
		if len(heads) == 1 && heads[0].Exclusive && heads[0].State == "active" && heads[0].AuthorityHost == actor && heads[0].AssignedYard == named {
			result = append(result, heads[0])
		}
	}
	return result, nil
}

// keyAssignmentsByID republishes each captured assignment of this yard by
// name as an assignment by its stable ID with the next epoch. The yard keeps
// the credential; a rename then needs no move. The caller holds the lock.
func (runtime *Runtime) keyAssignmentsByID(ctx context.Context, heads []domain.CredentialMetadata) error {
	for _, expected := range heads {
		scope, head, err := runtime.singleHead(ctx, expected.CredentialID)
		if err != nil || scope != sharedLedger || !sameCredentialMetadata(head, expected) {
			return fmt.Errorf("%w: exclusive assignment of %q changed while awaiting confirmation", domain.ErrPlanStale, expected.CredentialID)
		}
		if err := runtime.reassign(ctx, sharedLedger, head, runtime.ownKey()); err != nil {
			return err
		}
		if err := runtime.materializeCredential(ctx, sharedLedger, head.CredentialID, true); err != nil {
			return err
		}
		fmt.Fprintf(runtime.config.Stderr, "  [ ok ] exclusive credential %q is assigned to this yard by its stable ID\n", head.CredentialID)
	}
	return nil
}

// reassign publishes the next revision of head, assigned to assignment with
// the next epoch. The caller holds the lock.
func (runtime *Runtime) reassign(ctx context.Context, scope ledgerScope, head domain.CredentialMetadata, assignment string) error {
	moved, err := credential.MoveAssignment(head, head.AuthorityHost, assignment, head.AssignmentEpoch)
	if err != nil {
		return err
	}
	payload, err := runtime.decrypt(ctx, scope, head)
	if err != nil {
		return fmt.Errorf("credential %q payload cannot be decrypted", head.CredentialID)
	}
	defer clear(payload)
	spec := specFromMetadata(head)
	spec.State, spec.Parents = "active", []string{head.RevisionID}
	spec.AssignedYard, spec.AssignmentEpoch = moved.AssignedYard, moved.AssignmentEpoch
	_, err = runtime.publish(ctx, scope, spec, payload)
	return err
}

func parseAutoSync(arguments []string) (string, string, error) {
	values := withoutYes(arguments)
	action := "status"
	if len(values) != 0 {
		action, values = values[0], values[1:]
	}
	if action == "status" {
		if len(values) != 0 {
			return "", "", errors.New("auto-sync status takes no target")
		}
		return action, "", nil
	}
	if action != "pause" && action != "resume" {
		return "", "", errors.New("auto-sync expects status, pause or resume")
	}
	target := ""
	for _, value := range values {
		if value == "--all" {
			continue
		}
		if !strings.HasPrefix(value, "@") || !domain.SafeName(strings.TrimPrefix(value, "@")) || target != "" {
			return "", "", fmt.Errorf("auto-sync: unexpected %q", value)
		}
		target = strings.TrimPrefix(value, "@")
	}
	return action, target, nil
}

func (runtime *Runtime) prepareAutoSync(arguments []string) (Prepared, error) {
	action, target, err := parseAutoSync(arguments)
	if err != nil {
		return Prepared{}, domain.UsageError{Cause: err}
	}
	if action == "status" {
		return runtime.readOperation("keys.auto-sync-status", runtime.status), nil
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	peers, err := runtime.peers()
	if err != nil {
		return Prepared{}, err
	}
	selected := make([]domain.CredentialPeer, 0, len(peers))
	matched := target == ""
	desiredManual := action == "pause"
	changed := false
	for _, peer := range peers {
		if target != "" && peer.Name != target {
			continue
		}
		matched = true
		role, err := peerRole(peer)
		if err != nil {
			return Prepared{}, err
		}
		if role != "active" {
			if target != "" {
				return Prepared{}, fmt.Errorf("peer %q is passive (respond-only); register a reverse route first", target)
			}
			continue
		}
		selected = append(selected, peer)
		changed = changed || peer.ManualOnly != desiredManual
	}
	if !matched {
		return Prepared{}, fmt.Errorf("credential peer %q is not enrolled", target)
	}
	return runtime.mutation(domain.ActionID("keys.auto-sync-"+action), changed, []string{
		fmt.Sprintf("%s automatic credential synchronization", action),
		"update only active outbound peer policy; passive peers remain respond-only",
	}, func(ctx context.Context) error {
		return runtime.withLock(ctx, func() error {
			for _, expected := range selected {
				current, err := runtime.peer(expected.Name)
				if err != nil || current != expected {
					return fmt.Errorf("%w: peer %q policy changed while awaiting confirmation", domain.ErrPlanStale, expected.Name)
				}
			}
			for _, expected := range selected {
				peer, err := runtime.peer(expected.Name)
				if err != nil {
					return err
				}
				role, err := peerRole(peer)
				if err != nil {
					return err
				}
				if role != "active" || peer != expected {
					return fmt.Errorf("%w: peer %q policy changed while awaiting confirmation", domain.ErrPlanStale, peer.Name)
				}
				if !changed {
					continue
				}
				peer.ManualOnly = desiredManual
				payload, err := json.MarshalIndent(peer, "", "  ")
				if err != nil {
					return err
				}
				path, _ := runtime.peerPath(peer.Name)
				if err := atomicWrite(path, append(payload, '\n'), 0o600); err != nil {
					return err
				}
			}
			fmt.Fprintf(runtime.config.Stderr, "  [ ok ] automatic credential sync %sd\n", action)
			return nil
		})
	}).withPeerPlan(selected, "manual-only="+strconv.FormatBool(desiredManual), "captured active peer has the approved manual-only policy", desiredManual), nil
}

func parseTrust(arguments []string) (string, bool, error) {
	values := withoutYes(arguments)
	if len(values) == 0 || !strings.HasPrefix(values[0], "@") {
		return "", false, errors.New("keys trust needs @peer")
	}
	name := strings.TrimPrefix(values[0], "@")
	if !domain.SafeID(name) { // a HostID may hold more than a yard name
		return "", false, errors.New("invalid credential peer")
	}
	manual := false
	for _, value := range values[1:] {
		if value != "--manual-only" {
			return "", false, fmt.Errorf("trust: unexpected %q", value)
		}
		manual = true
	}
	return name, manual, nil
}

func (runtime *Runtime) prepareTrust(ctx context.Context, arguments []string) (Prepared, error) {
	requested, manual, err := parseTrust(arguments)
	if err != nil {
		return Prepared{}, domain.UsageError{Cause: err}
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	target, err := runtime.resolveTrustTarget(ctx, requested)
	if err != nil {
		return Prepared{}, err
	}
	name := target.Name
	identityBytes, err := runtime.callTarget(ctx, target, []string{"_keys-exchange", "identity"}, nil)
	if err != nil {
		return Prepared{}, fmt.Errorf("peer %q has no initialized credential ledger: %w", name, err)
	}
	identity, err := decodeIdentity(identityBytes)
	if err != nil {
		return Prepared{}, fmt.Errorf("peer %q returned invalid identity data", name)
	}
	local, err := runtime.Identity()
	if err != nil {
		return Prepared{}, err
	}
	if identity.ActorID == local.ActorID {
		return Prepared{}, errors.New("peer resolves to this same key identity")
	}
	fingerprint, err := credential.SigningFingerprint(identity.SigningPublic)
	if err != nil {
		return Prepared{}, err
	}
	expectedPeers, err := runtime.peers()
	if err != nil {
		return Prepared{}, err
	}
	route, err := runtime.trustRoute(target, identity, expectedPeers)
	if err != nil {
		return Prepared{}, err
	}
	expectedHeads, err := runtime.headSnapshot(ctx)
	if err != nil {
		return Prepared{}, err
	}
	pqBundle, err := fetchPQBundle(func(arguments []string, stdin io.Reader) ([]byte, error) {
		return runtime.callTarget(ctx, target, arguments, stdin)
	})
	if err != nil {
		return Prepared{}, fmt.Errorf("peer %q: %w", name, err)
	}
	if _, err := decodePQBundle(pqBundle); err != nil {
		return Prepared{}, fmt.Errorf("peer %q: %w", name, err)
	}
	if err := runtime.refuseNonPQPeer(ctx, identity, pqBundle); err != nil {
		return Prepared{}, err
	}
	peerPQ, err := runtime.offeredPQ(ctx, identity, pqBundle)
	if err != nil {
		return Prepared{}, err
	}
	retiredPayload, err := runtime.callTarget(ctx, target, []string{"_keys-exchange", "retired-actors"}, nil)
	if err != nil && !strings.Contains(err.Error(), retiredUnknownExchange) {
		return Prepared{}, fmt.Errorf("peer %q: read retired actors: %w", name, err)
	}
	retiredImports, retiredKept, err := runtime.retiredImports(name, retiredPayload)
	if err != nil {
		return Prepared{}, err
	}
	desired := []string{"enroll actor " + identity.ActorID, "reciprocal trust and shared-head rekey", "manual-only=" + strconv.FormatBool(manual)}
	if len(retiredImports) != 0 {
		actors := make([]string, 0, len(retiredImports))
		for _, entry := range retiredImports {
			actors = append(actors, entry.ActorID)
		}
		desired = append(desired, fmt.Sprintf("import the keys of retired actor(s) %s from @%s to verify their history", strings.Join(actors, ", "), name))
	}
	for _, actor := range retiredKept {
		desired = append(desired, fmt.Sprintf("warning: actor %s is retired on @%s but trusted here; keep its live trust", actor, name))
	}
	return runtime.mutation("keys.trust", true, append([]string{
		fmt.Sprintf("trust credential peer %q", name),
		fmt.Sprintf("actor=%s age=%s signing=%s pq=%s", identity.ActorID, credential.AgeFingerprint(identity.AgeRecipient), fingerprint,
			map[bool]string{true: "yes", false: "no"}[peerPQ]),
		"exchange public identities and re-encrypt current shared heads for the new recipient",
		map[bool]string{true: "keep synchronization manual", false: "enable unattended encrypted synchronization"}[manual],
	}, append(route, desired[3:]...)...), func(ctx context.Context) error {
		currentTarget, err := runtime.resolveTrustTarget(ctx, requested)
		if err != nil && target.Pinned {
			return fmt.Errorf("recheck credential peer %q: %w", name, err)
		}
		if err != nil || currentTarget != target {
			return fmt.Errorf("%w: credential peer %q destination changed while awaiting confirmation", domain.ErrPlanStale, name)
		}
		currentIdentityBytes, err := runtime.callTarget(ctx, target, []string{"_keys-exchange", "identity"}, nil)
		if err != nil {
			return fmt.Errorf("recheck credential peer %q identity: %w", name, err)
		}
		currentIdentity, err := decodeIdentity(currentIdentityBytes)
		if err != nil || currentIdentity != identity {
			return fmt.Errorf("%w: credential peer %q identity changed while awaiting confirmation", domain.ErrPlanStale, name)
		}
		// The ledger lock is never held across a call to the peer, which
		// takes its own lock to import this host's trust: two hosts trusting
		// each other at once would wait on each other forever.
		var peer domain.CredentialPeer
		if err := runtime.withLock(ctx, func() error {
			currentPeers, err := runtime.peers()
			if err != nil || !slices.Equal(currentPeers, expectedPeers) {
				return fmt.Errorf("%w: credential peer policy changed while awaiting confirmation", domain.ErrPlanStale)
			}
			currentHeads, err := runtime.headSnapshot(ctx)
			if err != nil || !slices.Equal(currentHeads, expectedHeads) {
				return fmt.Errorf("%w: credential heads changed while awaiting confirmation", domain.ErrPlanStale)
			}
			peer, err = runtime.storeTrustedPeer(target, identity, manual)
			if err != nil {
				return fmt.Errorf("peer trust metadata was rejected: %w", err)
			}
			if _, err := runtime.importPQBundle(ctx, pqBundle); err != nil {
				return err
			}
			if current, _, err := runtime.retiredImports(name, retiredPayload); err != nil {
				return err
			} else if err := runtime.writeRetiredImports(current); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
		if err := runtime.sendReciprocalTrust(ctx, target, local); err != nil {
			return fmt.Errorf("peer %q did not accept reciprocal trust; local enrollment is kept: %w", name, err)
		}
		if err := runtime.withLock(ctx, func() error {
			if current, err := runtime.peer(name); err != nil {
				return fmt.Errorf("%w: credential peer %q was removed while it accepted trust; run keys trust again to enroll it", domain.ErrPlanStale, name)
			} else if current != peer {
				return fmt.Errorf("%w: credential peer %q changed while it accepted trust; local enrollment is kept, rerun keys trust", domain.ErrPlanStale, name)
			}
			return runtime.rekeyShared(ctx, identity.ActorID, true)
		}); err != nil {
			return err
		}
		if err := runtime.syncPreparedPeer(ctx, peer); err != nil {
			var others []string
			for _, other := range expectedPeers {
				if other.ActorID != identity.ActorID {
					others = append(others, "trust @"+other.Name)
				}
			}
			if !strings.Contains(err.Error(), unverifiedHistory) || len(others) == 0 {
				return fmt.Errorf("%w; enrollment kept", err)
			}
			return fmt.Errorf("%w; enrollment kept; run %s on %s, then sync again", err, strings.Join(others, ", "), name)
		}
		fmt.Fprintf(runtime.config.Stderr, "  [ ok ] trusted credential peer %q\n", name)
		return nil
	}).withPlan("credential-peer/"+name, "actor "+identity.ActorID, strings.Join(desired, "; "), "captured peer identity enrolled and native reciprocal exchange and ledger verification succeed", []any{target, identity, expectedPeers, expectedHeads, manual, pqBundle, retiredImports}), nil
}

func (runtime *Runtime) prepareUntrust(ctx context.Context, arguments []string) (Prepared, error) {
	value, err := requiredValue(arguments, "keys untrust needs @peer")
	if err != nil || !strings.HasPrefix(value, "@") || !domain.SafeName(strings.TrimPrefix(value, "@")) {
		return Prepared{}, domain.UsageError{Cause: errors.New("keys untrust needs @peer")}
	}
	name := strings.TrimPrefix(value, "@")
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	peer, err := runtime.peer(name)
	if err != nil {
		return Prepared{}, err
	}
	expectedPeers, err := runtime.peers()
	if err != nil {
		return Prepared{}, err
	}
	expectedHeads, err := runtime.headSnapshot(ctx)
	if err != nil {
		return Prepared{}, err
	}
	effects, err := runtime.untrustConsequences(ctx, peer, expectedPeers)
	if err != nil {
		return Prepared{}, err
	}
	// The peer is told after its route record is gone, over the route it has now.
	target, targetErr := runtime.activeTarget(peer)
	return runtime.mutation("keys.untrust", true, append([]string{
		fmt.Sprintf("remove credential peer %q", name),
		"publish successor revisions without that recipient and remove signing trust",
		"keep its public keys and the ledger commit of its retirement; ignore its later revisions no trusted host built on",
		"plaintext or ciphertext already received cannot be erased; rotate upstream values separately",
	}, effects...), func(ctx context.Context) error {
		// The peer is removed before it is told, without the ledger lock: no
		// later write here encrypts to it, and a peer that imports the untrust
		// under its own lock never waits on this host.
		var others []domain.CredentialPeer
		if err := runtime.withLock(ctx, func() error {
			current, err := runtime.peers()
			if err != nil || !slices.Equal(current, expectedPeers) {
				return fmt.Errorf("%w: credential peer policy changed while awaiting confirmation", domain.ErrPlanStale)
			}
			currentHeads, err := runtime.headSnapshot(ctx)
			if err != nil || !slices.Equal(currentHeads, expectedHeads) {
				return fmt.Errorf("%w: credential heads changed while awaiting confirmation", domain.ErrPlanStale)
			}
			if err := runtime.rekeyShared(ctx, peer.ActorID, false); err != nil {
				return err
			}
			if err := runtime.preserveRetiredActor(ctx, peer); err != nil {
				return err
			}
			if err := runtime.removePeer(peer.Name); err != nil {
				return err
			}
			others, err = runtime.peers()
			return err
		}); err != nil {
			return err
		}
		identity, err := runtime.Identity()
		if err != nil {
			return err
		}
		err = targetErr
		if err == nil {
			_, err = runtime.callTarget(ctx, target, []string{"_keys-exchange", "untrust-import", identity.ActorID}, nil)
		}
		if err != nil &&
			strings.Contains(err.Error(), unverifiedHistory) {
			fmt.Fprintf(runtime.config.Stderr, "  [warn] peer %q refused history it cannot verify; reciprocal trust remains\n", name)
		} else if err != nil {
			fmt.Fprintf(runtime.config.Stderr, "  [warn] peer %q was unreachable; reciprocal trust remains\n", name)
		}
		fmt.Fprintf(runtime.config.Stderr, "  [ ok ] removed credential peer %q\n", name)
		for _, other := range others {
			fmt.Fprintf(runtime.config.Stderr, "  [next] on peer %q, untrust the peer whose actor is %s (here @%s)\n", other.Name, peer.ActorID, name)
		}
		return nil
	}).withPlan("credential-peer/"+name, "actor "+peer.ActorID, "remove recipient from shared successors and local signing trust", "peer metadata and signing trust absent; shared successors exclude recipient", []any{peer, expectedPeers, expectedHeads}), nil
}

type movePlan struct {
	credentialID, targetName, targetActor, targetContext, targetAssignment string
	// assignTo is the target yard's stable ID, which the assignment names
	// when the target reports one.
	assignTo                        string
	target                          *Target
	expectedPeer                    *domain.CredentialPeer
	expectedHead                    domain.CredentialMetadata
	current, zone, expectedRevision string
	expectedEpoch, nextEpoch        int64
	resume                          bool
	// previous is the assignment the current one replaced, which a resumed
	// move synchronizes and refreshes again, from the pending move record of
	// pendingEpoch; "" when this host has no such record.
	previous     string
	pendingEpoch int64
	// targetYard identifies the target for every same-yard comparison.
	targetYard yardRef
}

func (runtime *Runtime) prepareMove(ctx context.Context, arguments []string) (Prepared, error) {
	values := withoutYes(arguments)
	if len(values) != 2 || !validCredentialID(values[0]) || !strings.HasPrefix(values[1], "@") {
		return Prepared{}, domain.UsageError{Cause: errors.New("keys move needs a credential ID and @peer")}
	}
	if err := runtime.requireInitialized(); err != nil {
		return Prepared{}, err
	}
	plan, err := runtime.planMove(ctx, values[0], strings.TrimPrefix(values[1], "@"))
	if err != nil {
		return Prepared{}, err
	}
	consequences := []string{
		fmt.Sprintf("move exclusive credential %q to %s", plan.credentialID, plan.targetAssignment),
	}
	if plan.resume {
		if plan.previous != "" {
			consequences = append(consequences, "sync and refresh the previous assignment "+plan.previous+" before reporting success")
		} else {
			consequences = append(consequences, noPendingMoveHint)
		}
		consequences = append(consequences, "resume ciphertext sync and target materialization without publishing another epoch")
	} else {
		consequences = append(consequences,
			fmt.Sprintf("stop and verify the old assigned consumer for zone %q", plan.zone),
			fmt.Sprintf("publish authority assignment epoch %d", plan.nextEpoch),
			"sync and materialize on the target before reporting success")
	}
	desiredEpoch := plan.nextEpoch
	if plan.resume {
		desiredEpoch = plan.expectedEpoch
	}
	return runtime.mutation("keys.move", true, consequences, func(ctx context.Context) error { return runtime.executeMove(ctx, plan) }).withPlan("credential/"+plan.credentialID, "assignment "+plan.current, "assignment "+plan.targetAssignment+" epoch "+strconv.FormatInt(desiredEpoch, 10), "native old-consumer stop, target materialization and assignment checks succeed", []any{plan.expectedHead, plan.expectedPeer, plan.target, plan.targetAssignment, plan.expectedEpoch, plan.nextEpoch, plan.resume, plan.previous}), nil
}

func (runtime *Runtime) planMove(ctx context.Context, credentialID, targetName string) (movePlan, error) {
	if !domain.SafeName(targetName) {
		return movePlan{}, errors.New("invalid move target")
	}
	identity, err := runtime.Identity()
	if err != nil {
		return movePlan{}, err
	}
	scope, head, err := runtime.singleHead(ctx, credentialID)
	if err != nil {
		return movePlan{}, err
	}
	var refusals []error
	if scope != sharedLedger {
		refusals = append(refusals, errors.New("local-only credentials cannot move to a peer"))
	}
	if !head.Exclusive {
		refusals = append(refusals, fmt.Errorf("credential %q is not exclusive", credentialID))
	}
	if _, err := runtime.consumerStopHandler(head.Consumer, head.Zone); err != nil {
		refusals = append(refusals, err)
	}
	if head.AuthorityHost != identity.ActorID {
		refusals = append(refusals, errors.New("only the immutable authority host may move this credential"))
	}
	plan := movePlan{
		credentialID: credentialID, targetName: targetName, current: head.AssignedYard,
		zone: head.Zone, expectedRevision: head.RevisionID, expectedEpoch: head.AssignmentEpoch,
		expectedHead: head,
	}
	if err := runtime.resolveMoveTarget(ctx, &plan, identity); err != nil {
		return movePlan{}, domain.CollectRefusals(append(refusals, err)...)
	}
	refusals = append(refusals, runtime.moveTargetRefusals(&plan, head, identity)...)
	switch runtime.compareYard(plan.current, plan.targetYard) {
	case sameYard:
		plan.resume = true
	case unknownYard:
		refusals = append(refusals, runtime.unknownYardRefusal(credentialID, plan.current))
	}
	if plan.resume {
		// Resume keeps the signed assignment, whichever form names the yard.
		plan.targetAssignment = plan.current
		// Only the record the first run wrote names the holder it replaced.
		// A record for a later epoch belongs to a move that never published.
		pending, found, err := runtime.readPendingMove(credentialID)
		if err != nil {
			refusals = append(refusals, fmt.Errorf("%w; remove it to rerun keys move without reaching the previous holder", err))
		} else if found && pending.Epoch <= head.AssignmentEpoch {
			plan.previous, plan.pendingEpoch = pending.Previous, pending.Epoch
		}
		if actor, _, err := splitAssignment(plan.previous); err == nil && actor != identity.ActorID {
			peer, found, err := runtime.peerByActor(actor)
			if err != nil {
				return movePlan{}, domain.CollectRefusals(append(refusals, err)...)
			}
			if role, roleErr := peerRole(peer); !found || roleErr != nil || role != "active" {
				refusals = append(refusals, fmt.Errorf(
					"the previous assignment %s is on a host without a trusted active route, so the move cannot confirm that host applied it; trust that host again and rerun keys move, or, if it is gone, rotate the value at its source and move the credential to another yard (docs/keys.md); if that move no longer matters, remove %s and rerun",
					plan.previous, runtime.pendingMovePath(credentialID)))
			}
		}
	} else if len(refusals) == 0 {
		moved, err := credential.MoveAssignment(head, identity.ActorID, plan.targetAssignment, head.AssignmentEpoch)
		if err != nil {
			return movePlan{}, err
		}
		plan.nextEpoch = moved.AssignmentEpoch
	}
	if len(refusals) != 0 {
		return movePlan{}, domain.CollectRefusals(refusals...)
	}
	return plan, nil
}

// resolveMoveTarget resolves the move target into plan: its actor, yard
// name, stable ID when it reports one, and transport.
func (runtime *Runtime) resolveMoveTarget(ctx context.Context, plan *movePlan, identity Identity) error {
	targetName := plan.targetName
	idKnown := false
	if peer, err := runtime.peer(targetName); err == nil {
		assignment, err := peerAssignment(peer)
		if err != nil {
			return err
		}
		plan.targetActor, plan.targetAssignment = peer.ActorID, assignment
		plan.targetContext = strings.SplitN(assignment, "/", 2)[1]
		target, err := runtime.peerTarget(peer)
		if err != nil {
			return err
		}
		plan.target, plan.expectedPeer = &target, &peer
		if plan.assignTo = runtime.targetYardID(ctx, target); plan.assignTo != "" {
			plan.targetAssignment = peer.ActorID + "/" + plan.assignTo
		}
	} else if targetName == runtime.config.Context {
		plan.targetActor, plan.targetContext = identity.ActorID, runtime.config.Context
		// This yard knows its own stable ID, or that it has none, unless it
		// could not read it.
		plan.assignTo, idKnown = runtime.config.ContextID, runtime.config.ContextIDError == nil
		plan.targetAssignment = runtime.ownKey()
		target := Target{Name: targetName, Transport: "local"}
		plan.target = &target
	} else {
		target, err := runtime.resolveTarget(ctx, targetName)
		if err != nil {
			return err
		}
		plan.target = &target
		if target.Transport == "local" {
			plan.targetActor, plan.targetContext = identity.ActorID, targetName
			plan.assignTo = runtime.targetYardID(ctx, target)
		} else {
			identityBytes, err := runtime.callTarget(ctx, target, []string{"_keys-exchange", "identity"}, nil)
			if err != nil {
				return fmt.Errorf("target %q has no initialized credential ledger", targetName)
			}
			targetIdentity, err := decodeIdentity(identityBytes)
			if err != nil {
				return err
			}
			plan.targetActor = targetIdentity.ActorID
			plan.targetContext = firstNonEmpty(target.OwnerYardName, "default")
			plan.assignTo = runtime.targetYardID(ctx, target)
		}
		plan.targetAssignment = plan.targetActor + "/" + firstNonEmpty(plan.assignTo, plan.targetContext)
	}
	plan.targetYard = yardRef{actor: plan.targetActor, name: plan.targetContext, id: plan.assignTo,
		idKnown: idKnown || plan.assignTo != ""}
	return nil
}

// moveTargetRefusals checks that the resolved target can receive the move.
func (runtime *Runtime) moveTargetRefusals(plan *movePlan, head domain.CredentialMetadata, identity Identity) []error {
	if plan.targetActor == identity.ActorID {
		return nil
	}
	var refusals []error
	peer, found, err := runtime.peerByActor(plan.targetActor)
	if err != nil || !found {
		refusals = append(refusals, firstError(err, fmt.Errorf("target host %q is not trusted", plan.targetName)))
	} else {
		if role, err := peerRole(peer); err != nil || role != "active" {
			refusals = append(refusals, errors.New("target host has no active return route"))
		}
		plan.expectedPeer = &peer
	}
	if !contains(head.RecipientActors, plan.targetActor) {
		refusals = append(refusals, errors.New("target host is not an encrypted recipient"))
	}
	return refusals
}

// yardRef identifies a yard by its host actor, its name and its stable ID.
// idKnown is false when the yard did not report whether it has an ID.
type yardRef struct {
	actor, name, id string
	idKnown         bool
}

type yardMatch int

const (
	otherYard yardMatch = iota
	sameYard
	// unknownYard is an assignment that names the yard's host by a stable ID
	// while the yard's own ID is unknown, or that names this host by a stable
	// ID while this yard could not read its own: it may be that yard, or this
	// one.
	unknownYard
)

// compareYard decides whether assignment names yard. An assignment may name
// a yard by its name or by its stable ID, so every same-yard decision of a
// move goes through here.
func (runtime *Runtime) compareYard(assignment string, yard yardRef) yardMatch {
	actor, contextName, err := splitAssignment(assignment)
	if err != nil {
		return otherYard
	}
	if actor == yard.actor && (contextName == yard.name || yard.id != "" && contextName == yard.id) {
		return sameYard
	}
	if runtime.ownIDUnknown(assignment) {
		return unknownYard
	}
	if actor != yard.actor {
		return otherYard
	}
	if runtime.ownAssignment(assignment) {
		// This yard, which is not the compared one.
		return otherYard
	}
	if !yard.idKnown && domain.YardIDShape(contextName) {
		return unknownYard
	}
	return otherYard
}

// ownIDUnknown reports an assignment that names this host by a stable yard ID
// while this yard could not read its own, so it may name this yard.
func (runtime *Runtime) ownIDUnknown(assignment string) bool {
	actor, contextName, err := splitAssignment(assignment)
	return err == nil && runtime.config.ContextIDError != nil && actor == runtime.actorID() && domain.YardIDShape(contextName)
}

// unknownYardRefusal refuses a move that cannot tell which yard assignment
// names.
func (runtime *Runtime) unknownYardRefusal(credentialID, assignment string) error {
	if runtime.ownIDUnknown(assignment) {
		return fmt.Errorf("credential %q names %s, which may be this yard by its stable ID, but this yard's stable ID could not be read: %w; repair it with yard migrate and rerun keys move",
			credentialID, assignment, runtime.config.ContextIDError)
	}
	return fmt.Errorf("credential %q names %s, which may be the target yard by its stable ID, but the target did not report its ID; rerun keys move when the target answers",
		credentialID, assignment)
}

func (runtime *Runtime) executeMove(ctx context.Context, plan movePlan) error {
	if plan.resume {
		if err := runtime.withLock(ctx, func() error {
			scope, head, err := runtime.singleHead(ctx, plan.credentialID)
			if err != nil || scope != sharedLedger || !sameCredentialMetadata(head, plan.expectedHead) ||
				head.RevisionID != plan.expectedRevision ||
				head.AssignmentEpoch != plan.expectedEpoch || head.AssignedYard != plan.current {
				return fmt.Errorf("%w: exclusive assignment changed while awaiting confirmation", domain.ErrPlanStale)
			}
			if plan.expectedPeer != nil {
				currentPeer, err := runtime.peer(plan.expectedPeer.Name)
				if err != nil || currentPeer != *plan.expectedPeer {
					return fmt.Errorf("%w: move target peer changed while awaiting confirmation", domain.ErrPlanStale)
				}
			}
			if err := runtime.materializeCredential(ctx, sharedLedger, plan.credentialID, true); err != nil {
				return publishedHandoffError("this host could not update its consumer", err)
			}
			return nil
		}); err != nil {
			return err
		}
		if err := runtime.finishMove(ctx, plan, plan.previous); err != nil {
			return err
		}
		if plan.previous == "" {
			fmt.Fprintf(runtime.config.Stderr, "  [warn] %s\n", noPendingMoveHint)
		} else {
			runtime.finishPendingMove(ctx, plan.credentialID, plan.pendingEpoch)
		}
		fmt.Fprintf(runtime.config.Stderr, "  [ ok ] exclusive credential %q is assigned and synchronized\n", plan.credentialID)
		return nil
	}
	// The ledger lock is never held across the call to the old yard: a hung
	// yard would block every write on this host. The head is checked before
	// the stop and again after it.
	var head domain.CredentialMetadata
	if err := runtime.withLock(ctx, func() error {
		var err error
		head, err = runtime.unchangedMoveHead(ctx, plan, "while awaiting confirmation")
		return err
	}); err != nil {
		return err
	}
	if err := runtime.stopAssignedConsumer(ctx, plan.current, head.Consumer, plan.zone); err != nil {
		return errors.New("old assigned yard is unreachable or could not confirm stop; handoff aborted")
	}
	if err := runtime.withLock(ctx, func() error {
		head, err := runtime.unchangedMoveHead(ctx, plan,
			"while the old consumer stopped; it stays stopped and nothing was published, rerun keys move")
		if err != nil {
			return err
		}
		payload, err := runtime.decrypt(ctx, sharedLedger, head)
		if err != nil {
			return errors.New("current credential payload cannot be decrypted")
		}
		defer clear(payload)
		spec := specFromMetadata(head)
		spec.State, spec.Parents = "active", []string{head.RevisionID}
		spec.AssignedYard, spec.AssignmentEpoch = plan.targetAssignment, plan.nextEpoch
		// A rerun learns the holder to revoke only from this record.
		if plan.current != "" {
			if err := runtime.writePendingMove(pendingMove{
				CredentialID: plan.credentialID, Epoch: plan.nextEpoch, Previous: plan.current,
			}); err != nil {
				return fmt.Errorf("record the pending move before publishing: %w", err)
			}
		}
		if _, err := runtime.publish(ctx, sharedLedger, spec, payload); err != nil {
			if runtime.committedAssignment(ctx, plan) {
				return publishedHandoffError("publishing did not finish", err)
			}
			return err
		}
		if err := runtime.materializeCredential(ctx, sharedLedger, plan.credentialID, true); err != nil {
			return publishedHandoffError("this host could not update its consumer", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := runtime.finishMove(ctx, plan, plan.current); err != nil {
		return err
	}
	runtime.finishPendingMove(ctx, plan.credentialID, plan.nextEpoch)
	fmt.Fprintf(runtime.config.Stderr, "  [ ok ] moved exclusive credential %q to %s (epoch %d)\n",
		plan.credentialID, plan.targetAssignment, plan.nextEpoch)
	return nil
}

// unchangedMoveHead returns the head of a new move's credential while it and
// the target peer are as planned, and refuses a change; when says at which
// step it changed.
func (runtime *Runtime) unchangedMoveHead(ctx context.Context, plan movePlan, when string) (domain.CredentialMetadata, error) {
	scope, _, heads, err := runtime.credentialHeads(ctx, plan.credentialID)
	if err != nil {
		return domain.CredentialMetadata{}, fmt.Errorf("read the move's credential %s: %w", when, err)
	}
	if len(heads) != 1 {
		return domain.CredentialMetadata{}, fmt.Errorf("%w: credential %q has %d heads %s", domain.ErrPlanStale, plan.credentialID, len(heads), when)
	}
	head := heads[0]
	if scope != sharedLedger || head.RevisionID != plan.expectedRevision ||
		head.AssignmentEpoch != plan.expectedEpoch || head.AssignedYard != plan.current {
		return domain.CredentialMetadata{}, fmt.Errorf("%w: exclusive assignment changed %s", domain.ErrPlanStale, when)
	}
	if plan.expectedPeer != nil {
		if current, err := runtime.peer(plan.expectedPeer.Name); err != nil || current != *plan.expectedPeer {
			return domain.CredentialMetadata{}, fmt.Errorf("%w: move target peer changed %s", domain.ErrPlanStale, when)
		}
	}
	return head, nil
}

// finishMove delivers a published assignment: the host of the previous
// assignment and the target host accept the committed ledger and both yards
// refresh. It holds the ledger lock only while a sync changes this host's
// ledger, never across a call to another host, and is idempotent, so a rerun
// of an interrupted move repeats it whole.
func (runtime *Runtime) finishMove(ctx context.Context, plan movePlan, previous string) error {
	previousActor := ""
	if previous != "" {
		if err := runtime.syncAssignmentHost(ctx, previous); err != nil {
			return errors.New("handoff was published, but the old assigned host did not synchronize; rerun keys move to finish")
		}
		previousActor, _, _ = splitAssignment(previous)
	}
	if plan.expectedPeer != nil && previousActor != plan.targetActor {
		if err := runtime.syncPreparedPeer(ctx, *plan.expectedPeer); err != nil {
			return errors.New("handoff was published, but the target host did not synchronize; rerun keys move to finish")
		}
	}
	if previous != "" && !runtime.ownAssignment(previous) {
		if err := runtime.refreshAssignment(ctx, previous); err != nil {
			return errors.New("handoff was published, but the old assigned yard did not refresh; rerun keys move to finish")
		}
	}
	if !runtime.ownAssignment(plan.targetAssignment) {
		if _, err := runtime.callTarget(ctx, *plan.target, []string{"_keys-exchange", "refresh", runtime.actorID()}, nil); err != nil {
			return errors.New("handoff was published, but the target yard did not materialize; rerun keys move to finish")
		}
	}
	return nil
}

// noPendingMoveHint explains a rerun that cannot reach the holder an
// interrupted move replaced.
const noPendingMoveHint = "this host has no record of the yard this assignment replaced (a move started by an older release, or one already finished), so only the target is synchronized; if an earlier move was interrupted, run yard keys sync --now so the previous host applies the assignment"

// committedAssignment reports whether a publish that failed late, after its
// commit, left the move's assignment in the ledger, which peers receive.
func (runtime *Runtime) committedAssignment(ctx context.Context, plan movePlan) bool {
	_, head, err := runtime.singleHead(ctx, plan.credentialID)
	return err == nil && head.RevisionID != plan.expectedRevision && head.AssignmentEpoch == plan.nextEpoch
}

// publishedHandoffError reports a failure after the new assignment was
// published, which a rerun of keys move finishes.
func publishedHandoffError(step string, cause error) error {
	return fmt.Errorf("handoff was published, but %s: %w; rerun keys move to finish", step, cause)
}

func (runtime *Runtime) prepareExchange(arguments []string) (Prepared, error) {
	if len(arguments) == 0 {
		return Prepared{}, errors.New("_keys-exchange needs an action")
	}
	action, arguments := arguments[0], arguments[1:]
	switch action {
	case "identity":
		if len(arguments) != 0 {
			return Prepared{}, errors.New("identity takes no arguments")
		}
		if err := runtime.requireInitialized(); err != nil {
			return Prepared{}, err
		}
		return runtime.readOperation("keys.exchange.identity", func(context.Context) error {
			identity, err := runtime.Identity()
			if err != nil {
				return err
			}
			return json.NewEncoder(runtime.config.Stdout).Encode(identity)
		}), nil
	case "yard-id":
		if len(arguments) != 0 {
			return Prepared{}, errors.New("yard-id takes no arguments")
		}
		return runtime.readOperation("keys.exchange.yard-id", func(context.Context) error {
			_, err := fmt.Fprintln(runtime.config.Stdout, runtime.config.ContextID)
			return err
		}), nil
	case "bare-path":
		if len(arguments) != 0 {
			return Prepared{}, errors.New("bare-path takes no arguments")
		}
		if err := runtime.requireInitialized(); err != nil {
			return Prepared{}, err
		}
		return runtime.readOperation("keys.exchange.bare-path", func(context.Context) error {
			fmt.Fprintln(runtime.config.Stdout, runtime.sharedBare)
			return nil
		}), nil
	case "retired-actors":
		if len(arguments) != 0 {
			return Prepared{}, errors.New("retired-actors takes no arguments")
		}
		if err := runtime.requireInitialized(); err != nil {
			return Prepared{}, err
		}
		return runtime.readOperation("keys.exchange.retired-actors", func(context.Context) error {
			payload, err := runtime.retiredExport()
			if err != nil {
				return err
			}
			_, err = runtime.config.Stdout.Write(append(payload, '\n'))
			return err
		}), nil
	case "pq-statements":
		if len(arguments) != 0 {
			return Prepared{}, errors.New("pq-statements takes no arguments")
		}
		if err := runtime.requireInitialized(); err != nil {
			return Prepared{}, err
		}
		return runtime.readOperation("keys.exchange.pq-statements", func(context.Context) error {
			payload, err := runtime.pqBundlePayload()
			if err != nil {
				return err
			}
			_, err = runtime.config.Stdout.Write(append(payload, '\n'))
			return err
		}), nil
	case "pq-statements-import":
		if len(arguments) != 0 {
			return Prepared{}, errors.New("pq-statements-import takes no arguments")
		}
		if err := runtime.requireInitialized(); err != nil {
			return Prepared{}, err
		}
		return runtime.mutation("keys.exchange.pq-statements-import", true, []string{"store verified post-quantum recipient statements of enrolled actors"}, func(ctx context.Context) error {
			payload, err := io.ReadAll(io.LimitReader(runtime.config.Stdin, pqBundleLimit+1))
			if err != nil {
				return err
			}
			return runtime.withPeerLock(ctx, func() error {
				summary, err := runtime.importPQBundle(ctx, payload)
				if err != nil {
					return err
				}
				fmt.Fprintf(runtime.config.Stderr, "  [ ok ] post-quantum statements: imported=%d unchanged=%d skipped=%d unknown=%d conflicts=%d\n",
					summary.Imported, summary.Unchanged, summary.Skipped, summary.Unknown, summary.Conflicts)
				return nil
			})
		}), nil
	case "trust-import", "trust-import-pq":
		if len(arguments) != 1 || !domain.SafeName(arguments[0]) {
			return Prepared{}, fmt.Errorf("%s needs a peer name", action)
		}
		name := arguments[0]
		if err := runtime.requireInitialized(); err != nil {
			return Prepared{}, err
		}
		return runtime.mutation(domain.ActionID("keys.exchange."+action), true, []string{"accept reciprocal credential trust"}, func(ctx context.Context) error {
			payload, err := io.ReadAll(io.LimitReader(runtime.config.Stdin, maximumOutput+1))
			if err != nil || len(payload) > maximumOutput {
				return errors.New("missing or oversized peer identity")
			}
			identity, bundle, err := decodeTrustImport(action, payload)
			if err != nil {
				return err
			}
			return runtime.withLock(ctx, func() error {
				if err := runtime.refuseNonPQPeer(ctx, identity, bundle); err != nil {
					return err
				}
				if _, err := runtime.storePeer(name, identity, "inbound", "", "", true); err != nil {
					return err
				}
				if _, err := runtime.importPQBundle(ctx, bundle); err != nil {
					return err
				}
				if err := runtime.rekeyShared(ctx, identity.ActorID, true); err != nil {
					return err
				}
				fmt.Fprintf(runtime.config.Stderr, "  [ ok ] accepted reciprocal key trust for %q\n", name)
				return nil
			})
		}), nil
	case "untrust-import":
		if len(arguments) != 1 || !domain.SafeID(arguments[0]) {
			return Prepared{}, errors.New("untrust-import needs an actor ID")
		}
		actor := arguments[0]
		if err := runtime.requireInitialized(); err != nil {
			return Prepared{}, err
		}
		expectedPeer, found, err := runtime.peerByActor(actor)
		if err != nil {
			return Prepared{}, err
		}
		return runtime.mutation("keys.exchange.untrust-import", found, []string{"remove reciprocal credential trust"}, func(ctx context.Context) error {
			if !found {
				return nil
			}
			return runtime.withLock(ctx, func() error {
				peer, found, err := runtime.peerByActor(actor)
				if err != nil {
					return fmt.Errorf("credential peer changed while awaiting confirmation: %w", err)
				}
				if !found || peer != expectedPeer {
					return fmt.Errorf("%w: credential peer changed while awaiting confirmation", domain.ErrPlanStale)
				}
				if err := runtime.refreshShared(ctx); err != nil {
					return err
				}
				if err := runtime.preserveRetiredActor(ctx, peer); err != nil {
					return err
				}
				return runtime.removePeer(peer.Name)
			})
		}), nil
	case "stop-consumer":
		if len(arguments) != 2 {
			return Prepared{}, errors.New("stop-consumer needs a consumer ID and zone")
		}
		consumer, zone := arguments[0], arguments[1]
		if _, err := runtime.consumerStopHandler(consumer, zone); err != nil {
			return Prepared{}, err
		}
		return runtime.mutation("keys.exchange.stop-consumer", true, []string{"stop and verify the assigned credential consumer"}, func(ctx context.Context) error {
			return runtime.runConsumerStopHandler(ctx, consumer, zone)
		}), nil
	case "refresh":
		if len(arguments) > 1 || len(arguments) == 1 && !domain.SafeID(arguments[0]) {
			return Prepared{}, errors.New("refresh accepts one actor ID")
		}
		if err := runtime.requireInitialized(); err != nil {
			return Prepared{}, err
		}
		sourceActor := ""
		if len(arguments) == 1 {
			sourceActor = arguments[0]
		}
		return runtime.mutation("keys.exchange.refresh", true, []string{"refresh encrypted credential heads and materialization"}, func(ctx context.Context) error {
			return runtime.withPeerLock(ctx, func() error {
				// A passive host never runs a sync of its own: its PQ identity
				// comes with the refresh a peer's sync calls. It stays quiet,
				// because the caller reports this stderr as the refresh failure;
				// status and readiness here keep reporting a pending identity.
				stderr := runtime.config.Stderr
				runtime.config.Stderr = io.Discard
				_ = runtime.ensurePQIdentityHeld(ctx)
				runtime.config.Stderr = stderr
				if err := runtime.refreshShared(ctx); err != nil {
					return err
				}
				if _, err := runtime.publishShared(ctx, true); err != nil {
					return err
				}
				if sourceActor != "" {
					if peer, found, err := runtime.peerByActor(sourceActor); err != nil {
						return err
					} else if found {
						// An inbound refresh does not observe the caller's checkout.
						state, err := runtime.readState(peer.Name)
						if err != nil {
							return err
						}
						if err := runtime.writeState(peer.Name, true, "", state.LastHead); err != nil {
							return err
						}
					}
				}
				_ = runtime.materializeAll(ctx, "", true)
				return nil
			})
		}), nil
	default:
		return Prepared{}, fmt.Errorf("unknown keys exchange action %q", action)
	}
}

func (runtime *Runtime) prepareAutoWorker(arguments []string) (Prepared, error) {
	values := withoutYes(arguments)
	if len(values) != 1 || values[0] != "--if-due" {
		return Prepared{}, errors.New("_keys-auto-sync expects --if-due")
	}
	changed, err := runtime.automaticSyncChanged()
	if err != nil {
		return Prepared{}, err
	}
	return runtime.mutation("keys.auto-worker", changed, []string{"synchronize due automatic credential peers"}, func(ctx context.Context) error {
		if !changed {
			return nil
		}
		if err := runtime.withLock(ctx, func() error {
			if runtime.Initialized() {
				runtime.ensurePQIdentityBestEffort(ctx)
			}
			return nil
		}); err != nil {
			return err
		}
		return runtime.syncAll(ctx, true)
	}), nil
}

func (runtime *Runtime) automaticSyncChanged() (bool, error) {
	if !runtime.Initialized() {
		return false, nil
	}
	peers, err := runtime.peers()
	if err != nil {
		return false, err
	}
	now := time.Now().Unix()
	interval := time.Duration(positiveInt(runtime.env["SUBYARD_KEYS_IF_DUE_SECONDS"], 3600)) * time.Second
	for _, peer := range peers {
		role, err := peerRole(peer)
		if err != nil {
			return false, err
		}
		if role != "active" || peer.ManualOnly {
			continue
		}
		state, err := runtime.readState(peer.Name)
		if err != nil {
			return false, err
		}
		due, err := credential.SyncDue(state, now, interval)
		if err != nil {
			return false, err
		}
		if due {
			return true, nil
		}
	}
	return false, nil
}

// requireCounted refuses a revision that records leaves out: one a retired
// actor wrote that no other actor built on.
func (runtime *Runtime) requireCounted(ctx context.Context, scope ledgerScope, revision domain.CredentialMetadata) error {
	revisions, err := runtime.records(ctx, scope)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(revisions, func(counted domain.CredentialMetadata) bool { return counted.RevisionID == revision.RevisionID }) {
		return fmt.Errorf("revision %s of retired actor %s is ignored here; choose a revision a trusted host wrote or built on", revision.RevisionID, revision.ActorID)
	}
	return nil
}

// rekeyHead returns the head of a credential and its new recipients when
// rekeyShared re-encrypts it. unresolved reports several heads that name the
// actor: those stay as they are until the conflict is resolved.
func rekeyHead(revisions []domain.CredentialMetadata, credentialID, actor string, trust bool) (head domain.CredentialMetadata, recipients []string, unresolved bool) {
	heads := credential.Heads(revisions, credentialID)
	if len(heads) != 1 {
		return head, nil, slices.ContainsFunc(heads, func(head domain.CredentialMetadata) bool {
			return slices.Contains(head.RecipientActors, actor)
		})
	}
	head = heads[0]
	recipients, err := credential.RekeyRecipients(head.RecipientActors, actor, trust)
	if err != nil || slices.Equal(recipients, compactSorted(append([]string(nil), head.RecipientActors...))) {
		return head, nil, false
	}
	return head, recipients, false
}

// untrustConsequences names what an untrust of peer re-encrypts and where it
// still has to run afterwards.
func (runtime *Runtime) untrustConsequences(ctx context.Context, peer domain.CredentialPeer, peers []domain.CredentialPeer) ([]string, error) {
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		return nil, err
	}
	rekeyed, unresolved := 0, 0
	for _, credentialID := range credentialIDs(revisions) {
		_, recipients, conflict := rekeyHead(revisions, credentialID, peer.ActorID, false)
		if recipients != nil {
			rekeyed++
		} else if conflict {
			unresolved++
		}
	}
	consequences := []string{fmt.Sprintf("re-encrypt %d shared credential(s) without that recipient", rekeyed)}
	if unresolved != 0 {
		consequences = append(consequences, fmt.Sprintf("%d credential(s) with unresolved heads keep that recipient until keys resolve", unresolved))
	}
	for _, other := range peers {
		if other.ActorID != peer.ActorID {
			consequences = append(consequences, fmt.Sprintf("still trusted on peer %q if enrolled there: run keys untrust there for actor %s", other.Name, peer.ActorID))
		}
	}
	return consequences, nil
}

func (runtime *Runtime) rekeyShared(ctx context.Context, actor string, trust bool) error {
	if err := runtime.refreshShared(ctx); err != nil {
		return err
	}
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		return err
	}
	var unreadable []string
	for _, credentialID := range credentialIDs(revisions) {
		head, recipients, _ := rekeyHead(revisions, credentialID, actor, trust)
		if recipients == nil {
			continue
		}
		var payload []byte
		if head.State == "active" {
			payload, err = runtime.decrypt(ctx, sharedLedger, head)
			if err != nil {
				unreadable = append(unreadable, credentialID)
				continue
			}
		}
		spec := specFromMetadata(head)
		spec.Parents, spec.RecipientActors = []string{head.RevisionID}, recipients
		_, publishErr := runtime.publish(ctx, sharedLedger, spec, payload)
		clear(payload)
		if publishErr != nil {
			return publishErr
		}
		revisions, err = runtime.records(ctx, sharedLedger)
		if err != nil {
			return err
		}
	}
	if len(unreadable) != 0 {
		change := "still lists " + actor + " as a recipient"
		if trust {
			change = "is not re-encrypted for " + actor
		}
		fmt.Fprintf(runtime.config.Stderr, "  [warn] this host cannot decrypt %d credential(s), so each %s: %s; restore this host's age keys and repeat, or rotate them on a host that can decrypt them\n",
			len(unreadable), change, strings.Join(unreadable, " "))
	}
	return nil
}

func (runtime *Runtime) list(ctx context.Context) error {
	if err := runtime.requireInitialized(); err != nil {
		return err
	}
	all, err := runtime.allRecords(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(runtime.config.Stdout, "ID\tPOLICY\tHEADS\tSTATE\tKIND\tZONE\tCONSUMER\tLABEL")
	for _, scope := range []ledgerScope{sharedLedger, localLedger} {
		policy := "syncable"
		if scope == localLedger {
			policy = "local-only"
		}
		for _, credentialID := range credentialIDs(all[scope]) {
			heads := credential.Heads(all[scope], credentialID)
			if len(heads) == 0 {
				continue
			}
			state := "conflict"
			if len(heads) == 1 {
				state = heads[0].State
			}
			fmt.Fprintf(runtime.config.Stdout, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\n",
				credentialID, policy, len(heads), state, heads[0].Kind, heads[0].Zone,
				heads[0].Consumer, heads[0].Label)
		}
	}
	return nil
}

func (runtime *Runtime) status(ctx context.Context) error {
	missing, err := runtime.InspectInitialization()
	if err != nil {
		return err
	}
	if len(missing) != 0 {
		fmt.Fprintln(runtime.config.Stdout, "credential ledger is not initialized (run: yard init)")
		return nil
	}
	if err := runtime.assertBoundary(); err != nil {
		return err
	}
	shared, sharedErr := runtime.records(ctx, sharedLedger)
	local, localErr := runtime.records(ctx, localLedger)
	conflicts := 0
	for _, revisions := range [][]domain.CredentialMetadata{shared, local} {
		for _, credentialID := range credentialIDs(revisions) {
			if len(credential.Heads(revisions, credentialID)) > 1 {
				conflicts++
			}
		}
	}
	identity, identityErr := runtime.Identity()
	pq := runtime.inspectPQStatus(ctx)
	if identityErr == nil && sharedErr == nil && localErr == nil && pq.peersErr == nil {
		fmt.Fprintf(runtime.config.Stdout, "keys     host=%s yard=%s root=%s peers=%d conflicts=%d pq=%s\n",
			identity.ActorID, runtime.config.Context, runtime.config.Root, len(pq.peers), conflicts, pq.own)
	}
	now := time.Now().Unix()
	failures := []error{identityErr}
	if sharedErr != nil {
		failures = append(failures, fmt.Errorf("read shared credential ledger: %w", sharedErr))
	}
	if localErr != nil {
		failures = append(failures, fmt.Errorf("read local credential ledger: %w", localErr))
	}
	for _, peer := range pq.peers {
		role, err := peerRole(peer)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		policy := "automatic"
		if role == "passive" {
			policy = "respond-only"
		} else if peer.ManualOnly {
			policy = "manual"
		}
		peerState := pq.peerStates[peer.Name]
		if role == "passive" {
			fmt.Fprintf(runtime.config.Stdout,
				"  peer %-16s role=%-7s policy=%-12s last-success=n/a last-attempt=n/a next-retry=n/a pq=%s\n",
				peer.Name, role, policy, peerState)
			continue
		}
		state, err := runtime.readState(peer.Name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		lastSuccess := "never"
		if state.LastSuccess > 0 {
			lastSuccess = ageHuman(now-state.LastSuccess) + " ago"
		}
		lastAttempt := "never"
		if state.LastAttempt > 0 {
			lastAttempt = ageHuman(now - state.LastAttempt)
		}
		next := "due"
		if state.NextRetry > now {
			next = "in " + ageHuman(state.NextRetry-now)
		}
		errorText := ""
		if state.Error != "" {
			errorText = " error=" + state.Error
		}
		fmt.Fprintf(runtime.config.Stdout,
			"  peer %-16s role=%-7s policy=%-12s last-success=%s last-attempt=%s next-retry=%s pq=%s%s\n",
			peer.Name, role, policy, lastSuccess, lastAttempt, next, peerState, errorText)
		if policy == "automatic" && (state.LastSuccess == 0 || now-state.LastSuccess > 86400) {
			fmt.Fprintf(runtime.config.Stderr, "  [warn] credential sync with %q is stale (>24h or never successful)\n", peer.Name)
		}
	}
	if conflicts != 0 {
		fmt.Fprintf(runtime.config.Stderr, "  [warn] %d credential(s) need explicit resolve before materialization\n", conflicts)
	}
	hintErr := pq.err
	if sharedErr == nil {
		var hint string
		hint, hintErr = runtime.pqRotationHint(ctx, pq, shared)
		if hint != "" {
			fmt.Fprintln(runtime.config.Stdout, "  "+hint)
		}
	}
	for _, actor := range pq.conflicts {
		fmt.Fprintf(runtime.config.Stdout, "  pq-conflict actor=%s evidence=%s (once the losing hosts removed pq/%s/, remove this evidence directory on hosts that keep the stored statement)\n",
			actor, filepath.Join(runtime.quarantine, "pq", actor), actor)
	}
	for _, problem := range pq.problems {
		fmt.Fprintf(runtime.config.Stdout, "  pq-identity blocked: %s\n", problem)
	}
	return domain.CollectRefusals(append(failures, hintErr)...)
}

// classicActiveHeads counts shared credentials with an active classic head.
func (runtime *Runtime) classicActiveHeads(revisions []domain.CredentialMetadata) (int, error) {
	count := 0
	for _, credentialID := range credentialIDs(revisions) {
		for _, head := range credential.Heads(revisions, credentialID) {
			if head.State != "active" {
				continue
			}
			recipients, err := recordRecipients(runtime.recordPath(sharedLedger, credentialID, head.RevisionID))
			if err != nil {
				return 0, err
			}
			if !credential.IsPQRecordSet(recipients) {
				count++
				break
			}
		}
	}
	return count, nil
}

func (runtime *Runtime) history(ctx context.Context, wanted string) error {
	if wanted != "" && !validCredentialID(wanted) {
		return domain.UsageError{Cause: errors.New("history needs a valid credential ID")}
	}
	if err := runtime.requireInitialized(); err != nil {
		return err
	}
	all, err := runtime.allRecords(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(runtime.config.Stdout, "CREDENTIAL\tREVISION\tACTOR\tCOUNTER\tSTATE\tPARENTS\tRECIPIENTS\tTIMESTAMP")
	for _, scope := range []ledgerScope{sharedLedger, localLedger} {
		for _, metadata := range all[scope] {
			if wanted != "" && metadata.CredentialID != wanted {
				continue
			}
			fmt.Fprintf(runtime.config.Stdout, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n",
				metadata.CredentialID, metadata.RevisionID, metadata.ActorID, metadata.ActorCounter,
				metadata.State, strings.Join(metadata.Parents, ","), strings.Join(metadata.RecipientActors, ","),
				metadata.Timestamp.UTC().Format(time.RFC3339))
		}
	}
	return nil
}

func (runtime *Runtime) singleHead(ctx context.Context, credentialID string) (ledgerScope, domain.CredentialMetadata, error) {
	scope, revisions, heads, err := runtime.credentialHeads(ctx, credentialID)
	if err != nil {
		return "", domain.CredentialMetadata{}, err
	}
	_ = revisions
	if len(heads) != 1 {
		return "", domain.CredentialMetadata{}, fmt.Errorf("credential %q has %d heads", credentialID, len(heads))
	}
	return scope, heads[0], nil
}

func (runtime *Runtime) credentialHeads(
	ctx context.Context,
	credentialID string,
) (ledgerScope, []domain.CredentialMetadata, []domain.CredentialMetadata, error) {
	scope, err := runtime.findScope(credentialID)
	if err != nil {
		return "", nil, nil, err
	}
	revisions, err := runtime.records(ctx, scope)
	if err != nil {
		return "", nil, nil, err
	}
	return scope, revisions, credential.Heads(revisions, credentialID), nil
}

func (runtime *Runtime) consumerConflict(ctx context.Context, consumerName, zone string) (string, error) {
	if consumerName == "none" {
		return "", nil
	}
	all, err := runtime.allRecords(ctx)
	if err != nil {
		return "", err
	}
	for _, scope := range []ledgerScope{sharedLedger, localLedger} {
		for _, credentialID := range credentialIDs(all[scope]) {
			heads := credential.Heads(all[scope], credentialID)
			if len(heads) == 1 && heads[0].State == "active" &&
				heads[0].Consumer == consumerName && heads[0].Zone == zone {
				return credentialID, nil
			}
		}
	}
	return "", nil
}

// consumerTaken reports whether any head of any credential uses the consumer
// and zone, also one with a conflict to resolve.
func (runtime *Runtime) consumerTaken(ctx context.Context, consumerName, zone string) (bool, error) {
	all, err := runtime.allRecords(ctx)
	if err != nil {
		return false, err
	}
	for _, revisions := range all {
		for _, credentialID := range credentialIDs(revisions) {
			if slices.ContainsFunc(credential.Heads(revisions, credentialID), func(head domain.CredentialMetadata) bool {
				return head.State == "active" && head.Consumer == consumerName && head.Zone == zone
			}) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (runtime *Runtime) materializeAll(ctx context.Context, zone string, automatic bool) error {
	all, err := runtime.allRecords(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, scope := range []ledgerScope{sharedLedger, localLedger} {
		for _, credentialID := range credentialIDs(all[scope]) {
			heads := credential.Heads(all[scope], credentialID)
			if len(heads) != 1 {
				failures = append(failures, fmt.Errorf("%s has %d heads", credentialID, len(heads)))
				continue
			}
			if zone != "" && heads[0].Zone != zone {
				continue
			}
			if err := runtime.materializeCredential(ctx, scope, credentialID, automatic); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

func (runtime *Runtime) materializeCredential(ctx context.Context, scope ledgerScope, credentialID string, automatic bool) error {
	revisions, err := runtime.records(ctx, scope)
	if err != nil {
		return err
	}
	heads := credential.Heads(revisions, credentialID)
	if len(heads) != 1 {
		return fmt.Errorf("%s has %d heads; resolve before materializing", credentialID, len(heads))
	}
	head := heads[0]
	destination, mapped, err := runtime.materializedPath(ctx, head)
	if err != nil || !mapped {
		return err
	}
	if runtime.removesConsumerFile(head) {
		if err := os.Remove(destination); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return runtime.removeLegacyConsumer(head.Consumer, head.Zone)
	}
	identity, err := runtime.Identity()
	if err != nil {
		return err
	}
	if !contains(head.RecipientActors, identity.ActorID) {
		return nil
	}
	if head.Exclusive {
		trusted, lastSuccess := false, int64(0)
		if head.AuthorityHost != identity.ActorID {
			if peer, found, err := runtime.peerByActor(head.AuthorityHost); err != nil {
				return err
			} else if found {
				trusted = true
				state, err := runtime.readState(peer.Name)
				if err != nil {
					return err
				}
				lastSuccess = state.LastSuccess
			}
		}
		decision, err := credential.CheckExclusiveAccess(head, identity.ActorID, runtime.currentAssignment(head),
			trusted, lastSuccess, time.Now().Unix(),
			time.Duration(positiveInt(runtime.env["SUBYARD_KEYS_AUTHORITY_MAX_AGE"], 3600))*time.Second)
		if err != nil {
			return err
		}
		switch decision.Reason {
		case "authority-local", "authority-fresh":
		case "not-assigned":
			if err := os.Remove(destination); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		case "authority-untrusted":
			return fmt.Errorf("%s has no trusted authority", credentialID)
		case "authority-stale":
			return fmt.Errorf("%s has no fresh authority exchange", credentialID)
		default:
			return fmt.Errorf("%s has invalid exclusive access", credentialID)
		}
	}
	payload, err := runtime.decrypt(ctx, scope, head)
	if err != nil {
		return err
	}
	defer clear(payload)
	if err := runtime.validateConsumerPayload(head.Consumer, payload); err != nil {
		return err
	}
	if err := atomicWrite(destination, payload, 0o600); err != nil {
		return err
	}
	if err := runtime.removeLegacyConsumer(head.Consumer, head.Zone); err != nil {
		return err
	}
	if !automatic {
		fmt.Fprintf(runtime.config.Stderr, "  [ ok ] materialized %s -> %s\n", credentialID, destination)
	}
	return nil
}

// materializedPath is where the head's consumer file is written or removed. An
// active credential of a removed profile maps to none, so it stays encrypted,
// unless it is assigned to another yard: then its file here still has to go. A
// deleted or revoked credential maps to none once another credential took over
// its consumer: the file belongs to that one.
func (runtime *Runtime) materializedPath(ctx context.Context, head domain.CredentialMetadata) (string, bool, error) {
	path, mapped, err := runtime.consumerPath(head.Consumer, head.Zone)
	if err == nil && mapped && head.State != "active" {
		if _, statErr := os.Lstat(path); statErr == nil {
			taken, err := runtime.consumerTaken(ctx, head.Consumer, head.Zone)
			return path, !taken, err
		}
	}
	if err != nil || !mapped || head.State != "active" || !runtime.retiredConsumer(head.Consumer) {
		return path, mapped, err
	}
	if _, err := runtime.Identity(); err != nil {
		return "", false, err
	}
	return path, head.Exclusive && !runtime.ownAssignment(head.AssignedYard), nil
}

// removesConsumerFile reports whether the head's mapped file is only removed.
func (runtime *Runtime) removesConsumerFile(head domain.CredentialMetadata) bool {
	return head.State != "active" || runtime.retiredConsumer(head.Consumer)
}

func (runtime *Runtime) retiredConsumer(name string) bool { return runtime.retiredOwners[name] != "" }

// checkNewConsumer refuses a consumer that a new credential cannot use.
func (runtime *Runtime) checkNewConsumer(consumer, zone string) error {
	if runtime.retiredConsumer(consumer) {
		return fmt.Errorf("credential consumer %q belonged to a profile that was removed from Subyard; use --consumer none to keep the value encrypted", consumer)
	}
	_, _, err := runtime.consumerPath(consumer, zone)
	return err
}

func (runtime *Runtime) consumerPath(consumerName, zone string) (string, bool, error) {
	if !validZone(zone) {
		return "", false, errors.New("invalid credential zone")
	}
	if consumerName == "none" || consumerName == "" {
		return "", false, nil
	}
	for _, consumer := range slices.Concat(runtime.consumers, runtime.retiredConsumers) {
		if consumer.ID != consumerName {
			continue
		}
		if consumer.Zone != "*" && consumer.Zone != zone {
			return "", false, fmt.Errorf("%s requires the %s zone", consumerName, consumer.Zone)
		}
		destination := filepath.Join(runtime.config.ConsumerRoot, strings.ReplaceAll(consumer.Path, "{zone}", zone))
		if !pathWithin(destination, runtime.config.ConsumerRoot) {
			return "", false, errors.New("credential consumer escapes its root")
		}
		return destination, true, nil
	}
	return "", false, errors.New("invalid credential consumer")
}

func (runtime *Runtime) detectConsumer(path string) string {
	consumer, _ := runtime.detectConsumerZone(path)
	return consumer
}

func (runtime *Runtime) detectZone(path string) string {
	_, zone := runtime.detectConsumerZone(path)
	return zone
}

func (runtime *Runtime) detectConsumerZone(path string) (string, string) {
	clean := filepath.Clean(path)
	for _, consumer := range runtime.consumers {
		zone := consumer.Zone
		if zone == "*" {
			zone = "global"
		}
		if strings.Contains(consumer.Path, "{zone}") {
			pattern := filepath.Join(runtime.config.ConsumerRoot, consumer.Path)
			prefix, suffix, _ := strings.Cut(pattern, "{zone}")
			if !strings.HasPrefix(clean, prefix) || !strings.HasSuffix(clean, suffix) || len(clean) < len(prefix)+len(suffix) {
				continue
			}
			zone = clean[len(prefix) : len(clean)-len(suffix)]
			if !validZone(zone) {
				continue
			}
		}
		destination, mapped, err := runtime.consumerPath(consumer.ID, zone)
		if err == nil && mapped && destination == clean {
			return consumer.ID, zone
		}
	}
	return "none", "global"
}

func (runtime *Runtime) checkExclusive(ctx context.Context, zone string) error {
	if !runtime.Initialized() {
		return nil
	}
	revisions, err := runtime.records(ctx, sharedLedger)
	if err != nil {
		return err
	}
	identity, err := runtime.Identity()
	if err != nil {
		return err
	}
	for _, credentialID := range credentialIDs(revisions) {
		heads := credential.Heads(revisions, credentialID)
		matches := false
		for _, head := range heads {
			matches = matches || head.Exclusive && head.Zone == zone && head.State == "active"
		}
		if !matches {
			continue
		}
		if len(heads) != 1 {
			return fmt.Errorf("exclusive credential %q has unresolved heads", credentialID)
		}
		head := heads[0]
		trusted, last := false, int64(0)
		if head.AuthorityHost != identity.ActorID {
			if peer, found, err := runtime.peerByActor(head.AuthorityHost); err != nil {
				return err
			} else if found {
				trusted = true
				state, err := runtime.readState(peer.Name)
				if err != nil {
					return err
				}
				last = state.LastSuccess
			}
		}
		decision, err := credential.CheckExclusiveAccess(head, identity.ActorID, runtime.currentAssignment(head),
			trusted, last, time.Now().Unix(),
			time.Duration(positiveInt(runtime.env["SUBYARD_KEYS_AUTHORITY_MAX_AGE"], 3600))*time.Second)
		if err != nil {
			return fmt.Errorf("exclusive credential %q has invalid access metadata", credentialID)
		}
		switch decision.Reason {
		case "authority-local", "authority-fresh":
		case "not-assigned":
			return fmt.Errorf("exclusive credential %q is assigned to another yard", credentialID)
		case "authority-untrusted":
			return fmt.Errorf("exclusive authority for %q is not trusted", credentialID)
		case "authority-stale":
			return fmt.Errorf("authority grant for %q is stale; sync keys before start", credentialID)
		default:
			return fmt.Errorf("exclusive credential %q has an invalid access decision", credentialID)
		}
	}
	return nil
}

func (runtime *Runtime) currentYardID() string {
	return runtime.actorID() + "/" + runtime.config.Context
}

// currentAssignment is the assignment of this yard that head names: by stable
// yard ID when head uses it, otherwise by name.
func (runtime *Runtime) currentAssignment(head domain.CredentialMetadata) string {
	if id := runtime.config.ContextID; id != "" && head.AssignedYard == runtime.actorID()+"/"+id {
		return head.AssignedYard
	}
	return runtime.currentYardID()
}

// ownAssignment reports whether assignment names this yard, by name or by
// its stable ID.
func (runtime *Runtime) ownAssignment(assignment string) bool {
	id := runtime.config.ContextID
	return assignment == runtime.currentYardID() || id != "" && assignment == runtime.actorID()+"/"+id
}

// ownKey is the assignment that names this yard: by its stable ID when it has
// one, otherwise by name.
func (runtime *Runtime) ownKey() string {
	return runtime.actorID() + "/" + firstNonEmpty(runtime.config.ContextID, runtime.config.Context)
}

// targetYardID asks a target yard for its stable ID. A yard without one, or a
// release that does not report it, is assigned by name.
func (runtime *Runtime) targetYardID(ctx context.Context, target Target) string {
	output, err := runtime.callTarget(ctx, target, []string{"_keys-exchange", "yard-id"}, nil)
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(output))
	if !domain.YardIDShape(id) {
		return ""
	}
	return id
}

func (runtime *Runtime) actorID() string {
	identity, _ := runtime.Identity()
	return identity.ActorID
}

func (runtime *Runtime) assignmentExec(ctx context.Context, assignment string, arguments ...string) ([]byte, error) {
	actor, contextName, err := splitAssignment(assignment)
	if err != nil {
		return nil, err
	}
	identity, err := runtime.Identity()
	if err != nil {
		return nil, err
	}
	if actor == identity.ActorID {
		if id := runtime.config.ContextID; id != "" && contextName == id {
			contextName = runtime.config.Context
		}
		return runtime.callTarget(ctx, Target{Name: contextName, Transport: "local"}, arguments, nil)
	}
	peer, found, err := runtime.peerByActor(actor)
	if err != nil || !found {
		return nil, firstError(err, errors.New("assignment host is not enrolled"))
	}
	return runtime.callPeerContext(ctx, peer, contextName, arguments)
}

func (runtime *Runtime) stopAssignedConsumer(ctx context.Context, assignment, consumer, zone string) error {
	_, err := runtime.assignmentExec(ctx, assignment, "_keys-exchange", "stop-consumer", consumer, zone, "--yes")
	return err
}

func (runtime *Runtime) syncAssignmentHost(ctx context.Context, assignment string) error {
	actor, _, err := splitAssignment(assignment)
	if err != nil {
		return err
	}
	identity, err := runtime.Identity()
	if err != nil || actor == identity.ActorID {
		return err
	}
	peer, found, err := runtime.peerByActor(actor)
	if err != nil || !found {
		return firstError(err, errors.New("assignment host is not enrolled"))
	}
	return runtime.syncPreparedPeer(ctx, peer)
}

func (runtime *Runtime) refreshAssignment(ctx context.Context, assignment string) error {
	_, err := runtime.assignmentExec(ctx, assignment, "_keys-exchange", "refresh", runtime.actorID())
	return err
}

func validateClassification(label, kind, zone, consumerName string) error {
	if label == "" || len(label) > 128 || strings.ContainsAny(label, "\r\n") {
		return errors.New("credential label is invalid")
	}
	if !domain.SafeID(kind) {
		return fmt.Errorf("invalid credential kind %q", kind)
	}
	if !validZone(zone) {
		return fmt.Errorf("invalid credential zone %q", zone)
	}
	if zone == "prod" || zone == "production" {
		return errors.New("production credentials are outside the Subyard credential ledger scope")
	}
	if !domain.SafeName(consumerName) {
		return fmt.Errorf("invalid consumer %q", consumerName)
	}
	return nil
}

func validZone(zone string) bool { return domain.SafeID(zone) && zone != "." && zone != ".." }

func decodeIdentity(payload []byte) (Identity, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var identity Identity
	if err := decoder.Decode(&identity); err != nil {
		return Identity{}, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Identity{}, errors.New("identity has trailing data")
	}
	return identity, validateIdentity(identity)
}

func credentialIDs(revisions []domain.CredentialMetadata) []string {
	set := make(map[string]struct{})
	for _, revision := range revisions {
		set[revision.CredentialID] = struct{}{}
	}
	result := make([]string, 0, len(set))
	for credentialID := range set {
		result = append(result, credentialID)
	}
	sort.Strings(result)
	return result
}

func headIDs(heads []domain.CredentialMetadata) []string {
	result := make([]string, 0, len(heads))
	for _, head := range heads {
		result = append(result, head.RevisionID)
	}
	sort.Strings(result)
	return result
}

func (runtime *Runtime) headSnapshot(ctx context.Context) ([]string, error) {
	all, err := runtime.allRecords(ctx)
	if err != nil {
		return nil, err
	}
	var snapshot []string
	for _, scope := range []ledgerScope{sharedLedger, localLedger} {
		for _, credentialID := range credentialIDs(all[scope]) {
			heads := credential.Heads(all[scope], credentialID)
			for _, head := range heads {
				payload, err := json.Marshal(head)
				if err != nil {
					return nil, err
				}
				snapshot = append(snapshot, string(scope)+":"+credentialID+":"+string(payload))
			}
		}
	}
	return snapshot, nil
}

func sameCredentialMetadata(left, right domain.CredentialMetadata) bool {
	leftPayload, leftErr := json.Marshal(left)
	rightPayload, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftPayload, rightPayload)
}

func withoutYes(arguments []string) []string {
	result := make([]string, 0, len(arguments))
	for _, argument := range arguments {
		if argument != "-y" && argument != "--yes" {
			result = append(result, argument)
		}
	}
	return result
}

func onlyYes(arguments []string) error {
	if len(withoutYes(arguments)) != 0 {
		return errors.New("unexpected arguments")
	}
	return nil
}

func optionalValue(arguments []string) (string, error) {
	values := withoutYes(arguments)
	if len(values) > 1 {
		return "", errors.New("too many arguments")
	}
	if len(values) == 1 {
		return values[0], nil
	}
	return "", nil
}

func requiredValue(arguments []string, message string) (string, error) {
	values := withoutYes(arguments)
	if len(values) != 1 {
		return "", errors.New(message)
	}
	return values[0], nil
}

func parseCredentialAndFile(arguments []string) (string, string, error) {
	values := withoutYes(arguments)
	credentialID, source := "", ""
	for index := 0; index < len(values); index++ {
		if values[index] == "--file" {
			index++
			if index >= len(values) || strings.HasPrefix(values[index], "-") {
				return "", "", errors.New("--file needs a path")
			}
			source = values[index]
			continue
		}
		if strings.HasPrefix(values[index], "-") || credentialID != "" {
			return "", "", fmt.Errorf("unexpected argument %q", values[index])
		}
		credentialID = values[index]
	}
	if !validCredentialID(credentialID) {
		return "", "", errors.New("a valid credential ID is required")
	}
	return credentialID, source, nil
}

func splitAssignment(assignment string) (string, string, error) {
	actor, contextName, found := strings.Cut(assignment, "/")
	if !found || !domain.SafeID(actor) || !domain.SafeName(contextName) {
		return "", "", errors.New("invalid credential assignment")
	}
	return actor, contextName, nil
}

func contains[T comparable](values []T, wanted T) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func firstError(primary, fallback error) error {
	if primary != nil {
		return primary
	}
	return fallback
}

func ageHuman(seconds int64) string {
	if seconds < 0 {
		seconds = 0
	}
	switch {
	case seconds < 60:
		return strconv.FormatInt(seconds, 10) + "s"
	case seconds < 3600:
		return strconv.FormatInt(seconds/60, 10) + "m"
	case seconds < 86400:
		return strconv.FormatInt(seconds/3600, 10) + "h"
	default:
		return strconv.FormatInt(seconds/86400, 10) + "d"
	}
}

// Snapshot includes metadata and resolved consumer destinations, never plaintext.
type materializationFact struct {
	Scope       ledgerScope
	Head        domain.CredentialMetadata
	Destination string
	Remove      bool
}

func (runtime *Runtime) materializationSnapshot(ctx context.Context, zone string) ([]materializationFact, error) {
	all, err := runtime.allRecords(ctx)
	if err != nil {
		return nil, err
	}
	var facts []materializationFact
	for _, scope := range []ledgerScope{sharedLedger, localLedger} {
		for _, id := range credentialIDs(all[scope]) {
			for _, head := range credential.Heads(all[scope], id) {
				if zone != "" && head.Zone != zone {
					continue
				}
				path, mapped, err := runtime.materializedPath(ctx, head)
				if err != nil {
					return nil, err
				}
				if !mapped {
					continue
				}
				facts = append(facts, materializationFact{scope, head, path, runtime.removesConsumerFile(head)})
			}
		}
	}
	return facts, nil
}

func metadataDigest(facts any) string {
	payload, err := json.Marshal(facts)
	if err != nil {
		panic("credential metadata must be JSON encodable")
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

func (prepared Prepared) withMaterializationPlan(facts []materializationFact) Prepared {
	decision := domain.StepApply
	if !prepared.Changed {
		decision = domain.StepSkip
	}
	for i, fact := range facts {
		desired := "authorized active revision materialized with mode 0600"
		if fact.Remove {
			desired = "mapped consumer absent"
		}
		prepared.Steps = append(prepared.Steps, domain.OperationStep{ID: fmt.Sprintf("consumer-%d", i), Target: "credential/" + fact.Head.CredentialID + "/consumer/" + fact.Head.Consumer + "/zone/" + fact.Head.Zone, Observed: "revision " + fact.Head.RevisionID + " state " + fact.Head.State, Desired: desired, Decision: decision, Preconditions: []string{"captured ledger and owner consumer mapping remain unchanged"}, Verify: "native consumer ownership, permissions and materialization checks succeed", Consequence: "materialize the approved credential consumer " + fact.Head.Consumer + " in zone " + fact.Head.Zone})
	}
	prepared.Binding = metadataDigest(struct {
		Action domain.ActionID
		Steps  []domain.OperationStep
		Facts  []materializationFact
	}{prepared.Action, prepared.Steps, facts})
	return prepared
}

func (prepared Prepared) withPeerPlan(peers []domain.CredentialPeer, desired, verify string, facts any) Prepared {
	for index, peer := range peers {
		decision := domain.StepApply
		if !prepared.Changed || (strings.HasPrefix(desired, "manual-only=") && desired == "manual-only="+strconv.FormatBool(peer.ManualOnly)) {
			decision = domain.StepSkip
		}
		prepared.Steps = append(prepared.Steps, domain.OperationStep{ID: fmt.Sprintf("peer-%d", index), Target: "credential-peer/" + peer.Name, Observed: "actor " + peer.ActorID + " manual-only=" + strconv.FormatBool(peer.ManualOnly), Desired: desired, Decision: decision, Preconditions: []string{"captured peer identity, destination and ledger metadata remain unchanged"}, Verify: verify, Consequence: "update credential peer " + peer.Name})
	}
	prepared.Binding = metadataDigest(struct {
		Action domain.ActionID
		Steps  []domain.OperationStep
		Peers  []domain.CredentialPeer
		Facts  any
	}{prepared.Action, prepared.Steps, peers, facts})
	return prepared
}
