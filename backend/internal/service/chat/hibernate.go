package chat

import (
	"context"
	"fmt"
	"path"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/errors"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// View leases survive a missed renderer heartbeat but expire after a crash.
const chatViewLease = 60 * time.Second
const chatHibernateGrace = 30 * time.Second
const endpointRefreshRetryDelay = 10 * time.Millisecond

// IdleBeforeHibernate is how long a quiet provider stays parked, prompt
// cache and all, before idle hibernation may stop it. Most follow-ups arrive
// within a minute or two; stopping the process after 30 s made each of them
// pay a full cold start for a few hundred megabytes of memory saved.
const IdleBeforeHibernate = 90 * time.Second

type wakeRun struct {
	done    chan struct{}
	err     error
	started time.Time
}

type backgroundWake struct {
	drain bool
}

// wakeCallers names the call chain that started a wake, nearest first. Wakes
// are rare, so walking the stack costs nothing that matters.
func wakeCallers() string {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	var names []string
	for {
		frame, more := frames.Next()
		if frame.Function != "" {
			names = append(names, path.Base(frame.Function))
		}
		if !more {
			return strings.Join(names, " < ")
		}
	}
}

type hibernationStore interface {
	SetSessionHibernated(context.Context, domain.SessionID, int64, *time.Time) (bool, error)
}

type hibernationTurnReader interface {
	LatestVisibleUserTurnSettled(context.Context, string, domain.SessionID) (bool, error)
}

// SetWakeCallback connects a cold Chat session to Session Manager's native
// resume path. It is installed after both services have been constructed.
func (s *Service) SetWakeCallback(wake func(context.Context, domain.SessionID) error) {
	s.wakeMu.Lock()
	s.wakeChat = wake
	s.wakeMu.Unlock()
}

func (s *Service) wakeCallback() func(context.Context, domain.SessionID) error {
	s.wakeMu.Lock()
	wake := s.wakeChat
	s.wakeMu.Unlock()
	return wake
}

func (s *Service) canRefreshEndpoint() bool {
	return s.sessions != nil && s.wakeCallback() != nil
}

// SetOtherWriterCheck connects the imported transcript ownership probe at startup.
func (s *Service) SetOtherWriterCheck(check func(context.Context, domain.SessionRecord, time.Time) (bool, bool)) {
	s.otherWriter = check
}

// SetResumeAgentCallback connects a Chat session whose agent exited to Session
// Manager's resume-agent path, so a provider switch has a source to hand over from.
func (s *Service) SetResumeAgentCallback(resume func(context.Context, domain.SessionID) error) {
	s.resumeAgent = resume
}

// SetChatView records a short-lived view lease. Registration and the final
// hibernation check use the same controller gate, so opening a view either
// prevents shutdown or waits for shutdown and then wakes the native session.
//
// While the controller is starting, the start itself holds that gate, and no
// shutdown can run until it ends; the lease is recorded without waiting.
func (s *Service) SetChatView(ctx context.Context, id domain.SessionID, viewID string, active bool) error {
	gate := s.controllerGate(domain.SessionConversationOwner(id))
	locked := !s.controllerStarting(id)
	unlock := func() {
		if locked {
			gate.unlock()
		}
	}
	if locked {
		if err := gate.lock(ctx); err != nil {
			return err
		}
	}
	if !active {
		s.setViewLease(id, viewID, false)
		unlock()
		return nil
	}
	rec, err := s.requireChatSession(ctx, id)
	if err != nil {
		unlock()
		return err
	}
	if rec.IsTerminated {
		s.viewMu.Lock()
		delete(s.viewLeases, id)
		s.viewMu.Unlock()
		unlock()
		return nil
	}
	newView := s.setViewLease(id, viewID, true)
	unlock()
	// Renewing a lease keeps the view open; only a newly opened view wakes a
	// sleeping provider. A failed resume must not spawn another process on
	// every heartbeat. Explicit sends and newly opened views can still retry.
	if !newView || !s.HasChatView(id) {
		return nil
	}
	if rec.ProvisionState.WithDefault() != domain.SessionProvisionReady ||
		rec.HibernatedAt == nil || rec.Metadata.ProviderConversationID == "" {
		return nil
	}
	// Wake in the background: the request answers now and the snapshot shows
	// the start, rather than holding the view open for the whole wake.
	s.startBackgroundWake(id)
	return nil
}

func (s *Service) setViewLease(id domain.SessionID, viewID string, active bool) (newView bool) {
	s.viewMu.Lock()
	defer s.viewMu.Unlock()
	views := s.liveViewLeasesLocked(id)
	if active {
		delete(s.viewClosedAt, id)
		if views == nil {
			views = make(map[string]time.Time)
			if s.viewLeases == nil {
				s.viewLeases = make(map[domain.SessionID]map[string]time.Time)
			}
			s.viewLeases[id] = views
		}
		_, existing := views[viewID]
		newView = !existing
		views[viewID] = s.now().Add(chatViewLease)
	} else if _, exists := views[viewID]; exists {
		delete(views, viewID)
		if len(views) == 0 {
			if s.viewClosedAt == nil {
				s.viewClosedAt = make(map[domain.SessionID]time.Time)
			}
			s.viewClosedAt[id] = s.now()
		}
	}
	if len(views) == 0 {
		delete(s.viewLeases, id)
		return false
	}
	return newView
}

// HasChatView reports whether a chat is open on a screen or closed moments ago.
func (s *Service) HasChatView(id domain.SessionID) bool {
	s.viewMu.Lock()
	defer s.viewMu.Unlock()
	views := s.liveViewLeasesLocked(id)
	if s.viewClosedAt[id].Add(chatHibernateGrace).After(s.now()) {
		return true
	}
	delete(s.viewClosedAt, id)
	return len(views) != 0
}

// OpenChats lists the sessions a renderer has open now, without the close grace.
func (s *Service) OpenChats() []domain.SessionID {
	s.viewMu.Lock()
	defer s.viewMu.Unlock()
	var ids []domain.SessionID
	for id := range s.viewLeases {
		if s.liveViewLeasesLocked(id) != nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// Callers hold viewMu. Expired leases cannot keep a provider alive after a
// renderer crash or a missed release request.
func (s *Service) liveViewLeasesLocked(id domain.SessionID) map[string]time.Time {
	views := s.viewLeases[id]
	now := s.now()
	for key, expiry := range views {
		if !expiry.After(now) {
			if s.viewClosedAt == nil {
				s.viewClosedAt = make(map[domain.SessionID]time.Time)
			}
			if expiry.After(s.viewClosedAt[id]) {
				s.viewClosedAt[id] = expiry
			}
			delete(views, key)
		}
	}
	if len(views) == 0 {
		delete(s.viewLeases, id)
		return nil
	}
	return views
}

// hibernateOptions selects why a provider is stopped. Idle hibernation is the
// developer-mode setting; a version refresh stops a provider still running a
// replaced harness release so its next start uses the installed one.
type hibernateOptions struct {
	replacement    *domain.OrchestratorReplacement
	versionRefresh bool
	// forUpdate stops an idle provider so an installer can replace its
	// executable; the session wakes on its next message or once the update ends.
	forUpdate bool
	// minIdle is how long the session must have been quiet.
	minIdle time.Duration
	// ignoreViews lets a refresh run under an open view: the user's next
	// message is about to wake the session anyway.
	ignoreViews bool
	otherWriter *Controller
	idle        bool
	// launchChange stops a provider so it starts again with a changed launch
	// setting, such as Claude in Chrome.
	launchChange     bool
	promptRefresh    bool
	endpointRefresh  bool
	targetController *Controller
}

// enabled reports whether this stop applies. A finished subagent's process
// stops whatever the hibernation setting.
func (o hibernateOptions) enabled(s *Service, rec domain.SessionRecord) bool {
	if o.versionRefresh || o.forUpdate || o.replacement != nil || o.otherWriter != nil ||
		o.launchChange || o.promptRefresh || o.endpointRefresh || rec.Kind == domain.KindSubagent {
		return true
	}
	return s.hibernationEnabled != nil && s.hibernationEnabled()
}

// eligible is the durable-fact check, read before and again after the
// provider confirms it has no background work.
func (o hibernateOptions) eligible(s *Service, rec domain.SessionRecord) bool {
	if o.endpointRefresh {
		return domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat &&
			!rec.IsTerminated && !rec.IsTaskPreparation &&
			rec.ProvisionState.WithDefault() == domain.SessionProvisionReady &&
			rec.HibernatedAt == nil &&
			strings.TrimSpace(rec.Metadata.ProviderConversationID) != ""
	}
	candidate := rec
	if o.replacement != nil && !o.replacement.AllowsChatQuiescence(rec) {
		return false
	}
	if (o.forUpdate || o.versionRefresh || o.replacement != nil || o.launchChange || o.promptRefresh) && candidate.Kind == domain.KindOrchestrator {
		// Idle hibernation keeps orchestrators running. An update or a move to
		// a new release stops them only to start them again, so they go too,
		// under the same turn, queue and approval checks.
		candidate.Kind = ""
	}
	if !candidate.EligibleForChatHibernation() || rec.Activity.LastActivityAt.Add(o.minIdle).After(s.now()) {
		return false
	}
	return !o.versionRefresh || (rec.StaleBinary != nil && rec.StaleBinary.SwitchFailedAt == nil)
}

func (o hibernateOptions) viewed(s *Service, id domain.SessionID) bool {
	return !o.ignoreViews && s.HasChatView(id)
}

// HibernateChat stops a quiescent provider without ending its AO session. A
// false result means the final locked eligibility check found useful work.
func (s *Service) HibernateChat(ctx context.Context, id domain.SessionID) (bool, error) {
	return s.hibernateChat(ctx, id, hibernateOptions{idle: true})
}

// HibernateChatForVersionRefresh stops an idle provider that still runs a
// harness release an update replaced, whatever the hibernation setting. It
// applies the same checks as idle hibernation, so it never stops a provider
// with a turn, queued message, pending approval or background work, and never
// one the user is viewing. minIdle keeps a recently used session, whose
// prompt cache is still warm, on its release until it has been quiet longer.
func (s *Service) HibernateChatForVersionRefresh(ctx context.Context, id domain.SessionID, minIdle time.Duration) (bool, error) {
	return s.hibernateChat(ctx, id, hibernateOptions{versionRefresh: true, minIdle: max(minIdle, chatHibernateGrace)})
}

// HibernateChatForUpdate stops an idle provider, whatever the hibernation
// setting and even while the user views it, so an installer that cannot
// replace a running executable can run. Work in flight, queued messages,
// pending approvals and background work still keep it running.
func (s *Service) HibernateChatForUpdate(ctx context.Context, id domain.SessionID) (bool, error) {
	if s.sides != nil {
		if _, err := s.sides.preservedCompactionSides(ctx, id); err != nil {
			return false, err
		}
	}
	return s.hibernateChat(ctx, id, hibernateOptions{forUpdate: true, ignoreViews: true})
}

// RestartForLaunchChange stops an idle provider, even while the user views
// it, and starts it again in the background so a changed launch setting
// applies. Work in flight, queued messages, pending approvals and background
// work keep it running; it reports whether the provider was stopped. A stop
// that marked the session asleep but did not finish shutting it down still
// starts it again: the wake finishes the shutdown first.
func (s *Service) RestartForLaunchChange(ctx context.Context, id domain.SessionID) (bool, error) {
	stopped, err := s.hibernateChat(ctx, id, hibernateOptions{launchChange: true, ignoreViews: true})
	if !stopped {
		if err == nil {
			return false, nil
		}
		if rec, readErr := s.requireChatSession(ctx, id); readErr != nil || rec.HibernatedAt == nil {
			return false, err
		}
	}
	s.wakeMu.Lock()
	if s.launchStops == nil {
		s.launchStops = make(map[domain.SessionID]bool)
	}
	s.launchStops[id] = true
	s.wakeMu.Unlock()
	s.startBackgroundWake(id)
	return true, err
}

var endpointRefreshTimeout = 30 * time.Second

func (s *Service) requestEndpointRefresh(id domain.SessionID, source *Controller) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), endpointRefreshTimeout)
		defer cancel()
		s.refreshStaleEndpoint(ctx, id, source)
	}()
}

