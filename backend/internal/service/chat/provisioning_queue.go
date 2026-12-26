package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/errors"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ErrNotProvisioning refuses intake when no controller is starting.
var ErrNotProvisioning = domain.ErrSessionNotProvisioning

// startingIntakeStore accepts input for a session whose controller is being
// started, which the store cannot tell from a session that needs no queue.
type startingIntakeStore interface {
	AppendStartingUserMessage(ctx context.Context, conversationID string, session domain.SessionID, msg domain.ConversationMessage, turnID string, now time.Time) (bool, error)
}

// QueueUserMessage records a turn for a session whose controller does not exist
// yet. It is the opening prompt's delivery path for an asynchronous spawn, and
// the fallback for anything the user types before the agent finishes starting.
func (s *Service) QueueUserMessage(
	ctx context.Context,
	id domain.SessionID,
	msg ports.ChatUserMessage,
) (domain.ConversationTurn, error) {
	record, err := s.requireChatSession(ctx, id)
	if err != nil {
		return domain.ConversationTurn{}, err
	}
	return s.queueWithoutController(ctx, record, msg, false, true)
}

func (s *Service) queueWithoutController(
	ctx context.Context,
	record domain.SessionRecord,
	msg ports.ChatUserMessage,
	behindAccountMove bool,
	asyncDrain bool,
) (domain.ConversationTurn, error) {
	if err := validateReplacementControlMessage(ctx, record.ID, record.Metadata.ControllerGeneration, msg); err != nil {
		return domain.ConversationTurn{}, err
	}
	if msg.ClientPayloadHash == "" {
		var err error
		msg.ClientPayloadHash, err = clientPayloadHash(msg)
		if err != nil {
			return domain.ConversationTurn{}, err
		}
	}
	heldByReplacement := false
	var startToken uint64
	if !record.ProvisionState.IsProvisioning() && record.HibernatedAt == nil {
		startToken = s.startToken(record.ID)
		err := s.replacementWakeFence(ctx, record.ID)
		switch {
		case errors.Is(err, domain.ErrReplacementIntakeFenced):
			heldByReplacement = true
		case err != nil:
			return domain.ConversationTurn{}, err
		case startToken != 0:
			if err := s.awaitStoppedControllerCleanup(ctx, record.ID); err != nil {
				return domain.ConversationTurn{}, err
			}
		case !behindAccountMove:
			return domain.ConversationTurn{}, ErrNotProvisioning
		}
	}
	conversation, err := s.ensureConversation(ctx, record)
	if err != nil {
		return domain.ConversationTurn{}, err
	}

	msg, err = prepareContinuation(ctx, s.store, s.reader, conversation.ID, msg)
	if err != nil {
		return domain.ConversationTurn{}, err
	}

	now := s.now()
	turnID := s.newID()
	deliveryContent, err := queuedDeliveryContent(msg, conversation.ID)
	if err != nil {
		return domain.ConversationTurn{}, err
	}

	// The generation is empty on purpose: no controller has claimed this turn.
	// Drain selects by conversation, so the controller that starts next owns it.
	message := domain.ConversationMessage{
		ID:                  s.newID(),
		Text:                msg.Text,
		Origin:              normalizeOrigin(msg.Origin),
		ClientMessageID:     msg.ClientMessageID,
		ClientPayloadHash:   msg.ClientPayloadHash,
		DeliveryContentJSON: deliveryContent,
		SenderSessionID:     msg.SenderSessionID,
		SenderProjectID:     msg.SenderProjectID,
		SenderDisplayName:   msg.SenderDisplayName,
		AuthoredByUser:      msg.AuthoredByUser,
		SpawnOpeningPrompt:  msg.SpawnOpeningPrompt,
		Continuation:        msg.Continuation,
		InteractionAt:       msg.InteractionAt,
	}
	appendQueued := func(conversationID string) (bool, error) {
		if starting, ok := s.store.(startingIntakeStore); ok && startToken != 0 && !heldByReplacement {
			return starting.AppendStartingUserMessage(ctx, conversationID, record.ID, message, turnID, now)
		}
		return s.store.AppendUserMessage(ctx, conversationID, record.ID, "", message, turnID, now)
	}
	var created bool
	if startToken != 0 && !heldByReplacement {
		gate := s.intakeGate(domain.SessionConversationOwner(record.ID))
		if err := gate.lock(ctx); err != nil {
			return domain.ConversationTurn{}, err
		}
		if s.startToken(record.ID) != startToken {
			gate.unlock()
			return domain.ConversationTurn{}, ErrNotProvisioning
		}
		now = s.now()
		created, err = appendQueued(conversation.ID)
		if created && err == nil {
			s.markStartDrain(record.ID)
		}
		gate.unlock()
	} else {
		created, err = appendQueued(conversation.ID)
	}
	if errors.Is(err, domain.ErrConversationRebound) {
		// An orchestrator's first controller moved its queue to the project
		// conversation after ensureConversation returned the provisioning row
		// (#6523). Queue there, after the prompts it moved.
		conversation, err = s.ensureConversation(ctx, record)
		if err == nil {
			err = validateExcerptReferences(msg.Excerpts, conversation.ID)
		}
		if err == nil && startToken != 0 && !heldByReplacement {
			return domain.ConversationTurn{}, ErrNotProvisioning
		}
		if err == nil {
			created, err = appendQueued(conversation.ID)
		}
	}
	if err != nil {
		return domain.ConversationTurn{}, errors.Errorf("queue message for %s: %w", record.ID, err)
	}
	if !created {
		// Same client message id as an earlier delivery: already queued.
		return domain.ConversationTurn{}, nil
	}
	turn := domain.ConversationTurn{
		ID:                 turnID,
		ConversationID:     conversation.ID,
		HandledBySessionID: record.ID,
		State:              domain.TurnStateQueued,
		RequestedAt:        now,
	}
	// The controller may have appeared after Send read the provisioning row, or
	// after a prior drain found the queue empty. Kicking the same serialized drain
	// here closes both races; NextQueuedTurn still owns ordering.
	if controller, controllerErr := s.Controller(record.ID); !heldByReplacement && controllerErr == nil && controller.State() != ports.ChatControllerStopped && !msg.Parked {
		if asyncDrain {
			controller.triggerDrain()
		} else {
			_ = controller.drainOne(ctx, false) // The message is already accepted; drain logs failures.
		}
	}
	return turn, nil
}

