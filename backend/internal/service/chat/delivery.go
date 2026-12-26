package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type chatDeliveryJournal interface {
	agentSettingsContextReader
	ReserveChatDelivery(context.Context, domain.ChatDeliveryAttempt) (domain.ChatDeliveryAttempt, bool, error)
	UpdateChatDelivery(context.Context, domain.ChatDeliveryAttempt, int64, domain.AgentSettingsOwner) (domain.ChatDeliveryAttempt, error)
	ChatDeliveryAttempt(context.Context, domain.SessionID, string) (domain.ChatDeliveryAttempt, error)
	ChatDeliveryAttemptForTurn(context.Context, domain.SessionID, string) (domain.ChatDeliveryAttempt, error)
	PendingChatDeliveries(context.Context, domain.SessionID) ([]domain.ChatDeliveryAttempt, error)
}

func (c *Controller) deliveryOwner(ctx context.Context, journal chatDeliveryJournal) (domain.SessionAgentSettings, error) {
	current, err := journal.SessionAgentSettings(ctx, c.sessionID)
	if err != nil {
		return current, err
	}
	expected := c.settingsObservationOwner
	if current.IsTerminated || current.OwnerGeneration != expected.ControllerGeneration || current.AccountID != expected.AccountID || current.BranchID != expected.BranchID || current.ProviderConversationID != "" && current.ProviderConversationID != c.ProviderConversationID() {
		return current, ports.ErrAgentSettingsConflict
	}
	return current, nil
}

var errDeliveryPending = errors.New("original delivery is not settled")

// deliveryFirstProgressLimit bounds how long an ACP prompt the host has
// recorded may wait for its first progress event. It stays below the host's
// promptStallTimeout (15 minutes).
const deliveryFirstProgressLimit = 5 * time.Minute

func (c *Controller) reserveDeliveryLocked(ctx context.Context, members []string) (*domain.ChatDeliveryAttempt, bool, error) {
	journal, ok := c.store.(chatDeliveryJournal)
	_, supported := c.conv.(ports.ChatDeliveryObserver)
	if !ok || !supported || c.reviewID != "" {
		return nil, true, nil
	}
	current, err := c.deliveryOwner(ctx, journal)
	if err != nil {
		return nil, false, err
	}
	if err := c.waitForOriginalDelivery(ctx, journal, members); err != nil {
		return nil, false, err
	}
	at := c.now()
	nextCheck := at.Add(30 * time.Second)
	a := domain.ChatDeliveryAttempt{
		NextCheckAt: &nextCheck,
		ID:          uuid.NewString(), SessionID: c.sessionID, ConversationID: c.conversation.ID,
		Owner: ownerForSettings(current), Revision: current.Revision, TurnIDs: members,
		Disposition: domain.ChatDeliveryReserved, CreatedAt: at, UpdatedAt: at, LastProgressAt: at,
	}
	saved, created, err := journal.ReserveChatDelivery(ctx, a)
	if err != nil {
		// A failed call may still have committed. Only this exact stored UUID is
		// eligible for local-not-forwarded retirement; never retire an older turn.
		persisted, lookupErr := journal.ChatDeliveryAttempt(ctx, c.sessionID, a.ID)
		if lookupErr == nil {
			return &persisted, false, err
		}
		if waitErr := c.waitForOriginalDelivery(ctx, journal, members); waitErr != nil {
			return nil, false, waitErr
		}
		return nil, false, err
	}
	if created {
		c.startDeliveryMonitor(nil)
	}
	return &saved, created, err
}

func (c *Controller) waitForOriginalDelivery(ctx context.Context, journal chatDeliveryJournal, members []string) error {
	for _, id := range members {
		original, lookupErr := journal.ChatDeliveryAttemptForTurn(ctx, c.sessionID, id)
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			return lookupErr
		}
		if lookupErr == nil && original.Disposition != domain.ChatDeliveryNotSent {
			if !original.ExecutionSettled {
				c.mu.Lock()
				c.pendingDeliveryID = original.ID
				c.mu.Unlock()
				c.startDeliveryMonitor(nil)
			}
			// Acceptance never authorizes another execution of the same input,
			// even if its terminal transcript projection has not caught up yet.
			return errDeliveryPending
		}
	}
	return nil
}

func (c *Controller) bindDeliveryPrepared(ctx context.Context, attemptID, prepared string) (domain.ChatDeliveryAttempt, error) {
	c.deliveryReceiptMu.Lock()
	defer c.deliveryReceiptMu.Unlock()

	journal, ok := c.store.(chatDeliveryJournal)
	if !ok {
		return domain.ChatDeliveryAttempt{}, ports.ErrChatDeliveryUnverified
	}
	a, err := journal.ChatDeliveryAttempt(ctx, c.sessionID, attemptID)
	if err != nil {
		return a, err
	}
	current, err := c.deliveryOwner(ctx, journal)
	if err != nil {
		return a, err
	}
	a.Version++
	a.PreparedTurnID, a.UpdatedAt = prepared, laterChatTime(c.now(), a.UpdatedAt)
	return journal.UpdateChatDelivery(ctx, a, a.Version-1, ownerForSettings(current))
}

