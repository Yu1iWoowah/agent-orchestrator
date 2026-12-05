package codex

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// settingsPlanDiscoverer is the Codex app-server's read-only settings probe.
// That driver imports this package, so it registers the probe here instead.
var settingsPlanDiscoverer func(ctx context.Context, binary, workdir string, env map[string]string, source, target domain.AgentSettings) (domain.AgentSettingsProviderPlan, error)

// RegisterSettingsPlanDiscoverer installs the app-server settings probe.
func RegisterSettingsPlanDiscoverer(fn func(ctx context.Context, binary, workdir string, env map[string]string, source, target domain.AgentSettings) (domain.AgentSettingsProviderPlan, error)) {
	settingsPlanDiscoverer = fn
}

// PrepareTUIAgentSettings reads config/model metadata from a separate app-server
// connection. No native thread or inference turn is opened by this probe.
func (p *Plugin) PrepareTUIAgentSettings(ctx context.Context, cfg ports.RestoreConfig, source, target domain.AgentSettings) (domain.AgentSettingsProviderPlan, error) {
	binary, err := p.codexBinary(ctx)
	if err != nil {
		return domain.AgentSettingsProviderPlan{}, err
	}
	if settingsPlanDiscoverer == nil {
		return domain.AgentSettingsProviderPlan{}, ports.ErrAgentSettingsCapabilitiesUnavailable
	}
	plan, err := settingsPlanDiscoverer(ctx, binary, cfg.Session.WorkspacePath, cfg.Env, source, target)
	if err != nil {
		return domain.AgentSettingsProviderPlan{}, err
	}
	plan.Protocol = "codex-native-resume"
	plan.ProviderConversationID = cfg.Session.Metadata[ports.MetadataKeyAgentSessionID]
	plan.Permission = string(cfg.Permissions)
	return plan, nil
}
