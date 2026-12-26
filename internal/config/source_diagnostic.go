package config

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/Subyard/Subyard/internal/domain"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// SourceError retains config provenance without rendering input values or the
// wrapped cause. Call SourceDiagnostic at the operation boundary to localize it.
type SourceError struct {
	Path         string
	Line         int
	Key          string
	Role         string
	Reason       string
	cause        error
	ownerLocal   bool
	localDetails string
	unknownKey   bool // Key is an operator-written name outside the catalog.
}

func (err *SourceError) Error() string {
	if err.ownerLocal {
		return err.Role + ": " + err.Reason
	}
	return err.diagnostic("")
}
func (err *SourceError) Unwrap() error { return err.cause }

// SourceDiagnostic returns only trusted source context, never arbitrary error
// text. Paths within configHome are relative to that root; external sources are
// identified without exposing an absolute operator or repository path.
func SourceDiagnostic(configHome string, err error) (string, bool) {
	var messages []string
	seen := map[string]bool{}
	for _, source := range sourceErrors(err) {
		message := source.diagnostic(configHome)
		if source.ownerLocal && configHome == "" {
			message = source.Error()
		}
		if !seen[message] {
			seen[message] = true
			messages = append(messages, message)
		}
	}
	return strings.Join(messages, "; "), len(messages) != 0
}

// Keep an outer SourceError's provenance when it wraps another source error.
func sourceErrors(err error) []*SourceError {
	for ; err != nil; err = errors.Unwrap(err) {
		switch cause := err.(type) {
		case *SourceError:
			return []*SourceError{cause}
		case interface{ Unwrap() []error }:
			var sources []*SourceError
			for _, child := range cause.Unwrap() {
				sources = append(sources, sourceErrors(child)...)
			}
			return sources
		}
	}
	return nil
}

// OwnerMetadataError retains nonsecret owner-local metadata for the invoking
// CLI. Its default and public source diagnostics omit local details and paths.
// Callers must supply fixed reasons, never arbitrary wrapped error text.
func OwnerMetadataError(path, role, reason, localDetails string, cause error) error {
	return &SourceError{Path: path, Role: role, Reason: reason, cause: cause, ownerLocal: true, localDetails: localDetails}
}

// OwnerMetadataContext adds provenance without dropping typed or local facts.
func OwnerMetadataContext(path, role string, cause error) error {
	var source *SourceError
	if errors.As(cause, &source) && source.ownerLocal {
		copy := *source
		if copy.Path == "" {
			copy.Path = path
		} else if path != "" && copy.Path != path {
			if copy.localDetails != "" {
				copy.localDetails += "; "
			}
			copy.localDetails += role + " source=" + QuoteMetadataPath(path)
		}
		if role != "" && copy.Role != role {
			copy.Role = role + " / " + copy.Role
		}
		copy.cause = cause
		return &copy
	}
	return OwnerMetadataError(path, role, "invalid protected metadata", "", cause)
}

// OwnerSourceDiagnostic is only for the local operation's stderr boundary.
// RPC, activation and other remote consumers must use the default diagnostic.
func OwnerSourceDiagnostic(err error) (string, bool) {
	for current := err; current != nil; current = errors.Unwrap(current) {
		if _, load := current.(*LoadError); load {
			return "", false // Its text already renders each source.
		}
	}
	// An owner-local cause must not replace the other refusals or their labels.
	var refusals *domain.Refusals
	if errors.As(err, &refusals) {
		messages, local := []string{}, false
		for _, cause := range refusals.Unwrap() {
			message := cause.Error()
			if diagnostic, ok := OwnerSourceDiagnostic(cause); ok {
				var source *SourceError
				var nested *domain.Refusals
				replaced := message
				if errors.As(cause, &source) && !errors.As(cause, &nested) {
					replaced = source.Error()
				}
				message, local = strings.Replace(message, replaced, diagnostic, 1), true
			}
			messages = append(messages, message)
		}
		return strings.Replace(err.Error(), refusals.Error(), strings.Join(messages, "; "), 1), local
	}
	var source *SourceError
	var load *LoadError
	if errors.As(err, &load) || !errors.As(err, &source) || !source.ownerLocal {
		return "", false
	}
	message := source.Role + ": " + source.Reason
	if errors.Is(err, domain.ErrPlanStale) {
		message = domain.ErrPlanStale.Error() + ": " + message
	}
	if source.Path != "" {
		message += "; source=" + QuoteMetadataPath(source.Path)
	}
	if source.localDetails != "" {
		message += "; " + source.localDetails
	}
	return message, true
}

