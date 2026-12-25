package sessionmanager

import (
	"strings"

	kiroagent "github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/kiro"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func kiroEffortLevelError(harness domain.AgentHarness, effort string) error {
	return errors.Errorf("%w for harness %q: effort %q is not a Kiro level (%s)",
		ports.ErrUnsupportedEffort, harness, effort, strings.Join(kiroagent.EffortLevels, ", "))
}