func (s *Service) refreshStaleEndpoint(ctx context.Context, id domain.SessionID, source *Controller) {
	stopped, err := s.hibernateChat(ctx, id, hibernateOptions{
		endpointRefresh:  true,
		ignoreViews:      true,
		targetController: source,
	})
	if err != nil {
		s.log.Warn("could not stop chat to refresh stale AO MCP endpoint", "session", id, "err", err)
	}
	if !stopped && err != nil {
		checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		rec, readErr := s.requireChatSession(checkCtx, id)
		checkCancel()
		if readErr == nil && rec.HibernatedAt != nil {
			stopped = true
		}
	}
	if !stopped {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cleanupCancel()
		source.finishEndpointRefresh(cleanupCtx)
		return
	}
	drain := source.clearEndpointRefreshInFlight()
	s.wakeMu.Lock()
	if s.launchStops == nil {
		s.launchStops = make(map[domain.SessionID]bool)
	}
	s.launchStops[id] = true
	s.wakeMu.Unlock()
	s.startBackgroundWakeWithDrain(id, drain)
}

// RefreshStaleEndpoints triggers endpoint refresh on live main and side providers holding a stale daemon URL.
func (s *Service) RefreshStaleEndpoints(ctx context.Context) {
	if s.canRefreshEndpoint() {
		s.mu.RLock()
		var candidates []*Controller
		for _, controller := range s.controllers {
			if controller.needsEndpointRefresh() {
				candidates = append(candidates, controller)
			}
		}
		s.mu.RUnlock()
		for _, controller := range candidates {
			if ctx.Err() != nil {
				return
			}
			controller.tryTriggerEndpointRefresh()
		}
	}
	if s.sides != nil && ctx.Err() == nil {
		s.sides.refreshStaleEndpoints(ctx)
	}
}