// QuoteMetadataPath bounds and escapes explicitly allowlisted nonsecret path
// metadata. Never use this for configuration contents or credential URLs.
func QuoteMetadataPath(path string) string {
	if strings.Contains(path, "://") {
		return "unavailable (URL-shaped metadata)"
	}
	return strconv.QuoteToASCII(boundMetadataPath(path))
}

// Keep both the source root and the filename when shortening long paths.
func boundMetadataPath(path string) string {
	const limit, gap = 256, "..."
	if len(path) > limit {
		first := (limit - len(gap)) / 2
		last := len(path) - (limit - len(gap) - first)
		for first > 0 && !utf8.RuneStart(path[first]) {
			first--
		}
		for last < len(path) && !utf8.RuneStart(path[last]) {
			last++
		}
		return path[:first] + gap + path[last:]
	}
	return path
}

// MetadataAccessReason classifies an access failure without rendering a path,
// arbitrary wrapped stderr, or bytes from a protected source.
func MetadataAccessReason(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "source is missing (observed metadata unavailable)"
	case errors.Is(err, os.ErrPermission):
		return "source permission denied (observed metadata unavailable)"
	case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENOTDIR):
		return "source has unsafe file type (observed metadata unavailable)"
	default:
		return "cannot read source (observed metadata unavailable)"
	}
}

// FileMetadata reports only native type, permission and owner facts already
// observed by a safety check. It does not validate or read the source again.
func FileMetadata(info os.FileInfo) string {
	owner := "unavailable"
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		owner = strconv.FormatUint(uint64(stat.Uid), 10)
	}
	kind := info.Mode().Type().String()
	switch {
	case info.Mode().IsRegular():
		kind = "regular"
	case info.IsDir():
		kind = "directory"
	case info.Mode()&os.ModeSymlink != 0:
		kind = "symlink"
	}
	return fmt.Sprintf("observed type=%s, mode=%04o, uid=%s", kind, info.Mode().Perm(), owner)
}

func (err *SourceError) diagnostic(configHome string) string {
	path := err.Path
	role := err.Role
	if configHome != "" && filepath.IsAbs(path) {
		relative, relErr := filepath.Rel(filepath.Clean(configHome), filepath.Clean(path))
		if relErr == nil && relative != ".." && !filepath.IsAbs(relative) &&
			!strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			path = filepath.ToSlash(relative)
			if strings.HasPrefix(path, GitSettingsRelativePath+"/") {
				role = "Git " + role
			} else {
				role = "local " + role
			}
		} else if errors.Is(err, errSettingExpansion) {
			path = filepath.Base(path)
		} else {
			path = "configuration source outside config home"
		}
	}
	if path == "" {
		path = "configuration"
	}
	// Bound and quote paths because filenames may contain terminal controls.
	path = boundMetadataPath(path)
	if strings.ContainsFunc(path, unicode.IsControl) {
		path = strconv.QuoteToASCII(path)
	}
	if err.Line > 0 {
		path += fmt.Sprintf(":%d", err.Line)
	}
	if err.Key != "" {
		path += ": " + err.Key
	}
	return path + " (" + role + "): " + err.Reason
}

func sourceError(path string, line int, key, role, reason string, cause error) error {
	return &SourceError{Path: path, Line: line, Key: key, Role: role, Reason: reason, cause: cause}
}

func sourceContext(path string, line int, key, role string, cause error) error {
	var source *SourceError
	if errors.As(cause, &source) {
		copy := *source
		if copy.Path == "" {
			copy.Path = path
			copy.Line = line
		}
		if copy.Key == "" {
			copy.Key = key
		}
		copy.Role = role
		copy.cause = cause
		return &copy
	}
	return sourceError(path, line, key, role, "invalid configuration assignment", cause)
}

func recognizedSettingKey(settings Catalog, name string) string {
	name = CanonicalSettingName(name)
	if len(name) <= 128 && ValidVariable(name) {
		if _, ok := settings.LookupSetting(name); ok {
			return name
		}
	}
	return ""
}

func recordSettingKey(record string) string {
	name, _ := envRecordAssignment(record)
	return recognizedSettingKey(Catalog{}, name)
}