func (c *Controller) recordDeliveryReceipt(ctx context.Context, r domain.ChatDeliveryReceipt) (domain.ChatDeliveryAttempt, error) {
	// Unknown settlement requires a correlated host lookup.
	if r.Disposition == domain.ChatDeliveryUnknown && r.ExecutionSettled {
		return domain.ChatDeliveryAttempt{}, ports.ErrChatDeliveryUnverified
	}
	return c.commitDeliveryReceipt(ctx, r)
}

// A native completion must not disappear when a read-only monitor commits the
// same row first. Each retry requalifies the owner and the exact receipt keys.
func (c *Controller) commitDeliveryReceipt(ctx context.Context, r domain.ChatDeliveryReceipt) (domain.ChatDeliveryAttempt, error) {
	c.deliveryReceiptMu.Lock()
	defer c.deliveryReceiptMu.Unlock()
	var saved domain.ChatDeliveryAttempt
	var err error
	for retry := 0; retry < 3; retry++ {
		saved, err = c.recordDeliveryReceiptOnce(ctx, r)
		if !errors.Is(err, ports.ErrAgentSettingsConflict) || ctx.Err() != nil {
			return saved, err
		}
	}
	return saved, err
}

func (c *Controller) recordDeliveryReceiptOnce(ctx context.Context, r domain.ChatDeliveryReceipt) (domain.ChatDeliveryAttempt, error) {
	journal, ok := c.store.(chatDeliveryJournal)
	if !ok || r.Validate() != nil {
		return domain.ChatDeliveryAttempt{}, ports.ErrChatDeliveryUnverified
	}
	current, err := c.deliveryOwner(ctx, journal)
	if err != nil {
		return domain.ChatDeliveryAttempt{}, err
	}
	a, err := journal.ChatDeliveryAttempt(ctx, c.sessionID, r.AttemptID)
	if err != nil {
		return a, err
	}
	if !a.Accepts(r) {
		return a, ports.ErrChatDeliveryUnverified
	}
	if a.ExecutionSettled && unsettledAcceptanceReceipt(a) {
		return a, nil
	}
	// A legacy settlement is final unless the host proves acceptance; a later
	// incomplete receipt must not rewrite it or drop its daemon marker.
	if a.ExecutionSettled && a.Disposition == domain.ChatDeliveryUnknown && r.Disposition != domain.ChatDeliveryAccepted {
		return a, nil
	}
	if a.ExecutionSettled && r.ExecutionSettled && r.Disposition == domain.ChatDeliveryAccepted && a.AttentionID == "" && a.BlockedSince == nil && a.ErrorCode == "" {
		return a, nil
	}
	previous := a.Receipt
	advanced := previous == nil || r.ProgressSequence > previous.ProgressSequence || r.ObservedAt.After(previous.ObservedAt)
	if previous != nil && r.ProgressSequence < previous.ProgressSequence {
		return a, nil
	}
	r.ExecutionSettled = r.ExecutionSettled || a.ExecutionSettled
	a.Version++
	a.UpdatedAt, a.Disposition, a.Receipt = laterChatTime(c.now(), a.UpdatedAt), r.Disposition, &r
	if r.Disposition == domain.ChatDeliveryAccepted {
		a.EvidenceLevel = 2
	}
	// Native progress is not acceptance. Keep the event's time rather than
	// turning a late query into fresh activity. Future times cannot extend it.
	nativeProgress := r.ProviderEpoch != "" && r.ProviderRequestID != "" && r.Progress != "" && r.ProgressSequence > 0
	progressAdvanced := advanced && (r.Disposition == domain.ChatDeliveryAccepted || nativeProgress)
	nativeWaiting := nativeProgress && (r.Progress == "approval" || r.Progress == "tool") && !r.ExecutionSettled
	if progressAdvanced {
		progressAt := r.ObservedAt
		if progressAt.After(c.now()) {
			progressAt = c.now()
		}
		a.LastProgressAt = laterChatTime(progressAt, a.LastProgressAt)
	}
	if progressAdvanced || nativeWaiting {
		if a.BlockedSince != nil && !r.ExecutionSettled {
			a.AttentionID = ""
		}
		a.BlockedSince, a.ErrorCode = nil, ""
	}
	if !r.ExecutionSettled {
		nextCheck := a.LastProgressAt.Add(30 * time.Second)
		if nativeWaiting || nativeProgress && a.BlockedSince == nil && !nextCheck.After(c.now()) {
			// The host still owns this exact native approval/tool, or a started
			// execution whose silence alone is no evidence. Recheck it without
			// changing when its last event actually happened.
			nextCheck = c.now().Add(30 * time.Second)
		}
		// An ACP prompt answers only when its turn ends, so the host's record of
		// this prompt before any progress event is not a stall yet. Recheck until
		// the first-event limit, counted from creation, then block as before.
		_, deferredStart := c.conv.(ports.ChatDeferredTurnStarter)
		awaitingFirstEvent := deferredStart && r.Disposition == domain.ChatDeliveryUnknown && r.ProviderEpoch != "" &&
			r.ProviderRequestID != "" && r.ProgressSequence == 0 && a.BlockedSince == nil
		if limit := a.CreatedAt.Add(deliveryFirstProgressLimit); awaitingFirstEvent && !nextCheck.After(c.now()) && limit.After(c.now()) {
			nextCheck = c.now().Add(30 * time.Second)
			if nextCheck.After(limit) {
				nextCheck = limit
			}
		}
		a.NextCheckAt = &nextCheck
	}

	a.ExecutionSettled = a.ExecutionSettled || r.ExecutionSettled
	if a.ExecutionSettled || r.Disposition == domain.ChatDeliveryNotSent {
		a.NextCheckAt, a.BlockedSince, a.ErrorCode = nil, nil, ""
	}
	saved, err := journal.UpdateChatDelivery(ctx, a, a.Version-1, ownerForSettings(current))
	if err == nil {
		if saved.ExecutionSettled && r.ProviderEpoch != "" {
			if acknowledger, ok := c.conv.(ports.ChatDeliveryAcknowledger); ok {
				ackCtx, cancel := c.deadlineContext(ctx, 5*time.Second)
				ackErr := acknowledger.AcknowledgeDeliveryAttempt(ackCtx, deliveryLookup(saved))
				cancel()
				if ackErr != nil {
					c.queueDeliveryAck(saved)
					c.log.Warn("settled delivery evidence retained by host; retry scheduled", "session", c.sessionID, "attempt", saved.ID)
				} else {
					c.mu.Lock()
					delete(c.deliveryAcks, saved.ID)
					c.mu.Unlock()
				}
			}
		}
		if saved.ExecutionSettled || saved.Disposition == domain.ChatDeliveryNotSent {
			c.releasePendingDelivery(a.ID)
		}
		c.wakeDeliveryMonitor(false)
	}
	return saved, err
}