// awaitStoppedControllerCleanup waits for a stopped controller of id to finish
// its exit cleanup. That cleanup settles every queued turn its generation still
// owns, so input accepted for the controller that is starting must land after
// it. The registry drops a controller only once its cleanup has finished.
func (s *Service) awaitStoppedControllerCleanup(ctx context.Context, id domain.SessionID) error {
	s.mu.RLock()
	previous := s.controllers[id]
	s.mu.RUnlock()
	if previous == nil || previous.State() != ports.ChatControllerStopped {
		return nil
	}
	select {
	case <-previous.stopped:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// queuedDeliveryContent preserves structured payloads and bounded references.
func queuedDeliveryContent(msg ports.ChatUserMessage, conversationID string) (string, error) {
	deliveryContent := ""
	if len(msg.Content) > 0 {
		encoded, marshalErr := json.Marshal(msg.Content)
		if marshalErr != nil {
			return "", fmt.Errorf("encode chat delivery content: %w", marshalErr)
		}
		deliveryContent = string(encoded)
	}
	if len(msg.Excerpts) > 0 {
		// The transcript is verified when the controller drains this turn; bound
		// the stored references now so the queue cannot hold oversized payloads.
		if err := validateExcerptReferences(msg.Excerpts, conversationID); err != nil {
			return "", err
		}
		queuedContent := append([]ports.ChatContent(nil), msg.Content...)
		for _, excerpt := range msg.Excerpts {
			// SelectedText keeps the timeline chip and a later retry meaningful;
			// the paired turn is only resolved at drain time.
			queuedContent = append(queuedContent, ports.ChatContent{Type: "excerpt", Excerpt: &ports.ChatExcerptContext{
				Reference: excerpt, SelectedText: strings.TrimSpace(excerpt.Text),
			}})
		}
		encoded, marshalErr := json.Marshal(queuedContent)
		if marshalErr != nil {
			return "", fmt.Errorf("encode queued excerpts: %w", marshalErr)
		}
		deliveryContent = string(encoded)
	}
	return deliveryContent, nil
}

// ensureConversation opens the session's conversation before its controller
// exists. CreateConversation returns the existing row for a session that
// already has one, so this stays correct when Start opens the same
// conversation later. An orchestrator queues in a session-scoped row too, even
// though its controller uses the project conversation: binding that narrative
// here would let a retiring orchestrator's controller drain these prompts and
// would file them before the context boundary Start records. Its first controller
// moves them instead (CreateProjectConversationAdoptingQueue).
func (s *Service) ensureConversation(
	ctx context.Context,
	record domain.SessionRecord,
) (domain.ConversationRecord, error) {
	conversation, err := s.store.ConversationForSession(ctx, record.ID)
	if err == nil {
		return conversation, nil
	}
	if !errors.Is(err, domain.ErrNoConversation) {
		return domain.ConversationRecord{}, errors.Errorf("read conversation for %s: %w", record.ID, err)
	}
	conversation, err = s.store.CreateConversation(
		ctx, s.newID(), domain.ConversationScopeSession, record.ProjectID, record.ID, s.now())
	if err != nil {
		return domain.ConversationRecord{}, errors.Errorf("open conversation for %s: %w", record.ID, err)
	}
	return conversation, nil
}

// DrainQueued dispatches messages saved before the controller started. The
// first goes alone, so a new session's opening prompt reaches the agent as
// written; the rest follow at that turn's end.
func (s *Service) DrainQueued(ctx context.Context, id domain.SessionID) error {
	controller, err := s.Controller(id)
	if err != nil {
		return err
	}
	return controller.drainOne(ctx, false)
}

// ReleaseQueued starts a turn with the messages parked in id's queue: at once
// when the agent is idle, after the wake when it is asleep, and at the running
// turn's end when it is busy.
func (s *Service) ReleaseQueued(ctx context.Context, id domain.SessionID) error {
	record, err := s.requireChatSession(ctx, id)
	if err != nil {
		return err
	}
	if record.HibernatedAt != nil {
		s.startBackgroundWake(id)
		return nil
	}
	return s.drainAll(ctx, id)
}

// drainAll sends everything waiting in the queue as one turn.
func (s *Service) drainAll(ctx context.Context, id domain.SessionID) error {
	controller, err := s.Controller(id)
	if err != nil {
		return err
	}
	return controller.drain(ctx)
}
