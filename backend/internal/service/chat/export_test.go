package chat

import (
	"context"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// SetNativeHistoryLoadAttemptLimit shortens the per-attempt provider load bound
// for tests and returns a restore function.
func SetNativeHistoryLoadAttemptLimit(limit time.Duration) (restore func()) {
	previous := nativeHistoryLoadAttemptLimit
	nativeHistoryLoadAttemptLimit = limit
	return func() { nativeHistoryLoadAttemptLimit = previous }
}

// SetRenderMeasureTimeout shortens how long publishing waits for heights, for
// tests, and returns a restore function.
func SetRenderMeasureTimeout(timeout time.Duration) (restore func()) {
	previous := renderMeasureTimeout
	renderMeasureTimeout = timeout
	return func() { renderMeasureTimeout = previous }
}

// WaitRenderMeasures waits for the background measures PublishRender started.
func (s *Service) WaitRenderMeasures() { s.renderMeasures.Wait() }

// SetDeltaFlushInterval changes how long streamed deltas may wait to be batched
// for controllers started afterwards, and returns a restore function. Zero writes
// every delta on its own, the way the projector worked before batching.
func SetDeltaFlushInterval(interval time.Duration) (restore func()) {
	previous := deltaFlushInterval
	deltaFlushInterval = interval
	return func() { deltaFlushInterval = previous }
}

// DeltaRunMaxBytes is the most delta text one batched write carries.
const DeltaRunMaxBytes = deltaRunMaxBytes

// SendMuHeldForTest reports whether command dispatch is locked without waiting.
func (c *Controller) SendMuHeldForTest() bool {
	if !c.sendMu.TryLock() {
		return true
	}
	c.sendMu.Unlock()
	return false
}

// AdvanceDeliveryClockForTest cannot jump time between calculating the next
// delivery timer's delay and registering it with the injected clock.
func (c *Controller) AdvanceDeliveryClockForTest(advance func()) {
	c.deliveryCheckMu.Lock()
	defer c.deliveryCheckMu.Unlock()
	advance()
}

// DetachIncompleteForTest simulates a daemon disappearing without settling its
// provider work. Normal Close/StopAll must pass preflight instead. Keeping this
// in test code prevents an unverified normal-shutdown escape hatch.
func DetachIncompleteForTest(ctx context.Context, c *Controller) error {
	c.setOutboundQuiescing(true)
	return c.closeAfterPreflight(ctx)
}

// WaitBackgroundWakeForTest waits up to five seconds for the background wake
// of id to finish and reports whether it did.
func (s *Service) WaitBackgroundWakeForTest(id domain.SessionID) bool {
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.wakeMu.Lock()
		running := s.backgroundWakes[id]
		s.wakeMu.Unlock()
		if running == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// SetBeforeOrphanSettlementForTest runs hook before a start settles orphaned work.
func (s *Service) SetBeforeOrphanSettlementForTest(hook func()) { s.beforeOrphanSettlement = hook }

// RecordDeliveryReceiptForTest feeds a host receipt through the native path.
func (c *Controller) RecordDeliveryReceiptForTest(ctx context.Context, r domain.ChatDeliveryReceipt) (domain.ChatDeliveryAttempt, error) {
	return c.recordDeliveryReceipt(ctx, r)
}

// PendingTurnIDForTest reports the turn the controller believes is in flight.
func (c *Controller) PendingTurnIDForTest() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pendingTurnID
}

// SetWriteSnapshotRefs overrides snapshot ref writing for tests and returns a restore function.
func SetWriteSnapshotRefs(fn func(context.Context, string, string, ...string) error) (restore func()) {
	previous := writeSnapshotRefs
	writeSnapshotRefs = fn
	return func() { writeSnapshotRefs = previous }
}

// SetPromptWakeRetryDelaysForTest shortens the waits between starts on a new prompt.
func SetPromptWakeRetryDelaysForTest(delays ...time.Duration) (restore func()) {
	previous := promptWakeRetryDelays
	promptWakeRetryDelays = delays
	return func() { promptWakeRetryDelays = previous }
}

// QueuedSwitchDeferred reports when the drain has reached the cleanup barrier.
func (c *Controller) QueuedSwitchDeferred() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.queuedSwitchDeferred
}

// HoldProviderSwitch keeps a session's agent switches waiting until it is released.
func (s *Service) HoldProviderSwitch(id domain.SessionID) (release func(), err error) {
	return s.lockProviderSwitch(context.Background(), id)
}
