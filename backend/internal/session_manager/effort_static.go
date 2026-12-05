package sessionmanager

import (
	"strings"

	kiroagent "github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/kiro"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// harnessTakesEffort reports whether a harness's launch takes an effort level
// in every mode. Grok takes one only in Chat mode, so it is not listed.
func harnessTakesEffort(harness domain.AgentHarness) bool {
	switch harness {
	case domain.HarnessCodex, domain.HarnessClaudeCode, domain.HarnessCommandCode, domain.HarnessHermes, domain.HarnessKiro:
		return true
	}
	return false
}

func kiroEffortLevelError(harness domain.AgentHarness, effort string) error {
	return errors.Errorf("%w for harness %q: effort %q is not a Kiro level (%s)",
		ports.ErrUnsupportedEffort, harness, effort, strings.Join(kiroagent.EffortLevels, ", "))
}