func (tracker *settingTracker) sourceError(name, reason string, cause error) error {
	path, line, role := "", 0, "configuration"
	if assignments := tracker.assignments[name]; len(assignments) > 0 {
		assignment := assignments[len(assignments)-1]
		path, line = assignment.Path, assignment.Line
		role = tracker.layers[assignment.Layer].Role
	}
	return sourceError(path, line, recognizedSettingKey(tracker.catalog, name), role, reason, cause)
}

func sourceAccessError(path, role string, err error) error {
	reason := "cannot read configuration source: " + MetadataAccessReason(err)
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
		reason = "configuration source has unsafe file type; observed metadata unavailable"
	}
	return sourceError(path, 0, "", role, reason, err)
}

func settingValueReason(definition SettingDefinition) string {
	if len(definition.Enum) != 0 {
		return "invalid value; must be one of " + strings.Join(definition.Enum, ", ")
	}
	switch definition.Type {
	case SettingPort:
		return fmt.Sprintf("invalid port value; must be in range %d..%d", definition.Minimum, definition.Maximum)
	case SettingInteger:
		if definition.Maximum != 0 {
			return fmt.Sprintf("invalid integer value; must be in range %d..%d", definition.Minimum, definition.Maximum)
		}
		return "invalid integer value"
	case SettingMountList:
		return "invalid mount list"
	case SettingLinkList:
		return "invalid persistent-link list"
	case SettingBoolean:
		return "invalid boolean value"
	case SettingSize:
		return "invalid size value"
	case SettingName, SettingNameList:
		return "invalid name value"
	case SettingAbsolutePath, SettingRelativePath, SettingRegularFilePath:
		return "invalid path value"
	case SettingIPv4:
		return "invalid IPv4 value"
	case SettingInterface:
		return "invalid network interface value"
	case SettingSHA256:
		return "invalid SHA-256 value"
	case SettingVersion:
		return "invalid version value"
	case SettingExecutable:
		return "invalid executable value"
	case SettingImageReference:
		return "invalid image-reference value"
	default:
		return "invalid setting value"
	}
}

// SourceAliasRepairRetry identifies the bounded local repair boundary without rendering values.
func SourceAliasRepairRetry(home, yard string, cause error) string {
	if !domain.SafeName(yard) {
		return ""
	}
	sources := sourceErrors(cause)
	index := slices.IndexFunc(sources, func(source *SourceError) bool {
		return source.Reason == "conflicting legacy and canonical settings" &&
			slices.Contains([]string{"YARD_IMAGE", "YARD_IMAGE_FALLBACK", "ENVIRONMENT_PROFILES", "CODING_TOOL_INTEGRATIONS"}, source.Key)
	})
	if index < 0 {
		return ""
	}
	source := sources[index]
	scope := ""
	switch filepath.Clean(source.Path) {
	case filepath.Join(home, "config.env"):
		scope = "host"
	case filepath.Join(home, "overrides", "shared", "config.env"):
		scope = "shared"
	case filepath.Join(home, "yards", yard, "config.env"), filepath.Join(home, "yards", yard+".env"):
		scope = "yard"
	}
	if scope == "" {
		return "run config validate; restore the owning source or use its supported schema migration"
	}
	return fmt.Sprintf("choose the desired value explicitly, then run yard -Y %s config repair-alias %s CHOSEN_VALUE --scope %s --local --check", yard, source.Key, scope)
}

// ConfigDiagnostic is the value-free rendering of a configuration load or
// validation failure: every classified refusal in its collected order, fixed
// next steps, and whether some cause has no public classification.
type ConfigDiagnostic struct {
	Refusals []string
	Next     []string
	// Typed holds the refusals that have a published code, in collected order.
	Typed        []TypedRefusal
	Unclassified bool
	// typedAt is the index in Refusals of each Typed entry.
	typedAt      []int
	known        []KnownCause
	seenRefusals map[string]bool
	seenNext     map[string]bool
}

// SourceInvalidCode is the wire name of a refused configuration source; never rename it.
const SourceInvalidCode = "source-invalid"

// TypedRefusal is one domain.ConfigRefusal or refused configuration source with
// its wire name, fixed next step and the validated names it refers to.
type TypedRefusal struct {
	Code       string
	Text, Next string
	Names      []string
}