// deliveryHoldUnverified stands in for an attempt ID while the journal could not
// say whether a stalled prompt left its delivery unsettled. The delivery monitor
// resolves it on its next successful read.
const deliveryHoldUnverified = "\x00unverified"

// holdForUnsettledDelivery keeps queued work behind a prompt whose execution
// the journal has not settled, as if it were the original of the next send.
// Settlement releases it through releasePendingDelivery. An unreadable journal
// holds too: unknown execution is never evidence that sending again is safe.
func (c *Controller) holdForUnsettledDelivery(ctx context.Context, preparedTurn string) bool {
	journal, ok := c.store.(chatDeliveryJournal)
	if _, supported := c.conv.(ports.ChatDeliveryObserver); !ok || !supported || c.reviewID != "" {
		return false
	}
	held, _ := c.installDeliveryHold(ctx, journal, preparedTurn)
	if held {
		c.startDeliveryMonitor(nil)
		c.wakeDeliveryMonitor(true)
	}
	return held
}

// installDeliveryHold reads the unsettled attempts and installs the hold under
// deliveryReceiptMu, which every settlement holds while it releases the pending
// ID: a settlement either lands before the read and drops out of it, or after
// the install and finds the ID it must release. A failed read still holds, and
// is returned so the caller can schedule another read.
func (c *Controller) installDeliveryHold(ctx context.Context, journal chatDeliveryJournal, preparedTurn string) (bool, error) {
	c.deliveryReceiptMu.Lock()
	defer c.deliveryReceiptMu.Unlock()
	attempts, err := journal.PendingChatDeliveries(ctx, c.sessionID)
	id := deliveryHoldUnverified
	if err == nil {
		id = ""
		epoch := c.acpDeliveryEpoch()
		for _, a := range attempts {
			if a.ConversationID != c.conversation.ID || a.Owner.BranchID != c.conversation.ActiveBranchID {
				continue
			}
			savedEpoch := deliveryLookup(a).ProviderEpoch
			if preparedTurn != "" && a.PreparedTurnID != preparedTurn ||
				epoch != "" && savedEpoch != "" && savedEpoch != epoch {
				continue
			}
			id = a.ID
			break
		}
		if id == "" {
			return false, nil
		}
	}
	c.mu.Lock()
	if c.pendingDeliveryID == "" || c.pendingDeliveryID == deliveryHoldUnverified {
		c.pendingDeliveryID = id
		if id == deliveryHoldUnverified {
			c.pendingDeliveryPreparedTurn = preparedTurn
		} else {
			c.pendingDeliveryPreparedTurn = ""
		}
	}
	c.mu.Unlock()
	return true, err
}

// resolveUnverifiedDeliveryHold replaces the placeholder once the journal reads
// again: with the unsettled attempt to wait for, or by releasing the queue. It
// reports a failed read, which leaves the placeholder for the next sweep.
func (c *Controller) resolveUnverifiedDeliveryHold(ctx context.Context, journal chatDeliveryJournal) bool {
	c.mu.Lock()
	unverified := c.pendingDeliveryID == deliveryHoldUnverified
	preparedTurn := c.pendingDeliveryPreparedTurn
	c.mu.Unlock()
	if !unverified {
		return true
	}
	held, err := c.installDeliveryHold(ctx, journal, preparedTurn)
	if err != nil {
		return false
	}
	if !held {
		c.releasePendingDelivery(deliveryHoldUnverified)
	}
	return true
}

func (c *Controller) acpDeliveryEpoch() string {
	_, deferred := c.conv.(ports.ChatDeferredTurnStarter)
	reporter, ok := c.conv.(ports.ChatDeliveryEpochReporter)
	if !deferred || !ok {
		return ""
	}
	return reporter.OutboundProviderEpoch()
}