func (s *Service) hibernateChat(ctx context.Context, id domain.SessionID, opts hibernateOptions) (bool, error) {
	if opts.replacement == nil {
		if err := s.replacementWakeFence(ctx, id); err != nil {
			if errors.Is(err, domain.ErrReplacementIntakeFenced) {
				return false, nil
			}
			return false, err
		}
	}
	marker, ok := s.sessions.(hibernationStore)
	if !ok {
		return false, errors.New("chat hibernation store is unavailable")
	}
	turns, ok := s.sessions.(hibernationTurnReader)
	if !opts.endpointRefresh && !ok {
		return false, errors.New("chat hibernation turn reader is unavailable")
	}
	owner := domain.SessionConversationOwner(id)
	gate := s.controllerGate(owner)
	if opts.endpointRefresh {
		if err := gate.lock(ctx); err != nil {
			return false, nil
		}
	} else if !gate.tryLock() {
		return false, nil
	}
	rec, err := s.requireChatSession(ctx, id)
	if err != nil {
		gate.unlock()
		return false, err
	}
	// Skip the queue reads while the feature is off. Recheck before stopping the
	// provider in case the setting changes during those reads.
	if !opts.enabled(s, rec) || opts.viewed(s, id) {
		gate.unlock()
		return false, nil
	}
	controller, err := s.Controller(id)
	if err == nil && controller.harness == domain.HarnessCodex {
		if err := controller.reconcileBeforeHibernate(ctx); err != nil {
			gate.unlock()
			return false, err
		}
	}
	if err != nil || (opts.otherWriter != nil && controller != opts.otherWriter) ||
		(opts.targetController != nil && controller != opts.targetController) ||
		controller.State() != ports.ChatControllerReady ||
		!controller.Capabilities().Has(ports.ChatCapabilityResume) {
		gate.unlock()
		return false, nil
	}
	if opts.idle {
		opts.minIdle = IdleBeforeHibernate
		if provider, ok := controller.conv.(interface{ IdleTimeout() time.Duration }); ok && provider.IdleTimeout() > 0 {
			opts.minIdle = provider.IdleTimeout()
		}
	}
	if !opts.eligible(s, rec) {
		gate.unlock()
		return false, nil
	}
	hibernator, ok := controller.conv.(ports.ChatProviderHibernator)
	if !ok {
		gate.unlock()
		return false, nil
	}
	var replacementStop ports.ChatProviderReplacementHibernator
	if opts.replacement != nil {
		replacementStop, ok = controller.conv.(ports.ChatProviderReplacementHibernator)
		if !ok {
			gate.unlock()
			return false, ports.ErrChatRecoveryInconclusive
		}
		if err := replacementStop.PreflightHibernateForReplacement(ctx); err != nil {
			gate.unlock()
			return false, fmt.Errorf("%w: replacement shutdown preflight: %w", domain.ErrReplacementSourceBusy, err)
		}
	}
	// Inventory is provider I/O. Keep hibernation out with an operation count,
	// while allowing new views, sends and explicit Kill to proceed.
	release := controller.beginWork(controllerProviderWork)
	gate.unlock()
	ready, err := hibernator.CanHibernate(ctx)
	release()
	if err != nil || !ready {
		if err != nil {
			return false, errors.Errorf("check chat provider background work: %w", err)
		}
		return false, nil
	}
	if opts.endpointRefresh {
		for {
			if err := controller.waitWorkIdle(ctx); err != nil {
				return false, nil
			}
			if err := gate.lock(ctx); err != nil {
				return false, nil
			}
			current, err := s.Controller(id)
			if err != nil || current != controller || opts.viewed(s, id) {
				gate.unlock()
				return false, nil
			}
			if !controller.sendMu.TryLock() {
				gate.unlock()
				select {
				case <-ctx.Done():
					return false, nil
				case <-time.After(endpointRefreshRetryDelay):
				}
				continue
			}
			controller.mu.Lock()
			working := controller.hasWorkLocked()
			busy := controller.state != ports.ChatControllerReady ||
				controller.handoff != controllerHandoffNone ||
				controller.pendingTurnID != "" || controller.pendingDeliveryID != "" || controller.dispatchingTurnID != "" ||
				controller.compactionPending
			controller.mu.Unlock()
			if !busy && working {
				controller.sendMu.Unlock()
				gate.unlock()
				continue
			}
			if busy {
				controller.sendMu.Unlock()
				gate.unlock()
				return false, nil
			}
			break
		}
		defer gate.unlock()
	} else {
		if !gate.tryLock() {
			return false, nil
		}
		defer gate.unlock()
		current, err := s.Controller(id)
		if err != nil || current != controller || opts.viewed(s, id) {
			return false, nil
		}
		// Send and provider lifecycle projection use the same dispatch lock. Fence
		// intake only after verifying the durable queue and latest primary turn.
		if !controller.sendMu.TryLock() {
			return false, nil
		}
	}
	releaseSend := sync.OnceFunc(controller.sendMu.Unlock)
	defer releaseSend()
	controller.setOutboundQuiescing(true)
	// A recheck waiting for sendMu must see intake reopened on cancellation.
	defer controller.setOutboundQuiescing(false)
	checkCtx, checkCancel := controller.deadlineContext(ctx, 10*time.Second)
	defer checkCancel()
	for !controller.deliveryCheckMu.TryLock() {
		select {
		case <-checkCtx.Done():
			return false, ports.ErrChatShutdownNotSettled
		case <-time.After(time.Millisecond):
		}
	}
	releaseDeliveryCheck := sync.OnceFunc(controller.deliveryCheckMu.Unlock)
	defer releaseDeliveryCheck()
	if !opts.endpointRefresh {
		controller.mu.Lock()
		busy := controller.state != ports.ChatControllerReady ||
			controller.handoff != controllerHandoffNone ||
			controller.pendingTurnID != "" || controller.pendingDeliveryID != "" || controller.dispatchingTurnID != "" ||
			controller.compactionPending || controller.hasWorkLocked()
		controller.mu.Unlock()
		if busy {
			return false, nil
		}
		if _, err := s.store.NextQueuedTurn(ctx, controller.conversation.ID); err == nil {
			return false, nil
		} else if !errors.Is(err, domain.ErrNoQueuedTurn) {
			return false, fmt.Errorf("check queued chat turns: %w", err)
		}
	}
	if running, err := s.store.ListVisibleRunningTurnProviderIDs(ctx, controller.conversation.ID); err != nil {
		return false, fmt.Errorf("check running chat turns: %w", err)
	} else if len(running) != 0 {
		return false, nil
	}
	if pending, err := s.store.HasPendingConversationInteractions(ctx, controller.conversation.ID); err != nil {
		return false, fmt.Errorf("check pending chat interactions: %w", err)
	} else if pending {
		return false, nil
	}
	if !opts.endpointRefresh {
		settled, err := turns.LatestVisibleUserTurnSettled(ctx, controller.conversation.ID, id)
		if err != nil {
			return false, fmt.Errorf("check latest chat turn: %w", err)
		}
		if !settled {
			return false, nil
		}
	}
	// Activity from outside Chat can change while eligibility is read. Recheck
	// before recording the shutdown intent with a revision-checked write.
	fresh, err := s.requireChatSession(ctx, id)
	if err != nil {
		return false, err
	}
	if !opts.eligible(s, fresh) {
		return false, nil
	}
	if !opts.enabled(s, fresh) {
		return false, nil
	}
	if err := controller.settleOutboundLocked(checkCtx, opts.forUpdate || opts.replacement != nil); err != nil {
		return false, err
	}
	// Persist the intent while intake is fenced. A failed or contested write
	// leaves the provider alive; a crash during shutdown can finish it on boot.
	if opts.versionRefresh || opts.forUpdate {
		if moves, ok := s.sessions.(ports.SessionVersionMoveStore); ok {
			if err := moves.PutSessionVersionMove(ctx, domain.NewSessionVersionMove(fresh)); err != nil {
				controller.sendMu.Unlock()
				return false, err
			}
		}
	}
	at := s.now()
	var applied bool
	if opts.replacement != nil {
		if err := replacementStop.PreflightHibernateForReplacement(ctx); err != nil {
			return false, fmt.Errorf("%w: replacement shutdown preflight: %w", domain.ErrReplacementSourceBusy, err)
		}
		replacementStore, ok := s.sessions.(replacementHibernationStore)
		if !ok {
			return false, errors.New("replacement hibernation store is unavailable")
		}
		applied, err = replacementStore.SetReplacementSessionHibernated(ctx, opts.replacement.ID, opts.replacement.Revision, id, fresh.Revision, at)
	} else {
		applied, err = marker.SetSessionHibernated(ctx, id, fresh.Revision, &at)
	}
	if err != nil || !applied {
		if opts.versionRefresh || opts.forUpdate {
			if moves, ok := s.sessions.(ports.SessionVersionMoveStore); ok {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				err = errors.Join(err, moves.DeleteSessionVersionMove(cleanup, id))
			}
		}
		return false, err
	}
	if opts.promptRefresh {
		s.noteStoppedForPrompt(id)
	}
	controller.mu.Lock()
	controller.handoff = controllerHandoffHibernate
	controller.suppressStoppedActivity = true
	controller.mu.Unlock()
	releaseSend()

	var stopErr error
	if replacementStop != nil {
		stopErr = replacementStop.HibernateForReplacement()
	} else {
		stopErr = hibernator.Hibernate()
	}
	// Let a monitor already waiting for this lock exit before we wait for stopped.
	releaseDeliveryCheck()
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if stopErr == nil {
		select {
		case <-controller.stopped:
		case <-finishCtx.Done():
			stopErr = finishCtx.Err()
		}
	}
	if stopErr != nil {
		if opts.replacement != nil {
			// The generic host stopper accepts missing/dead descriptors. It cannot
			// repair an absent authenticated replacement stop receipt.
			return false, fmt.Errorf("confirm replacement provider shutdown: %w", stopErr)
		}
		// The adapter may have consumed its close-once guard or already sent
		// shutdown. Complete the same owner's shutdown, preserving queued work
		// and resume intent instead of reopening intake on a dying provider.
		if s.stopProviderHost == nil {
			return false, errors.Errorf("hibernate chat provider: %w", stopErr)
		}
		recoveryCtx, recoveryCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer recoveryCancel()
		if err := s.stopProviderHost(recoveryCtx, id); err != nil {
			return false, errors.Errorf("confirm hibernated chat shutdown: %w", errors.Join(stopErr, err))
		}
		select {
		case <-controller.stopped:
		case <-recoveryCtx.Done():
			return false, errors.Errorf("wait for hibernated chat controller: %w", recoveryCtx.Err())
		}
	}
	if opts.versionRefresh {
		// The wake that follows starts the installed release; remember which
		// one, so a failed start keeps the user's queued messages.
		s.noteVersionSwitch(id, fresh.StaleBinary.Version)
		if err := s.recordVersionMoveStopped(finishCtx, id); err != nil {
			return true, err
		}
		s.log.Info("chat session stopped to move to a new harness release", "session", id, "harness", fresh.Harness, "version", fresh.StaleBinary.Version)
		return true, nil
	}
	if opts.forUpdate {
		// The update starts it again once installed. Until then a wake can
		// time out on the installer, so what queues meanwhile must not fail.
		s.wakeMu.Lock()
		if s.updateStops == nil {
			s.updateStops = make(map[domain.SessionID]bool)
		}
		s.updateStops[id] = true
		s.wakeMu.Unlock()
		if err := s.recordVersionMoveStopped(finishCtx, id); err != nil {
			return true, err
		}
		s.log.Info("chat session stopped for a harness update", "session", id, "harness", fresh.Harness)
		return true, nil
	}
	s.log.Info("chat session hibernated", "session", id, "harness", fresh.Harness)
	return true, nil
}

