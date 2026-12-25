package ownerapi

import (
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
)

const (
	defaultHistoryLimit = 50
	maxHistoryLimit     = 100
	maxHistoryOffset    = 10000
	maxHistoryItems     = 64
	maxHistorySubject   = 256
	maxHistoryValue     = 512
	// A page of whole commits stays below the frame limit; one commit always fits.
	maxHistoryPage = 900 << 10
)

type SyncHistoryParams struct {
	Range   string `json:"range"`
	Offset  int    `json:"offset"`
	Limit   *int   `json:"limit"`
	Refresh bool   `json:"refresh"`
}

func (params SyncHistoryParams) Validate() error {
	invalid := func(message string) error { return &Error{Code: codeInvalidParams, Message: message} }
	switch {
	case !slices.Contains([]string{"history", "outgoing", "incoming"}, params.Range):
		return invalid("range must be history, outgoing or incoming")
	case params.Offset < 0 || params.Offset > maxHistoryOffset:
		return invalid("offset must be from 0 to 10000")
	case params.Limit != nil && (*params.Limit < 1 || *params.Limit > maxHistoryLimit):
		return invalid("limit must be from 1 to 100")
	}
	return nil
}

type SyncHistory struct {
	SchemaVersion int                 `json:"schemaVersion"`
	Registration  string              `json:"registration"`
	Available     bool                `json:"available"`
	Head          string              `json:"head"`
	Upstream      string              `json:"upstream"`
	Ahead         int                 `json:"ahead"`
	Behind        int                 `json:"behind"`
	Fetch         string              `json:"fetch"`
	FetchFailure  string              `json:"fetchFailure,omitempty"`
	LastFetch     string              `json:"lastFetch"`
	Commits       []SyncHistoryCommit `json:"commits"`
	More          bool                `json:"more"`
	Truncated     bool                `json:"truncated"`
}

type SyncHistoryCommit struct {
	ID               string    `json:"id"`
	Time             time.Time `json:"time"`
	Subject          string    `json:"subject"`
	SubjectTruncated bool      `json:"subjectTruncated"`
	// WriterHostID is what the commit states, not proof of who wrote it.
	WriterHostID    string               `json:"writerHostId,omitempty"`
	Paths           []SyncHistoryPath    `json:"paths"`
	PathsOmitted    int                  `json:"pathsOmitted"`
	Settings        []SyncHistorySetting `json:"settings"`
	SettingsOmitted int                  `json:"settingsOmitted"`
}

// SyncHistoryScope says where a change applies; Selected, whether this host reads it.
type SyncHistoryScope struct {
	Scope  string `json:"scope"`
	HostID string `json:"hostId,omitempty"`
	Yard   string `json:"yard,omitempty"`
	Change string `json:"change"`
}

type SyncHistoryPath struct {
	Path string `json:"path"`
	SyncHistoryScope
	Selected bool `json:"selected"`
}

type SyncHistorySetting struct {
	Name string             `json:"name"`
	Kind config.SettingKind `json:"kind"`
	SyncHistoryScope
	Before         *string `json:"before,omitempty"`
	After          *string `json:"after,omitempty"`
	ValueAvailable bool    `json:"valueAvailable"`
	ValueTruncated bool    `json:"valueTruncated,omitempty"`
}

// HostSyncHistory lists the commits of one range with the settings they change.
func (service Service) HostSyncHistory(ctx context.Context, params SyncHistoryParams) (SyncHistory, error) {
	result := SyncHistory{SchemaVersion: 1, Registration: "not-configured", Fetch: "offline-cached", LastFetch: "never", Commits: []SyncHistoryCommit{}}
	failed := &Error{Code: codeHostSyncStatusFailed, Message: "configuration sync metadata is unavailable or invalid"}
	home := service.Loaded.Context.Paths.ConfigHome
	status, err := configsync.ReadStatus(home, service.Environment)
	if err != nil {
		return result, failed
	}
	if params.Refresh {
		result.Fetch = "unavailable"
	}
	record, exists, err := configsync.ReadSourceRecord(home)
	if err != nil {
		result.Registration = "broken"
		return result, nil
	}
	if !exists {
		return result, nil
	}
	result.Registration = "configured"
	checkout := filepath.Clean(record.Checkout)
	state, err := configsync.ReadHistoryState(ctx, checkout)
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		return result, nil
	}
	if params.Refresh {
		fetched := service.FetchGit(ctx, record)
		if fetched.Release != nil {
			defer fetched.Release()
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		result.Fetch, result.FetchFailure = fetched.Result, fetched.Failure
		if fetched.Result == "fresh" {
			checkout, state = fetched.Checkout, fetched.State
		}
	}
	limit := defaultHistoryLimit
	if params.Limit != nil {
		limit = *params.Limit
	}
	files := service.historyFiles()
	page, err := configsync.ReadHistory(ctx, checkout, state, params.Range, params.Offset, limit, slices.Sorted(maps.Keys(files)))
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		return result, &Error{Code: codeHostSyncStatusFailed, Message: "the history of the configuration checkout cannot be read"}
	}
	result.Available, result.Head, result.Upstream = true, state.Head, state.Upstream
	result.Ahead, result.Behind, result.LastFetch = state.Ahead, state.Behind, state.LastFetch
	result.More, result.Truncated = page.More, page.Truncated
	size := 0
	for _, commit := range page.Commits {
		entry := service.historyCommit(commit, status.HostID, files)
		encoded, err := json.Marshal(entry)
		if err != nil {
			return result, err
		}
		if size += len(encoded); size > maxHistoryPage && len(result.Commits) != 0 {
			result.More, result.Truncated = true, true
			break
		}
		result.Commits = append(result.Commits, entry)
	}
	return result, nil
}