// Reconnect can deduplicate an already projected completion. Recover its hold
// using the last AO dispatch, or report that its settled receipt can wake the queue.
// Hand an unreadable receipt lookup to the monitor with the same turn identity.
func (c *Controller) restoreACPDeliveryHold(ctx context.Context, turns []domain.ConversationTurn) (bool, *domain.ConversationTurn) {
	journal, ok := c.store.(chatDeliveryJournal)
	epoch := c.acpDeliveryEpoch()
	if !ok || c.reviewID != "" || epoch == "" {
		return false, nil
	}
	var last *domain.ConversationTurn
	for i := range turns {
		turn := &turns[i]
		if turn.HandledBySessionID != c.sessionID || turn.BranchID != c.conversation.ActiveBranchID ||
			turn.AgentSettings == nil || turn.ProviderTurnID == "" || turn.StartedAt == nil || turn.RolledBackAt != nil {
			continue
		}
		if last == nil || !turn.StartedAt.Before(*last.StartedAt) {
			last = turn
		}
	}
	if last == nil {
		return false, nil
	}
	stalls, _ := c.conv.(interface{ IsArchivedPromptStall(string) bool })
	if last.State == domain.TurnStateCompleted ||
		last.State == domain.TurnStateFailed && stalls != nil && stalls.IsArchivedPromptStall(last.ErrorMessage) {
		if held, _ := c.installDeliveryHold(ctx, journal, last.ProviderTurnID); !held {
			settled, err := c.hasSettledACPDelivery(ctx, journal, last)
			if err != nil {
				retryTurn := *last
				return false, &retryTurn
			}
			return settled, nil
		}
	}
	return false, nil
}