// Explicit controller teardown (kill or interface switch) consumes the cold
// marker so a later Chat controller cannot inherit a stale sleep state.
func (s *Service) clearHibernation(ctx context.Context, id domain.SessionID) error {
	s.wakeMu.Lock()
	delete(s.updateStops, id)
	delete(s.launchStops, id)
	delete(s.promptStops, id)
	s.wakeMu.Unlock()
	if s.sessions == nil {
		return nil
	}
	marker, ok := s.sessions.(hibernationStore)
	for range 3 {
		rec, found, err := s.sessions.GetSession(ctx, id)
		if err != nil || !found || rec.HibernatedAt == nil {
			return err
		}
		if !ok {
			return errors.New("chat hibernation store is unavailable")
		}
		cleared, err := marker.SetSessionHibernated(ctx, id, rec.Revision, nil)
		if err != nil {
			return err
		}
		if cleared {
			return nil
		}
	}
	return errors.New("chat hibernation marker changed concurrently")
}

// Provider catalog reads are passive: opening a chat must not wake it. Hold
// the same gate as hibernation so a provider cannot stop during the read.
func (s *Service) readingController(ctx context.Context, id domain.SessionID) (*Controller, domain.SessionRecord, func(), error) {
	// A starting controller cannot answer yet; say so now instead of after it.
	if s.controllerStarting(id) {
		return nil, domain.SessionRecord{}, nil, ErrNoController
	}
	gate := s.controllerGate(domain.SessionConversationOwner(id))
	if err := gate.lock(ctx); err != nil {
		return nil, domain.SessionRecord{}, nil, err
	}
	rec, err := s.requireChatSession(ctx, id)
	if err != nil {
		gate.unlock()
		return nil, domain.SessionRecord{}, nil, err
	}
	if rec.HibernatedAt != nil {
		gate.unlock()
		return nil, domain.SessionRecord{}, nil, ErrNoController
	}
	controller, err := s.Controller(id)
	if err != nil || controller.State() == ports.ChatControllerStopped {
		gate.unlock()
		return nil, domain.SessionRecord{}, nil, ErrNoController
	}
	release := controller.beginWork(controllerRead)
	gate.unlock()
	return controller, rec, release, nil
}