// SyncIncoming describes a fast-forward from the head to the upstream: at most
// limit of its commits, newest first, and their combined change on this host.
func (service Service) SyncIncoming(ctx context.Context, checkout string, state configsync.HistoryState, hostID string, limit int) ([]SyncHistoryCommit, SyncHistoryCommit, error) {
	files := service.historyFiles()
	assets := slices.Sorted(maps.Keys(files))
	page, err := configsync.ReadHistory(ctx, checkout, state, "incoming", 0, limit, assets)
	if err != nil {
		return nil, SyncHistoryCommit{}, err
	}
	change, err := configsync.ReadIncomingChange(ctx, checkout, state, assets)
	if err != nil {
		return nil, SyncHistoryCommit{}, err
	}
	change.Files = slices.DeleteFunc(change.Files, func(file configsync.HistoryFile) bool {
		return file.Source.HostID != "" && file.Source.HostID != hostID
	})
	var commits []SyncHistoryCommit
	for _, commit := range page.Commits {
		commits = append(commits, service.historyCommit(commit, hostID, files))
	}
	return commits, service.historyCommit(change, hostID, files), nil
}

// historyFiles names the file setting of each versioned file.
func (service Service) historyFiles() map[string]string {
	files := map[string]string{}
	for _, mapping := range config.SyncableFileMappings(service.Loaded) {
		files[mapping.Relative] = mapping.Name
	}
	return files
}

func (service Service) historyCommit(commit configsync.HistoryCommit, hostID string, files map[string]string) SyncHistoryCommit {
	subject := strings.Map(func(char rune) rune {
		if hiddenRune(char) {
			return -1
		}
		return char
	}, strings.ToValidUTF8(commit.Subject, "\uFFFD"))
	entry := SyncHistoryCommit{ID: commit.ID, Time: commit.Time, WriterHostID: commit.WriterHostID,
		Paths: []SyncHistoryPath{}, Settings: []SyncHistorySetting{}}
	entry.Subject, entry.SubjectTruncated = cutText(subject, maxHistorySubject)
	if commit.SettingsCut {
		entry.SettingsOmitted++
	}
	add := func(setting SyncHistorySetting) {
		if len(entry.Settings) == maxHistoryItems || len(setting.Name) > maxNoteText {
			entry.SettingsOmitted++
			return
		}
		entry.Settings = append(entry.Settings, setting)
	}
	for _, file := range commit.Files {
		scope := SyncHistoryScope{Scope: file.Source.Scope, HostID: file.Source.HostID, Yard: file.Source.Yard, Change: file.Change}
		if !file.Managed || len(entry.Paths) == maxHistoryItems || !publicPath(file.Path) {
			entry.PathsOmitted++
		} else {
			entry.Paths = append(entry.Paths, SyncHistoryPath{Path: file.Path, SyncHistoryScope: scope,
				Selected: scope.HostID == "" || scope.HostID == hostID})
		}
		switch {
		case !file.Managed || scope.Scope == "manifest":
		case file.Source.Asset != "":
			if name, known := files[file.Source.Asset]; known {
				add(SyncHistorySetting{Name: name, Kind: config.SettingFile, SyncHistoryScope: scope})
			}
		default:
			before, beforeErr := historyAssignments(file.Before)
			after, afterErr := historyAssignments(file.After)
			if file.Unread || beforeErr != nil || afterErr != nil {
				entry.SettingsOmitted++
				continue
			}
			names := maps.Clone(before)
			maps.Copy(names, after)
			for _, name := range slices.Sorted(maps.Keys(names)) {
				old, removed := before[name]
				current, present := after[name]
				if removed == present && old == current {
					continue
				}
				scope.Change = "modified"
				if !removed {
					scope.Change = "added"
				} else if !present {
					scope.Change = "deleted"
				}
				setting := SyncHistorySetting{Name: name, Kind: config.SettingScalar, SyncHistoryScope: scope}
				setting.ValueAvailable = (!removed || service.publicHistoryValue(scope.Scope, name, old)) &&
					(!present || service.publicHistoryValue(scope.Scope, name, current))
				if setting.ValueAvailable {
					var oldCut, currentCut bool
					if removed {
						old, oldCut = cutText(old, maxHistoryValue)
						setting.Before = &old
					}
					if present {
						current, currentCut = cutText(current, maxHistoryValue)
						setting.After = &current
					}
					setting.ValueTruncated = oldCut || currentCut
				}
				add(setting)
			}
		}
	}
	return entry
}

// historyAssignments reads settings by their current names; the last one wins, as when loading.
func historyAssignments(content []byte) (map[string]string, error) {
	assignments, err := config.ParsePersistentAssignments("config.env", content)
	values := map[string]string{}
	for _, assignment := range assignments {
		values[config.CanonicalSettingName(assignment.Name)] = assignment.Value
	}
	return values, err
}

// publicHistoryValue applies the rule of settings.list. Old commits were never
// loaded here, so the value must also be valid for a setting this release knows.
func (service Service) publicHistoryValue(scope, name, value string) bool {
	definition, known := service.Loaded.Catalog.LookupSetting(name)
	return known && publicSettingValue(definition, value) && utf8.ValidString(value) &&
		service.Loaded.Catalog.ValidateSetting(config.SettingScope(scope), name, value, false) == nil
}

func cutText(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit], true
}