// typedSource omits the path, the line, local details and an unknown name of source.
func typedSource(source *SourceError, next string) TypedRefusal {
	typed := TypedRefusal{Code: SourceInvalidCode, Text: source.Role + ": " + source.Reason, Next: next}
	if source.Path != "" {
		typed.Next = "run config validate on the owner to find the source, then correct it"
	}
	if source.unknownKey {
		typed.Text = source.Role + ": an unknown setting " + source.Reason
	} else if _, ok := domain.ConfigSettingName(source.Key); ok {
		typed.Text, typed.Names = source.Key+": "+source.Reason, []string{source.Key}
	}
	return typed
}

// Complete reports that every cause is a typed refusal.
func (diagnostic ConfigDiagnostic) Complete() bool {
	return !diagnostic.Unclassified && len(diagnostic.Typed) == len(diagnostic.Refusals)
}

// KnownCause is a boundary's own sentinel with fixed, value-free text.
type KnownCause struct {
	Err        error
	Text, Next string
}

// publicReason is a refusal of fixed text, without values, that Diagnose
// renders as it is.
type publicReason string

func (reason publicReason) Error() string                  { return string(reason) }
func (reason publicReason) PublicConfigDiagnostic() string { return string(reason) }

// Diagnose classifies each independent cause of err. It renders only source
// diagnostics, retired-template guidance, typed refusals and known causes,
// never other text.
func Diagnose(configHome string, err error, known ...KnownCause) ConfigDiagnostic {
	diagnostic := ConfigDiagnostic{known: known}
	diagnostic.add(configHome, err)
	diagnostic.known = nil
	diagnostic.seenRefusals, diagnostic.seenNext = nil, nil
	return diagnostic
}

func (diagnostic *ConfigDiagnostic) add(configHome string, err error) {
	for current := err; current != nil; current = errors.Unwrap(current) {
		if index := slices.IndexFunc(diagnostic.known, func(cause KnownCause) bool { return cause.Err == current }); index >= 0 {
			diagnostic.addRefusal(diagnostic.known[index].Text)
			diagnostic.addNext(diagnostic.known[index].Next)
			return
		}
		if current == ErrUnknownYard {
			current = domain.NewConfigRefusal(domain.ConfigUnknownYard)
		}
		if current == ErrLegacyGitSettingsMigration {
			diagnostic.addRefusal(current.Error())
			return
		}
		if text, next, ok := operationSentinel(current); ok {
			// Operation sentinels keep their own fixed text, never the generic tail.
			diagnostic.addRefusal(text)
			diagnostic.addNext(next)
			return
		}
		switch typed := current.(type) {
		case *SettingsFileConflict:
			diagnostic.addRefusal(typed.Error())
			diagnostic.addNext("merge the named files into one, then run config validate")
			return
		case *SourceError:
			message, _ := SourceDiagnostic(configHome, typed)
			next := "use a supported value for the named setting"
			if typed.Path != "" {
				next = "correct the named configuration source, then run config validate"
			}
			// Protected owner metadata is not a configuration source.
			if diagnostic.addRefusal(message) && !typed.ownerLocal {
				diagnostic.Typed = append(diagnostic.Typed, typedSource(typed, next))
				diagnostic.typedAt = append(diagnostic.typedAt, len(diagnostic.Refusals)-1)
			}
			diagnostic.addNext(next)
			return
		case *domain.ConfigRefusal:
			diagnostic.addTyped(typed, typed.Error())
			return
		case *yardTemplateError:
			diagnostic.addTyped(typed.refusal, typed.refusal.Error()+" in "+yardFileSource(configHome, typed.yardFile))
			return
		case *retiredYardTemplateError:
			diagnostic.addRefusal(typed.render(yardFileSource(configHome, typed.yardFile)))
			return
		case interface {
			PublicConfigLabel() string
			Unwrap() error
		}:
			// A boundary label prefixes each classified cause; next steps are kept.
			nested := ConfigDiagnostic{known: diagnostic.known}
			nested.add(configHome, typed.Unwrap())
			labeled := func(refusal string) string {
				if label := typed.PublicConfigLabel(); label != "" {
					return label + ": " + refusal
				}
				return refusal
			}
			for index, refusal := range nested.Refusals {
				if !diagnostic.addRefusal(labeled(refusal)) {
					continue
				}
				if at := slices.Index(nested.typedAt, index); at >= 0 {
					refusalTyped := nested.Typed[at]
					refusalTyped.Text = labeled(strings.TrimPrefix(refusalTyped.Text, typed.PublicConfigLabel()+": "))
					diagnostic.Typed = append(diagnostic.Typed, refusalTyped)
					diagnostic.typedAt = append(diagnostic.typedAt, len(diagnostic.Refusals)-1)
				}
			}
			for _, next := range nested.Next {
				diagnostic.addNext(next)
			}
			diagnostic.Unclassified = diagnostic.Unclassified || nested.Unclassified
			return
		case interface{ PublicConfigDiagnostic() string }:
			// A boundary's own fixed refusal text, naming only validated settings.
			diagnostic.addRefusal(typed.PublicConfigDiagnostic())
			return
		case *LoadError:
			diagnostic.add(cmp.Or(configHome, typed.home), typed.cause)
			return
		case *domain.Refusals:
			for _, cause := range typed.Unwrap() {
				diagnostic.add(configHome, cause)
			}
			return
		case *domain.ConfigRefusalCause:
			// The raw detail is explained by its typed refusal.
			diagnostic.add(configHome, typed.Refusal)
			return
		case interface{ Unwrap() []error }:
			// Joined or multi-wrapped causes are independent; each is classified.
			for _, cause := range typed.Unwrap() {
				diagnostic.add(configHome, cause)
			}
			return
		}
	}
	diagnostic.Unclassified = true
}