// errAsleep tells a caller that must not wake a session inline that the
// session is hibernated, so it can queue instead.
var errAsleep = errors.New("chat session is asleep")

// workingController admits provider work under the start/stop gate, then
// releases that gate so explicit Kill can interrupt a stuck provider call.
func (s *Service) workingController(ctx context.Context, id domain.SessionID) (*Controller, func(), error) {
	return s.admitControllerWork(ctx, id, wakeForWork, controllerProviderWork)
}

type controllerAdmission int

const (
	wakeForWork controllerAdmission = iota
	wakeForSettings
	queueIfAsleep
)

// With queueIfAsleep, admission returns errAsleep rather than waking inline:
// a relay may hold the input lease that the resume itself waits to drain.
func (s *Service) admitControllerWork(ctx context.Context, id domain.SessionID, admission controllerAdmission, kind controllerWork) (*Controller, func(), error) {
	s.mu.RLock()
	quiescing := s.shutdownQuiescing
	s.mu.RUnlock()
	if quiescing && kind == controllerProviderWork {
		return nil, nil, ports.ErrChatShutdownNotSettled
	}
	gate := s.controllerGate(domain.SessionConversationOwner(id))
	for {
		if !gate.tryLock() {
			if controller, err := s.Controller(id); err == nil {
				controller.mu.Lock()
				handoff := controller.handoff
				controller.mu.Unlock()
				if handoff != controllerHandoffNone && handoff != controllerHandoffHibernate {
					return nil, nil, ErrControllerHandoff
				}
			}
			if err := gate.lock(ctx); err != nil {
				return nil, nil, err
			}
		}
		rec, err := s.requireChatSession(ctx, id)
		if err != nil {
			gate.unlock()
			return nil, nil, err
		}
		if rec.HibernatedAt == nil {
			controller, err := s.Controller(id)
			if err == nil {
				controller.mu.Lock()
				hibernating := controller.handoff == controllerHandoffHibernate
				stopped := controller.state == ports.ChatControllerStopped
				forkDone := controller.forkDone
				controller.mu.Unlock()
				if forkDone != nil {
					gate.unlock()
					select {
					case <-forkDone:
						continue
					case <-ctx.Done():
						return nil, nil, ctx.Err()
					}
				}
				if hibernating {
					gate.unlock()
					select {
					case <-controller.stopped:
						continue
					case <-ctx.Done():
						return nil, nil, ctx.Err()
					}
				}
				if kind == controllerProviderWork && controller.outboundQuiescing() {
					gate.unlock()
					return nil, nil, ports.ErrChatShutdownNotSettled
				}
				if !stopped {
					// Reserve the settings write before a reset can take the gate.
					if admission == wakeForSettings && !controller.settingsGate.tryLock() {
						gate.unlock()
						if err := controller.settingsGate.lock(ctx); err != nil {
							return nil, nil, err
						}
						controller.settingsGate.unlock()
						continue
					}
					release := controller.beginWork(kind)
					gate.unlock()
					return controller, release, nil
				}
			}
			if !s.isWaking(id) {
				gate.unlock()
				return nil, nil, ErrNoController
			}
		}
		gate.unlock()
		if rec.HibernatedAt != nil && admission == queueIfAsleep {
			return nil, nil, errAsleep
		}
		if err := s.wakeHibernated(ctx, id); err != nil {
			return nil, nil, err
		}
	}
}

