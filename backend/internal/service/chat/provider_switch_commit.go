package chat

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// providerSwitchSource is what a switch records about the agent it replaces.
type providerSwitchSource struct {
	harness           domain.AgentHarness
	model             string
	autoCompactWindow string
	permissions       ports.PermissionMode
	chatPermissions   ports.PermissionMode
	// recordMarker records a provider_switch timeline activity when the chat
	// already had conversation to hand over. Switching on an untouched chat
	// starts cleanly on the new agent without a "Switched" banner.
	recordMarker bool
	// planMode is the source's Plan mode, kept across a same-agent context reset.
	planMode bool
	// newBinding is the account the target launch resolved; nil keeps the
	// session's existing binding.
	newBinding *domain.ResolvedAgentAccount
}

// hasPriorConversation reports whether a chat session has any prior turns,
// messages, or inherited handoff context to carry across a provider switch.
func (s *Service) hasPriorConversation(
	ctx context.Context,
	conversation domain.ConversationRecord,
	activeBranch domain.ConversationBranch,
	handoffTurns []domain.HandoffTurn,
) (bool, error) {
	if len(handoffTurns) > 0 || strings.TrimSpace(activeBranch.HandoffNote) != "" {
		return true, nil
	}
	if s.reader == nil {
		return conversation.LatestSequence > 0, nil
	}
	rows, err := s.reader.LoadConversationSnapshot(ctx, conversation.ID)
	if err != nil {
		return false, err
	}
	return len(rows.Turns) > 0 || len(rows.Messages) > 0, nil
}

// commitProviderSwitch is the target launch's ControllerReady: it moves the
// session to the target and records the switch marker in one transaction.
func (s *Service) commitProviderSwitch(
	ctx context.Context,
	id domain.SessionID,
	request domain.ProviderSwitchRequest,
	source providerSwitchSource,
) func(StartResult) (ControllerCommit, error) {
	return func(started StartResult) (ControllerCommit, error) {
		// The target's launch wrote its browser credential to the session, and the
		// user may have renamed or pinned it meanwhile, so the row is read again.
		targetRecord, err := s.requireChatSession(ctx, id)
		if err != nil {
			return ControllerCommit{}, err
		}
		targetRecord.Harness = request.TargetHarness
		// The source's native session belongs to the source.
		targetRecord.Metadata.AgentSessionID = ""
		targetRecord.Metadata.NativeTranscriptPath = ""
		targetRecord.Metadata.NativeIdentityObservedAt = time.Time{}
		targetRecord.Activity = domain.Activity{State: domain.ActivityIdle, LastActivityAt: s.now()}
		targetRecord.Metadata.ProviderConversationID = started.ProviderConversationID
		targetRecord.Metadata.ControllerGeneration = started.ControllerGeneration
		targetRecord.Metadata.Model, targetRecord.Metadata.Effort = request.Model, request.Effort
		targetRecord.UpdatedAt = s.now()
		marker := providerSwitchActivityDetail{
			Event: "provider_switch", SourceHarness: source.harness,
			TargetHarness: request.TargetHarness, BranchID: started.ProviderBoundary.ID,
			SourceModel: source.model, TargetModel: request.Model, TargetEffort: request.Effort,
			TargetAutoCompactWindow: source.autoCompactWindow,
			PermissionMode:          source.permissions,
			Silent:                  !source.recordMarker,
			ResumeTurnID:            request.ResumeTurnID,
		}
		if source.chatPermissions != source.permissions {
			marker.ChatPermissionMode = source.chatPermissions
		}
		if request.ResetContext {
			marker.Event = "context_reset"
			marker.Silent = false
		}
		detail, _ := json.Marshal(marker)
		switchActivity := domain.ConversationActivity{
			ID: started.ProviderBoundary.ID + ":provider-switch", Kind: domain.ActivityKindSystem,
			Status:  domain.ActivityStatusCompleted,
			Summary: "Switched provider from " + string(source.harness) + " to " + string(request.TargetHarness),
			Detail:  detail, RequestID: strings.TrimSpace(request.IdempotencyKey),
			ProviderItemID: started.ProviderBoundary.ID + ":provider-switch",
		}
		if request.ResetContext {
			switchActivity.Summary = "New session"
		}
		// The target's settings are saved with the switch, so the source never
		// resumes with them, whether the target fails or the daemon dies first.
		if request.ResetContext {
			started.Conversation.Settings.PlanMode = source.planMode
		}
		if err := s.store.CommitProviderSwitch(ctx, targetRecord, *started.ProviderBoundary, started.ControllerGeneration, started.Conversation.Settings, switchActivity, source.newBinding); err != nil {
			return ControllerCommit{}, err
		}
		committed := started.Conversation
		committed.ActiveBranchID = started.ProviderBoundary.ID
		committed.SessionID = id
		return ControllerCommit{Conversation: committed, ControllerOwner: domain.SessionControllerOwner{
			Harness: request.TargetHarness, Mode: domain.SessionModeChat,
			ProviderConversationID: started.ProviderConversationID,
			ControllerGeneration:   started.ControllerGeneration,
		}}, nil
	}
}
