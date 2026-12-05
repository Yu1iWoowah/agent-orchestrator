package ports

import "context"

type agentAuthDataDirKey struct{}

// AgentAuthDataDir returns the canonical data root when the daemon supplied it.
// Standalone adapter callers may fall back to their existing environment.
func AgentAuthDataDir(ctx context.Context) string {
	dataDir, _ := ctx.Value(agentAuthDataDirKey{}).(string)
	return dataDir
}