// ErrChatWakeTimedOut reports a wake that ran out of time on every attempt.
var ErrChatWakeTimedOut = errors.New("the agent did not start in time")

// chatWakeAttempts is how many times a wake that ran out of time is tried.
const chatWakeAttempts = 2

// chatWakeLimit bounds one wake attempt. Tests shorten it.
var chatWakeLimit = ports.ChatStartLimit

func (s *Service) wakeHibernated(ctx context.Context, id domain.SessionID) error {
	if err := s.replacementWakeFence(ctx, id); err != nil {
		return err
	}
	if s.wakeCallback() == nil {
		return ErrNoController
	}
	if controller, err := s.Controller(id); err == nil {
		controller.mu.Lock()
		hibernating := controller.handoff == controllerHandoffHibernate
		controller.mu.Unlock()
		if hibernating {
			waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			gate := s.controllerGate(domain.SessionConversationOwner(id))
			if err := gate.lock(waitCtx); err != nil {
				return err
			}
			select {
			case <-controller.stopped:
			default:
				current, _ := s.Controller(id)
				if current == controller && s.stopProviderHost != nil {
					// New user intent can complete a previously failed shutdown.
					// Never send to the fenced source or terminate a replacement.
					if err := s.stopProviderHost(waitCtx, id); err != nil {
						gate.unlock()
						return errors.Errorf("finish hibernated chat shutdown: %w", err)
					}
				}
			}
			gate.unlock()
			select {
			case <-controller.stopped:
			case <-waitCtx.Done():
				return errors.WithStack(waitCtx.Err())
			}
		}
	}
	s.wakeMu.Lock()
	if run := s.wakeRuns[id]; run != nil {
		s.wakeMu.Unlock()
		joined := time.Now()
		s.log.Info("chat wake joined an in-flight wake", "session", id,
			"wakeRunningFor", joined.Sub(run.started).Round(time.Millisecond))
		select {
		case <-run.done:
			if run.err != nil {
				s.log.Warn("joined chat wake failed", "session", id,
					"waited", time.Since(joined).Round(time.Millisecond), "err", run.err)
			}
			return run.err
		case <-ctx.Done():
			return errors.WithStack(ctx.Err())
		}
	}
	// Read after joining any existing wake. A stale pre-lock snapshot must not
	// create another automatic attempt after a failed wake clears the marker.
	rec, err := s.requireChatSession(ctx, id)
	if err != nil {
		s.wakeMu.Unlock()
		return err
	}
	if rec.HibernatedAt == nil {
		s.wakeMu.Unlock()
		if s.HasLiveChatController(id) {
			return nil
		}
		return ErrNoController
	}
	run := &wakeRun{done: make(chan struct{}), started: time.Now()}
	s.wakeRuns[id] = run
	s.waking[id]++
	s.wakeMu.Unlock()
	// The caller chain tells a user's view or send apart from an automated relay.
	s.log.Info("chat wake started", "session", id, "callers", wakeCallers())
	finish := func(resultErr error) error {
		if resultErr != nil {
			s.log.Warn("chat wake failed", "session", id,
				"took", time.Since(run.started).Round(time.Millisecond), "err", resultErr)
			captureChatFault(ctx, resultErr, "", "chat_wake", "wake")
		} else {
			s.log.Info("chat wake finished", "session", id,
				"took", time.Since(run.started).Round(time.Millisecond))
		}
		s.wakeMu.Lock()
		run.err = resultErr
		delete(s.wakeRuns, id)
		delete(s.promptStops, id)
		s.waking[id]--
		if s.waking[id] == 0 {
			delete(s.waking, id)
		}
		close(run.done)
		s.wakeMu.Unlock()
		return resultErr
	}
	if err := s.wakeStopped(ctx, id); err != nil {
		// Admission may change after the preflight read. Manager's public
		// resume path returns its own fence errors; preserve them while keeping
		// view/background wake from treating refusal as provider failure.
		if errors.Is(err, domain.ErrReplacementInProgress) || errors.Is(err, domain.ErrReplacementSourceRetired) {
			err = fmt.Errorf("%w: %w", domain.ErrReplacementIntakeFenced, err)
		}
		return finish(err)
	}
	if !s.HasLiveChatController(id) {
		return finish(ErrNoController)
	}
	return finish(nil)
}