func (c *Controller) hasSettledACPDelivery(ctx context.Context, journal chatDeliveryJournal, turn *domain.ConversationTurn) (bool, error) {
	a, err := journal.ChatDeliveryAttemptForTurn(ctx, c.sessionID, turn.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && a.PreparedTurnID == turn.ProviderTurnID && a.Receipt != nil &&
		a.Receipt.ExecutionSettled && a.Receipt.ProviderEpoch == c.acpDeliveryEpoch(), err
}

// releasePendingDelivery resumes queued work held behind a now-settled original.
func (c *Controller) releasePendingDelivery(id string) {
	c.mu.Lock()
	resumed := c.pendingDeliveryID == id
	if resumed {
		c.pendingDeliveryID = ""
		c.pendingDeliveryPreparedTurn = ""
	}
	c.mu.Unlock()
	if resumed && !c.outboundQuiescing() {
		c.queueSettingsRecheck()
	}
}

// ACK only follows a durable terminal receipt. Failure retains a bounded retry
// queue; evicting a retry is safe because the host also reclaims settled cache.
func (c *Controller) queueDeliveryAck(a domain.ChatDeliveryAttempt) {
	c.mu.Lock()
	if c.deliveryAcks == nil {
		c.deliveryAcks = make(map[string]ports.ChatDeliveryLookup)
	}
	if len(c.deliveryAcks) >= 4096 {
		for id := range c.deliveryAcks {
			delete(c.deliveryAcks, id)
			break
		}
	}
	c.deliveryAcks[a.ID] = deliveryLookup(a)
	if c.deliveryAckRetryAt.IsZero() {
		c.deliveryAckRetryAt = c.now().Add(5 * time.Second)
	}
	c.mu.Unlock()
	c.startDeliveryMonitor(nil)
}

func (c *Controller) retryDeliveryAcks() time.Time {
	c.mu.Lock()
	if len(c.deliveryAcks) == 0 {
		c.deliveryAckRetryAt = time.Time{}
		c.mu.Unlock()
		return time.Time{}
	}
	due := c.deliveryAckRetryAt
	if due.After(c.now()) {
		c.mu.Unlock()
		return due
	}
	pending := make([]ports.ChatDeliveryLookup, 0, len(c.deliveryAcks))
	for _, key := range c.deliveryAcks {
		pending = append(pending, key)
	}
	c.mu.Unlock()
	acknowledger, ok := c.conv.(ports.ChatDeliveryAcknowledger)
	if !ok {
		return time.Time{}
	}
	ctx, cancel := c.deadlineContext(context.Background(), 5*time.Second)
	defer cancel()
	for _, key := range pending {
		if ctx.Err() != nil || c.deliveryMonitorStopping() {
			break
		}
		err := acknowledger.AcknowledgeDeliveryAttempt(ctx, key)
		if err != nil {
			break
		}
		c.mu.Lock()
		delete(c.deliveryAcks, key.AttemptID)
		c.mu.Unlock()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.deliveryAcks) == 0 {
		c.deliveryAckRetryAt = time.Time{}
	} else {
		c.deliveryAckRetryAt = c.now().Add(5 * time.Second)
	}
	return c.deliveryAckRetryAt
}

func deliveryLookup(a domain.ChatDeliveryAttempt) ports.ChatDeliveryLookup {
	lookup := ports.ChatDeliveryLookup{AttemptID: a.ID, PreparedTurnID: a.PreparedTurnID}
	if a.Receipt != nil {
		lookup.ProviderEpoch = a.Receipt.ProviderEpoch
		lookup.ProviderRequestID = a.Receipt.ProviderRequestID
	}
	return lookup
}

func (c *Controller) recordLocalNotForwarded(ctx context.Context, a *domain.ChatDeliveryAttempt, prepared string) error {
	if a == nil {
		return nil
	}
	_, err := c.recordDeliveryReceipt(ctx, domain.ChatDeliveryReceipt{AttemptID: a.ID, ProviderTurnID: prepared, ProviderRequestID: "local:" + a.ID, Disposition: domain.ChatDeliveryNotSent, Source: "local_not_forwarded", Complete: true, ObservedAt: c.now()})
	return err
}

func (c *Controller) queryDelivery(ctx context.Context, a domain.ChatDeliveryAttempt) (domain.ChatDeliveryAttempt, error) {
	observer, ok := c.conv.(ports.ChatDeliveryObserver)
	if !ok {
		return a, ports.ErrChatDeliveryUnverified
	}
	queryCtx, cancel := c.deadlineContext(ctx, 10*time.Second)
	defer cancel()
	key := deliveryLookup(a)
	if key.ProviderEpoch == "" {
		key.ProviderEpoch = c.acpDeliveryEpoch()
	}
	if c.deliveryMonitorStopping() {
		return a, context.Canceled
	}
	receipt, err := observer.QueryDeliveryAttempt(queryCtx, key)
	if err != nil {
		if errors.Is(context.Cause(queryCtx), context.DeadlineExceeded) {
			return a, errors.Join(ports.ErrChatDeliveryUnverified, context.DeadlineExceeded)
		}
		if errors.Is(err, ports.ErrChatDeliveryDenied) {
			return a, ports.ErrChatDeliveryDenied
		}
		return a, ports.ErrChatDeliveryUnverified
	}
	filled, err := c.fillDeliveryLookup(&key, receipt)
	if err != nil {
		return a, err
	}
	if filled {
		if c.deliveryMonitorStopping() {
			return a, context.Canceled
		}
		receipt, err = observer.QueryDeliveryAttempt(queryCtx, key)
		if err != nil {
			return a, ports.ErrChatDeliveryUnverified
		}
	}
	return c.commitDeliveryLookupReceipt(ctx, key, receipt)
}

// After a daemon disconnect, only the attached host can supply missing native
// keys for an exact second lookup of a settled unknown receipt.
func (c *Controller) fillDeliveryLookup(key *ports.ChatDeliveryLookup, receipt domain.ChatDeliveryReceipt) (bool, error) {
	if receipt.Disposition != domain.ChatDeliveryUnknown || !receipt.ExecutionSettled ||
		(key.ProviderEpoch != "" && key.ProviderRequestID != "") {
		return false, nil
	}
	reporter, ok := c.conv.(ports.ChatDeliveryEpochReporter)
	if !ok || receipt.AttemptID != key.AttemptID ||
		receipt.ProviderEpoch == "" || receipt.ProviderEpoch != reporter.OutboundProviderEpoch() ||
		receipt.ProviderRequestID == "" ||
		key.ProviderEpoch != "" && key.ProviderEpoch != receipt.ProviderEpoch ||
		key.ProviderRequestID != "" && key.ProviderRequestID != receipt.ProviderRequestID {
		return false, ports.ErrChatDeliveryUnverified
	}
	key.ProviderEpoch, key.ProviderRequestID = receipt.ProviderEpoch, receipt.ProviderRequestID
	return true, nil
}

func (c *Controller) commitDeliveryLookupReceipt(ctx context.Context, key ports.ChatDeliveryLookup, receipt domain.ChatDeliveryReceipt) (domain.ChatDeliveryAttempt, error) {
	if receipt.AttemptID != key.AttemptID ||
		key.ProviderEpoch != "" && key.ProviderEpoch != receipt.ProviderEpoch ||
		key.ProviderRequestID != "" && key.ProviderRequestID != receipt.ProviderRequestID ||
		receipt.Disposition == domain.ChatDeliveryUnknown && receipt.ExecutionSettled &&
			(key.ProviderEpoch == "" || key.ProviderRequestID == "") {
		return domain.ChatDeliveryAttempt{}, ports.ErrChatDeliveryUnverified
	}
	return c.commitDeliveryReceipt(ctx, receipt)
}

type deliveryAttentionBlocker interface {
	BlockChatDeliveryWithAttention(context.Context, domain.ChatDeliveryAttempt, int64, domain.AgentSettingsOwner, domain.AttentionQuestionCreate, time.Time) (domain.ChatDeliveryAttempt, error)
}

type deliveryAttentionWriter interface {
	CreateAttentionQuestion(context.Context, domain.AttentionQuestionCreate, time.Time) (domain.AttentionQuestionRecord, bool, error)
}

func (c *Controller) blockDelivery(ctx context.Context, a domain.ChatDeliveryAttempt, cause error) error {
	c.deliveryReceiptMu.Lock()
	defer c.deliveryReceiptMu.Unlock()
	journal, ok := c.store.(chatDeliveryJournal)
	if !ok {
		return ports.ErrChatDeliveryUnverified
	}
	current, err := c.deliveryOwner(ctx, journal)
	if err != nil {
		return err
	}
	a, err = journal.ChatDeliveryAttempt(ctx, c.sessionID, a.ID)
	if err != nil || a.ExecutionSettled || a.Disposition == domain.ChatDeliveryNotSent {
		return err
	}
	if a.Disposition == domain.ChatDeliveryReserved {
		r := domain.ChatDeliveryReceipt{AttemptID: a.ID, Disposition: domain.ChatDeliveryUnknown, Source: "incomplete", ObservedAt: c.now()}
		if a.Receipt != nil {
			r.ProviderEpoch, r.ProviderRequestID, r.ProviderTurnID = a.Receipt.ProviderEpoch, a.Receipt.ProviderRequestID, a.Receipt.ProviderTurnID
		}
		a.Receipt, a.Disposition = &r, domain.ChatDeliveryUnknown
	}
	if a.BlockedSince == nil {
		at := c.now()
		a.BlockedSince = &at
	}
	a.NextCheckAt = nil
	a.ErrorCode = "CHAT_EXECUTION_STATE_UNVERIFIED"
	if errors.Is(cause, context.DeadlineExceeded) {
		a.ErrorCode = "CHAT_DELIVERY_QUERY_TIMEOUT"
	}
	a.Version++
	a.UpdatedAt = c.now()
	blocker, ok := c.store.(deliveryAttentionBlocker)
	if !ok || a.AttentionID != "" {
		_, err = journal.UpdateChatDelivery(ctx, a, a.Version-1, ownerForSettings(current))
		return err
	}
	payload, err := json.Marshal(domain.AttentionQuestionPayload{SchemaVersion: 1,
		Title: "訊息執行狀態待確認", Explanation: "輸入與原執行紀錄已保留。尚未取得足夠證據，AO 不會自動重送；請檢查原執行或等待連線恢復。",
		Questions: []domain.AttentionPrompt{{Key: "execution", Header: "執行待確認", Question: "此輸入仍保留，請確認你已看到執行狀態待確認的提示。", Options: []domain.AttentionQuestionOption{
			{ID: "inspect", Label: "我會檢查原執行", Description: "保留原紀錄，不建立新的執行。", Recommended: true},
			{ID: "keep", Label: "保持保留", Description: "等待原執行的證據或連線恢復，不自動重送。"},
		}}},
	})
	if err != nil {
		return err
	}
	// The prompt and its attempt link commit together: an answer can never
	// reach an unlinked delivery prompt and be sent to the agent.
	prompt := domain.AttentionQuestionCreate{ID: uuid.NewString(), OriginSessionID: c.sessionID, ClientKey: "delivery-" + a.ID + "-" + strconv.FormatInt(a.BlockedSince.UnixNano(), 36), Audience: "user", Kind: domain.AttentionQuestionKindQuestion, Payload: payload}
	_, err = blocker.BlockChatDeliveryWithAttention(ctx, a, a.Version-1, ownerForSettings(current), prompt, c.now())
	return err
}

// settleLegacyDelivery ends an attempt left by a host without delivery
// receipts (user decision u1-delivery-unknown-1 v2, dlv-d6-write-1). It needs
// all three facts: no epoch or request ID, the host answered without a record,
// and every member turn completed. The outcome stays unknown and is never
// replayed; only a daemon-written incomplete receipt may carry the settlement.
func (c *Controller) settleLegacyDelivery(ctx context.Context, a domain.ChatDeliveryAttempt) (bool, error) {
	c.deliveryReceiptMu.Lock()
	defer c.deliveryReceiptMu.Unlock()
	journal, ok := c.store.(chatDeliveryJournal)
	if !ok {
		return false, ports.ErrChatDeliveryUnverified
	}
	current, err := c.deliveryOwner(ctx, journal)
	if err != nil {
		return false, err
	}
	a, err = journal.ChatDeliveryAttempt(ctx, c.sessionID, a.ID)
	if err != nil || a.ExecutionSettled || a.Disposition != domain.ChatDeliveryUnknown && a.Disposition != domain.ChatDeliveryReserved {
		return false, err
	}
	r := domain.ChatDeliveryReceipt{AttemptID: a.ID, Disposition: domain.ChatDeliveryUnknown, Source: "incomplete", ExecutionSettled: true, ObservedAt: c.now()}
	if a.Receipt != nil {
		if a.Receipt.ProviderEpoch != "" || a.Receipt.ProviderRequestID != "" {
			return false, nil
		}
		r.ProviderTurnID = a.Receipt.ProviderTurnID
	}
	for _, id := range a.TurnIDs {
		turn, err := c.store.TurnByID(ctx, id)
		if err != nil {
			return false, err
		}
		if turn.State != domain.TurnStateCompleted {
			return false, nil
		}
	}
	a.Version++
	a.UpdatedAt = laterChatTime(c.now(), a.UpdatedAt)
	a.Disposition, a.Receipt, a.ExecutionSettled, a.EvidenceLevel = domain.ChatDeliveryUnknown, &r, true, 0
	a.NextCheckAt, a.BlockedSince, a.ErrorCode = nil, nil, "CHAT_DELIVERY_LEGACY_SETTLED"
	if _, err := journal.UpdateChatDelivery(ctx, a, a.Version-1, ownerForSettings(current)); err != nil {
		return false, err
	}
	c.releasePendingDelivery(a.ID)
	return true, nil
}

// goneHostEpoch reports whether the attempt's receipt names a provider host
// from an earlier boot. A different attached epoch alone only proves the old
// host process is gone: in the same boot a killed host's provider runs in its
// own process group and may still be changing the workspace, so that stays
// unconfirmed here. The adapter sweep uses the saved process scope instead.
func (c *Controller) goneHostEpoch(a domain.ChatDeliveryAttempt) bool {
	reporter, ok := c.conv.(ports.ChatDeliveryEpochReporter)
	judge, judged := c.conv.(ports.ChatDeliveryEpochJudge)
	if !ok || !judged || a.Receipt == nil || a.Receipt.ProviderEpoch == "" {
		return false
	}
	current := reporter.OutboundProviderEpoch()
	return current != "" && a.Receipt.ProviderEpoch != current && judge.DeliveryEpochFromPreviousBoot(a.Receipt.ProviderEpoch)
}

// settleGoneHostDelivery ends an attempt whose original host ran in an earlier
// boot (user decision sdr-total-review-1 q1=b). No host can ever answer for it,
// and no execution can still run. Like legacy settlement it writes the daemon's
// incomplete receipt, never a provider one; the input is never replayed. The
// error code tells a completed turn from one the host loss interrupted. Only
// Unknown and reserved attempts use the existing incomplete settlement.
// Known Codex acceptance takes the local-only path to preserve its receipt.
func (c *Controller) settleGoneHostDelivery(ctx context.Context, a domain.ChatDeliveryAttempt) (bool, error) {
	if a.Disposition == domain.ChatDeliveryAccepted {
		return c.settlePreviousBootAcceptance(ctx, a)
	}
	if !c.goneHostEpoch(a) {
		return false, nil
	}
	c.deliveryReceiptMu.Lock()
	defer c.deliveryReceiptMu.Unlock()
	journal, ok := c.store.(interruptedDeliveryStore)
	if !ok {
		return false, ports.ErrChatDeliveryUnverified
	}
	if _, err := c.deliveryOwner(ctx, journal); err != nil {
		return false, err
	}
	a, err := journal.ChatDeliveryAttempt(ctx, c.sessionID, a.ID)
	if err != nil || a.ExecutionSettled || a.Disposition != domain.ChatDeliveryUnknown && a.Disposition != domain.ChatDeliveryReserved || !c.goneHostEpoch(a) {
		return false, err
	}
	if err := journal.SettleInterruptedUnknownDelivery(ctx, a, laterChatTime(c.now(), a.UpdatedAt)); err != nil {
		return false, err
	}
	c.releaseInterruptedDeliveryHold(ctx, a)
	return true, nil
}

func (c *Controller) startDeliveryMonitor(retryTurn *domain.ConversationTurn) {
	if _, ok := c.conv.(ports.ChatDeliveryObserver); !ok || c.reviewID != "" {
		return
	}
	if _, ok := c.store.(chatDeliveryJournal); !ok || c.reviewID != "" {
		return
	}
	c.mu.Lock()
	if c.deliveryMonitorStarted {
		wake := c.deliveryWake
		c.mu.Unlock()
		select {
		case wake <- struct{}{}:
		default:
		}
		return
	}
	c.deliveryMonitorStarted = true
	c.deliveryImmediate = false
	c.deliveryWake = make(chan struct{}, 1)
	c.deliveryMonitor.Go(func() { c.monitorDeliveries(retryTurn) })
	c.mu.Unlock()
}

func (c *Controller) deliveryMonitorStopping() bool {
	select {
	case <-c.deliveryMonitorStop:
		return true
	default:
		return false
	}
}

func (c *Controller) wakeDeliveryMonitor(immediate bool) {
	c.mu.Lock()
	c.deliveryImmediate = c.deliveryImmediate || immediate
	wake := c.deliveryWake
	c.mu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func (c *Controller) monitorDeliveries(retryTurn *domain.ConversationTurn) {
	journal, ok := c.store.(chatDeliveryJournal)
	if !ok {
		return
	}
	firstSweep := true
	journalReadFailed := false
	resumeSettledQueue := false
	for {
		c.mu.Lock()
		force, paused := c.deliveryImmediate, c.deliveryQuiescing
		c.deliveryImmediate = false
		wake := c.deliveryWake
		c.mu.Unlock()
		var timer <-chan time.Time
		if !paused {
			c.deliveryCheckMu.Lock()
			if c.outboundQuiescing() {
				c.deliveryCheckMu.Unlock()
				continue
			}
			if c.deliveryMonitorStopping() {
				c.deliveryCheckMu.Unlock()
				return
			}
			if resumeSettledQueue {
				c.queueSettingsRecheck()
				resumeSettledQueue = false
			}
			ctx, cancel := c.deadlineContext(context.Background(), 10*time.Second)
			attempts, err := journal.PendingChatDeliveries(ctx, c.sessionID)
			cancel()
			if c.deliveryMonitorStopping() {
				c.deliveryCheckMu.Unlock()
				return
			}
			var earliest time.Time
			if err != nil {
				if !journalReadFailed {
					logDeliveryJournalFailure(c.log, c.sessionID, "", err)
				}
				earliest = c.now().Add(30 * time.Second)
			} else {
				resolveCtx, resolveCancel := c.deadlineContext(context.Background(), 10*time.Second)
				holdResolved := c.resolveUnverifiedDeliveryHold(resolveCtx, journal)
				if retryTurn != nil {
					settled, err := c.hasSettledACPDelivery(resolveCtx, journal, retryTurn)
					if err == nil {
						retryTurn = nil
						if settled && !c.deliveryMonitorStopping() {
							if c.outboundQuiescing() {
								// The unpause wake can use this proof without rereading the receipt.
								resumeSettledQueue = true
							} else {
								c.queueSettingsRecheck()
							}
						}
					}
				}
				if !holdResolved || retryTurn != nil {
					// Nothing else may be due to wake the monitor; retry the read.
					earliest = c.now().Add(30 * time.Second)
				}
				resolveCancel()
				for _, a := range attempts {
					if c.deliveryMonitorStopping() {
						break
					}
					due := a.LastProgressAt.Add(30 * time.Second)
					if a.NextCheckAt != nil {
						due = *a.NextCheckAt
					}
					if c.goneHostEpoch(a) {
						settleCtx, settleCancel := c.deadlineContext(context.Background(), 5*time.Second)
						settled, settleErr := c.settleGoneHostDelivery(settleCtx, a)
						settleCancel()
						if settleErr != nil {
							if firstSweep || force {
								logDeliveryJournalFailure(c.log, c.sessionID, a.ID, settleErr)
							}
							retry := c.now().Add(5 * time.Second)
							if earliest.IsZero() || retry.Before(earliest) {
								earliest = retry
							}
							continue
						}
						if settled {
							continue
						}
					}
					c.mu.Lock()
					recheckHeld := c.pendingDeliveryID == a.ID
					c.mu.Unlock()
					epoch, savedEpoch := c.acpDeliveryEpoch(), deliveryLookup(a).ProviderEpoch
					recheckHeld = recheckHeld && epoch != "" && (savedEpoch == "" || savedEpoch == epoch)
					if a.BlockedSince != nil && a.AttentionID != "" {
						if !recheckHeld && !force && !firstSweep {
							continue
						}
						// A late native reply only updates the host journal.
						// The blocking question does not stop polling this hold.
						if recheckHeld {
							due = a.UpdatedAt.Add(30 * time.Second)
						}
					}
					if force || firstSweep && a.BlockedSince != nil || !due.After(c.now()) {
						checkedAt := c.now()
						queryCtx, queryCancel := c.deadlineContext(context.Background(), 10*time.Second)
						saved, queryErr := c.queryDelivery(queryCtx, a)
						queryCancel()
						c.mu.Lock()
						quiescing := c.deliveryQuiescing
						c.mu.Unlock()
						if quiescing || c.deliveryMonitorStopping() {
							break
						}
						if queryErr == nil && (saved.ExecutionSettled || saved.Disposition == domain.ChatDeliveryNotSent) {
							continue
						}
						if errors.Is(queryErr, ports.ErrChatDeliveryDenied) {
							settleCtx, settleCancel := c.deadlineContext(context.Background(), 5*time.Second)
							settled, settleErr := c.settleLegacyDelivery(settleCtx, a)
							settleCancel()
							if settled && settleErr == nil {
								continue
							}
						}
						if queryErr == nil && saved.NextCheckAt != nil && saved.NextCheckAt.After(checkedAt) {
							due = *saved.NextCheckAt
						} else if !due.After(c.now()) || a.BlockedSince != nil {
							blockCtx, blockCancel := c.deadlineContext(context.Background(), 5*time.Second)
							blockErr := c.blockDelivery(blockCtx, a, queryErr)
							blockCancel()
							if blockErr == nil {
								if !recheckHeld {
									continue
								}
								due = c.now().Add(30 * time.Second)
							} else {
								c.log.Warn("delivery visibility checkpoint unavailable", "session", c.sessionID, "attempt", a.ID, "code", "CHAT_DELIVERY_DIAGNOSIS_UNAVAILABLE")
								due = c.now().Add(5 * time.Second)
							}
						}
					}
					if earliest.IsZero() || due.Before(earliest) {
						earliest = due
					}
				}
			}
			journalReadFailed = err != nil
			if ackDue := c.retryDeliveryAcks(); !ackDue.IsZero() && (earliest.IsZero() || ackDue.Before(earliest)) {
				earliest = ackDue
			}
			if !earliest.IsZero() {
				timer = c.timerAfter(max(time.Millisecond, earliest.Sub(c.now())))
			}

			firstSweep = false
			c.deliveryCheckMu.Unlock()
		}
		select {
		case <-c.deliveryMonitorStop:
			return
		case <-wake:
		case <-timer:
		}
	}
}

func laterChatTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}

// Retry durable intake without requiring a second user send. Coalesce failures
// and back off while storage is unavailable; stopped controllers own no timer.
func (c *Controller) scheduleDeliveryRetry() {
	c.mu.Lock()
	if c.deliveryRetryScheduled {
		c.mu.Unlock()
		return
	}
	switch c.deliveryRetryDelay {
	case 0:
		c.deliveryRetryDelay = time.Second
	case time.Second:
		c.deliveryRetryDelay = 5 * time.Second
	case 5 * time.Second:
		c.deliveryRetryDelay = 15 * time.Second
	default:
		c.deliveryRetryDelay = 30 * time.Second
	}
	delay := c.deliveryRetryDelay
	c.deliveryRetryScheduled = true
	c.mu.Unlock()
	timer := c.timerAfter(delay)
	go func() {
		select {
		case <-c.deliveryMonitorStop:
			return
		case <-timer:
		}
		c.mu.Lock()
		c.deliveryRetryScheduled = false
		c.mu.Unlock()
		if !c.outboundQuiescing() {
			c.queueSettingsRecheck()
		}
	}()
}
