package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/Subyard/Subyard/internal/application/settings"
	"github.com/Subyard/Subyard/internal/config"
	"github.com/Subyard/Subyard/internal/configsync"
	"github.com/Subyard/Subyard/internal/domain"
	"github.com/Subyard/Subyard/internal/ownerapi"
)

const (
	// maxReceivedCommits bounds the commits that one plan names.
	maxReceivedCommits = 20
	// maxReceivedValue bounds each value in a plan line.
	maxReceivedValue = 96
)

// configReceivedSteps shows the commits that an edit receives first and the
// settings that they change on this host, described as host.sync.history does.
func (cli *CLI) configReceivedSteps(ctx context.Context, loaded config.Loaded, native *settings.PreparedPush, requests []settings.Request) ([]domain.OperationStep, error) {
	hostID := native.Preview.HostID
	commits, change, err := ownerapi.Service{Loaded: loaded}.SyncIncoming(ctx, native.Repository.Checkout,
		configsync.HistoryState{Head: native.ExpectedHead, Upstream: native.ExpectedRemote}, hostID, maxReceivedCommits)
	if err != nil {
		return nil, fmt.Errorf("read the received commits: %w", err)
	}
	if change.SettingsOmitted != 0 {
		return nil, fmt.Errorf("the received settings cannot be listed completely; run %s config sync pull, then save again", cli.options.Program)
	}
	var steps []domain.OperationStep
	for index, commit := range commits {
		text := "receive commit " + commit.ID[:12]
		if commit.WriterHostID != "" {
			text += " of host " + commit.WriterHostID
		}
		steps = append(steps, configSyncMetadata(fmt.Sprintf("receive.%d", index), "commit "+commit.ID, "not received", "received",
			configStepText(text+": "+commit.Subject, domain.MaxOperationStepTextBytes), true))
	}
	if rest := native.Received - len(commits); rest > 0 {
		steps = append(steps, configSyncMetadata("receive.more", "older upstream commits", "not received", "received", fmt.Sprintf("receive %d more commits", rest), true))
	}
	for index, setting := range change.Settings {
		scope, level := config.SettingScope(setting.Scope), loaded
		place := setting.Name + " in " + setting.Scope + " settings"
		if scope == config.ScopeYard {
			level.Context.YardName = setting.Yard
			place += " of " + setting.Yard
		}
		before, after := "not set", "not set"
		if setting.Change != "added" {
			before = configReceivedValue(setting.Before, "old value, not shown")
		}
		if setting.Change != "deleted" {
			after = configReceivedValue(setting.After, "new value, not shown")
		}
		if before == after { // equal only up to the bound
			before, after = "old value, too long to show", "new value, too long to show"
		}
		id, target := fmt.Sprintf("received-setting.%d", index), "received setting "+place
		if own, replaced := configReplacesReceived(loaded, setting, requests); replaced {
			desired := "not set"
			if own.Action == "set" {
				desired = configReceivedValue(&own.Value, "")
			}
			// This host never had the received value: the step goes from its
			// present value, and changes nothing when that is the own one.
			kept := own.Action == "unset" && setting.Change == "added" ||
				own.Action == "set" && setting.Before != nil && !setting.ValueTruncated && *setting.Before == own.Value
			if !kept && desired == before {
				desired = "your value"
			}
			steps = append(steps, configSyncMetadata(id, target+", received as "+after, before, desired,
				configStepText(fmt.Sprintf("replace the received change of %s (%s -> %s) with yours: %s", place, before, after, desired), domain.MaxOperationStepTextBytes), !kept))
			continue
		}
		steps = append(steps, configSyncMetadata(id, target, before, after, cli.settingsService().WithEffect(
			configStepText(fmt.Sprintf("receive %s: %s -> %s", place, before, after), domain.MaxOperationStepTextBytes), level, []settings.Request{{Name: setting.Name, Scope: scope}}), true))
	}
	return steps, nil
}

// configReplacesReceived finds the own assignment that differs from a received
// change of the same setting.
func configReplacesReceived(loaded config.Loaded, setting ownerapi.SyncHistorySetting, requests []settings.Request) (settings.Request, bool) {
	for _, request := range requests {
		if string(request.Scope) != setting.Scope || config.CanonicalSettingName(request.Name) != setting.Name ||
			request.Scope == config.ScopeYard && setting.Yard != loaded.Context.YardName {
			continue
		}
		if request.Action == "unset" {
			return request, setting.Change != "deleted"
		}
		return request, setting.After == nil || setting.ValueTruncated || *setting.After != request.Value
	}
	return settings.Request{}, false
}

func configReceiveConsequence(native *settings.PreparedPush, requests []settings.Request) string {
	text := "receive " + settings.CommitCount(native.Received)
	if !native.CreatedCommit {
		return text + "; they already contain your change"
	}
	if full := text + ", then save your change: " + settings.GitAuthoringMessage(requests); len(full) <= domain.MaxOperationStepTextBytes {
		return full
	}
	return text + ", then save your change"
}

func configReceivedValue(value *string, hidden string) string {
	if value == nil {
		return hidden
	}
	if len(*value) > maxReceivedValue {
		return strconv.Quote(configStepText(*value, maxReceivedValue)) + "..."
	}
	return strconv.Quote(*value)
}

func configStepText(text string, limit int) string {
	if len(text) > limit {
		text = strings.ToValidUTF8(text[:limit], "")
	}
	return strings.TrimSpace(text)
}