// wakeWithRetry tries the wake once more when the first attempt ran out of
// time, since a slow agent can still start. Any other failure, such as a
// history load the agent refused, is returned at once. An attempt ran out of
// time when its own context expired, or when a shorter deadline inside it did:
// the history load has its own, shorter limit and the driver reports it as a
// context deadline. A provider's refusal is never retried, even when it arrives
// as the deadline passes. Each attempt resumes the stopped agent: a failed wake
// has already cleared the hibernation marker.
func (s *Service) wakeWithRetry(ctx context.Context, id domain.SessionID) error {
	for attempt := 1; ; attempt++ {
		timedOut, err := s.tryWake(ctx, id)
		if !timedOut {
			return err
		}
		if s.HasLiveChatController(id) {
			return nil
		}
		if attempt == chatWakeAttempts {
			return errors.Errorf("%w: tried %d times, %s each: %w", ErrChatWakeTimedOut, attempt, chatWakeLimit, err)
		}
		s.log.Warn("chat wake timed out; trying again", "session", id, "attempt", attempt, "err", err)
	}
}

func (s *Service) tryWake(ctx context.Context, id domain.SessionID) (timedOut bool, err error) {
	wake := s.wakeCallback()
	if wake == nil {
		return false, ErrNoController
	}
	wakeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), chatWakeLimit)
	defer cancel()
	err = wake(wakeCtx, id)
	if !wakeTimedOut(wakeCtx, err) {
		return false, err
	}
	if s.HasLiveChatController(id) {
		return false, nil
	}
	return true, err
}

// wakeTimedOut reports whether a failed wake attempt ran out of time. A
// sign-in demand, a history load the provider refused, or any other error the
// agent sent back is its answer, even when cleanup after it ran past the
// attempt's deadline. A history load that hit its own attempt limit is not a
// refusal.
func wakeTimedOut(wakeCtx context.Context, err error) bool {
	switch {
	// An agent's answer keeps its meaning even if a deadline also ended the attempt.
	case err == nil, errors.Is(err, ports.ErrChatAuthRequired), agentAnswered(err):
		return false
	case errors.Is(err, context.Canceled), wakeCtx.Err() == context.Canceled:
		return false
	case errors.Is(err, context.DeadlineExceeded):
		return true
	case wakeCtx.Err() != context.DeadlineExceeded:
		return false
	}
	return !errors.Is(err, ports.ErrChatHistoryLoadFailed) || errors.Is(err, errNativeHistoryLoadAttemptTimeout)
}

// agentAnswered reports an error a chat driver marked as the agent's own
// answer, through the "agent_error" failure cause spawn telemetry also reads.
func agentAnswered(err error) bool {
	var caused interface{ FailureCause() string }
	return errors.As(err, &caused) && caused.FailureCause() == "agent_error"
}

// startBackgroundWake accepts a hibernated send before provider startup. The
// durable queue is the acknowledgement boundary; wake and drain happen after
// the HTTP request returns so the composer never exposes startup latency.
func (s *Service) startBackgroundWake(id domain.SessionID) {
	s.startBackgroundWakeWithDrain(id, true)
}