// yardFileSource names a yard file relative to the config home, like source diagnostics.
func yardFileSource(configHome, yardFile string) string {
	if relative, err := filepath.Rel(filepath.Clean(configHome), filepath.Clean(yardFile)); configHome != "" && err == nil && filepath.IsLocal(relative) {
		return strconv.QuoteToASCII(filepath.ToSlash(relative))
	}
	return "the yard's config.env"
}

func (diagnostic *ConfigDiagnostic) addTyped(refusal *domain.ConfigRefusal, text string) {
	if diagnostic.addRefusal(text) {
		diagnostic.Typed = append(diagnostic.Typed, TypedRefusal{refusal.Code().Name(), text, refusal.Next(), refusal.Names()})
		diagnostic.typedAt = append(diagnostic.typedAt, len(diagnostic.Refusals)-1)
	}
	diagnostic.addNext(refusal.Next())
}

// LoadError is one refusal of a configuration load; Load collects several in
// domain.Refusals. Its text is safe at every boundary: Diagnose renders the
// cause without values or absolute paths.
type LoadError struct {
	home, yard string
	cause      error
}

func (err *LoadError) Error() string {
	var known []KnownCause
	if domain.SafeName(err.yard) {
		known = append(known, KnownCause{Err: ErrUnknownYard, Text: fmt.Sprintf("%v %q", ErrUnknownYard, err.yard)})
	}
	return Diagnose(err.home, err.cause, known...).Message("an input is invalid or unavailable; run config validate for scoped schema diagnostics")
}

func (err *LoadError) Unwrap() error { return err.cause }

func operationSentinel(err error) (text, next string, ok bool) {
	switch err {
	case domain.ErrPlanStale:
		return err.Error(), "run the command again to review a fresh plan", true
	case context.Canceled:
		return "operation was cancelled", "", true
	case context.DeadlineExceeded:
		return "operation timed out", "run the command again", true
	}
	return "", "", false
}

// addRefusal keeps one copy of each rendered refusal; distinct values that
// render alike would otherwise repeat the same fixed text.
// It reports whether refusal is new.
func (diagnostic *ConfigDiagnostic) addRefusal(refusal string) bool {
	if diagnostic.seenRefusals == nil {
		diagnostic.seenRefusals = make(map[string]bool)
	}
	if diagnostic.seenRefusals[refusal] {
		return false
	}
	diagnostic.seenRefusals[refusal] = true
	diagnostic.Refusals = append(diagnostic.Refusals, refusal)
	return true
}

func (diagnostic *ConfigDiagnostic) addNext(next string) {
	if next == "" {
		return
	}
	if diagnostic.seenNext == nil {
		diagnostic.seenNext = make(map[string]bool)
	}
	if !diagnostic.seenNext[next] {
		diagnostic.seenNext[next] = true
		diagnostic.Next = append(diagnostic.Next, next)
	}
}

// Message joins the refusals; an unclassified cause adds the generic tail.
func (diagnostic ConfigDiagnostic) Message(generic string) string {
	messages := slices.Clone(diagnostic.Refusals)
	if diagnostic.Unclassified || len(messages) == 0 {
		messages = append(messages, generic)
	}
	return strings.Join(messages, "; ")
}