func (s *Service) startBackgroundWakeWithDrain(id domain.SessionID, allowDrain bool) {
	s.wakeMu.Lock()
	if existing := s.backgroundWakes[id]; existing != nil {
		if allowDrain {
			existing.drain = true
		}
		s.wakeMu.Unlock()
		return
	}
	wake := &backgroundWake{drain: allowDrain}
	if s.backgroundWakes == nil {
		s.backgroundWakes = make(map[domain.SessionID]*backgroundWake)
	}
	s.backgroundWakes[id] = wake
	s.wakeMu.Unlock()
	go func() {
		defer func() {
			s.wakeMu.Lock()
			if s.backgroundWakes[id] == wake {
				delete(s.backgroundWakes, id)
			}
			s.wakeMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		attempt, recordErr := s.beginWakeAttempt(ctx, id)
		if recordErr != nil {
			s.log.Warn("chat wake diagnosis unavailable; input preserved", "session", id, "code", "CHAT_WAKE_JOURNAL_UNAVAILABLE")
			return
		}
		if err := s.wakeHibernated(ctx, id); err != nil {
			_ = s.saveWakeAttempt(ctx, attempt, "blocked", "CHAT_WAKE_UNAVAILABLE")
			if errors.Is(err, context.Canceled) {
				s.log.Warn("chat session wake stopped by shutdown; queued messages kept for its next start", "session", id, "err", err)
				return
			}
			if errors.Is(err, domain.ErrReplacementIntakeFenced) {
				return
			}
			if s.versionSwitchFailed(ctx, id, err) {
				return
			}
			s.log.Warn("chat session could not wake; queued inputs preserved", "session", id, "code", "CHAT_WAKE_UNAVAILABLE")
			return
		}
		// Provider startup has its own budget. A successful slow wake must not
		// inherit an expired intake context when persisting and draining the queue.
		cancel()
		ctx, drainCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer drainCancel()
		s.wakeMu.Lock()
		delete(s.launchStops, id)
		s.wakeMu.Unlock()
		if version, switched := s.takeVersionSwitch(id); switched {
			s.observeVersionSwitch(id, version, "succeeded")
		}
		if err := s.saveWakeAttempt(ctx, attempt, "draining", ""); err != nil {
			return
		}
		for {
			s.wakeMu.Lock()
			drain := wake.drain
			if !drain {
				if s.backgroundWakes[id] == wake {
					delete(s.backgroundWakes, id)
				}
				s.wakeMu.Unlock()
				break
			}
			wake.drain = false
			s.wakeMu.Unlock()
			// A woken session sends everything that waited as one turn.
			if err := s.drainAll(ctx, id); err != nil {
				_ = s.saveWakeAttempt(ctx, attempt, "blocked", "CHAT_DRAIN_UNAVAILABLE")
				s.log.Warn("chat session woke but queued inputs remain fenced", "session", id, "code", "CHAT_DRAIN_UNAVAILABLE")
				captureChatFault(ctx, err, "", "chat_wake", "drain")
				return
			}
		}
		_ = s.saveWakeAttempt(ctx, attempt, "ready", "")
	}()
}

// isWaking also covers a session stopped for an update, so the start that
// resumes it keeps the messages queued meanwhile, as a wake does. Once a
// provider runs again, the update's stop is over.
func (s *Service) isWaking(id domain.SessionID) bool {
	live := s.HasLiveChatController(id)
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if live {
		delete(s.updateStops, id)
		delete(s.launchStops, id)
	}
	return s.waking[id] > 0 || s.updateStops[id]
}

// stoppedForLaunchChange reports whether a launch setting change stopped id
// and nothing has started it again since.
func (s *Service) stoppedForLaunchChange(id domain.SessionID) bool {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	return s.launchStops[id]
}

// stoppedForUpdate reports whether an update stopped id and nothing has
// started it again since.
func (s *Service) stoppedForUpdate(id domain.SessionID) bool {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	return s.updateStops[id]
}

// ChatSettled reports that a chat has no turn running or queued, waits on no
// answer, and as far as its agent can tell has no background work left.
func (s *Service) ChatSettled(ctx context.Context, id domain.SessionID) (bool, error) {
	conversation, err := s.store.ConversationForSession(ctx, id)
	if err != nil {
		return false, err
	}
	if _, err := s.store.NextQueuedTurn(ctx, conversation.ID); !errors.Is(err, domain.ErrNoQueuedTurn) {
		return false, err
	}
	if running, err := s.store.ListVisibleRunningTurnProviderIDs(ctx, conversation.ID); err != nil || len(running) > 0 {
		return false, err
	}
	if pending, err := s.store.HasPendingConversationInteractions(ctx, conversation.ID); err != nil || pending {
		return false, err
	}
	controller, err := s.Controller(id)
	if errors.Is(err, ErrNoController) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	controller.mu.Lock()
	busy := controller.pendingTurnID != "" || controller.pendingDeliveryID != "" || controller.dispatchingTurnID != "" || controller.compactionPending
	controller.mu.Unlock()
	if busy {
		return false, nil
	}
	hibernator, ok := controller.conv.(ports.ChatProviderHibernator)
	if !ok {
		return true, nil
	}
	release := controller.beginWork(controllerProviderWork)
	defer release()
	return hibernator.CanHibernate(ctx)
}

// ErrChatOpenElsewhere reports a message refused because another Claude Code
// process has the chat open.
var ErrChatOpenElsewhere = apierr.Conflict("CHAT_OPEN_ELSEWHERE", "This chat is open in another Claude Code session, such as a terminal or an IDE. Quit it there, then send your message again.", nil)

// checkOtherWriter refuses a delivery while another process has the chat open.
// When one wrote turns and left, it stops the idle provider so its next start
// reads them, and reports the stop.
func (s *Service) checkOtherWriter(ctx context.Context, rec domain.SessionRecord) (bool, error) {
	if s.otherWriter == nil || rec.IsTerminated || !sharesImportedClaudeTranscript(rec) {
		return false, nil
	}
	var controller *Controller
	var state ports.ChatControllerState
	if rec.HibernatedAt == nil {
		if live, err := s.Controller(rec.ID); err == nil {
			controller, state = live, live.State()
		}
	}
	var since time.Time
	if state == ports.ChatControllerReady || state == ports.ChatControllerBusy {
		since = controller.startedAt
		if since.IsZero() {
			since = rec.CreatedAt
		}
	}
	open, wrote := s.otherWriter(ctx, rec, since)
	if open {
		return false, ErrChatOpenElsewhere
	}
	if !wrote {
		return false, nil
	}
	if state == ports.ChatControllerBusy {
		return false, ErrChatOpenElsewhere
	}
	stopped, err := s.hibernateChat(ctx, rec.ID, hibernateOptions{otherWriter: controller, ignoreViews: true})
	if !stopped {
		if err != nil {
			s.log.Warn("could not stop a chat another process wrote", "session", rec.ID, "err", err)
		}
		return false, ErrChatOpenElsewhere
	}
	s.log.Info("chat session stopped to read turns another process wrote", "session", rec.ID)
	return true, nil
}
