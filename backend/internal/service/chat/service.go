package chat

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aoagents/agent-orchestrator/backend/internal/attachmentstore"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/report"
)

// ErrNoController reports a command for a session with no live Chat controller.
// It is distinct from "unknown session": the session may exist and be terminated,
// or its controller may have stopped, and the client needs to tell those apart.
var ErrNoController = errors.New("no live chat controller for session")

// ErrNotChatMode reports a Chat command against a session whose committed
// controller is currently TUI. An explicit interface transition may change that
// fact later, but callers must route from the persisted mode they read now.
var ErrNotChatMode = errors.New("session is not in chat mode")

var (
	// ErrExcerptInvalid reports malformed or unauthorized excerpt references.
	ErrExcerptInvalid = errors.New("chat excerpt is invalid")
	// ErrExcerptStale reports excerpt references whose source changed or disappeared.
	ErrExcerptStale = errors.New("chat excerpt is stale")
)

const (
	maxExcerptTextBytes    = 24 * 1024
	maxExcerptCommentRunes = 4 * 1024
	// Each excerpt carries its source turn so a short selection keeps its
	// meaning. Long turns are truncated per role so one turn cannot flood the
	// provider prompt or the durable delivery row.
	maxExcerptPairedTextBytes = 16 * 1024
	// Excerpts have no count cap, so the turns copied into one message share this budget.
	maxExcerptPairedTotalBytes = 256 * 1024
)

// SessionReader is the session-fact surface the service needs. It reads the
// persisted mode rather than trusting the caller, so a client cannot talk its way
// into the wrong dispatch path.
type SessionReader interface {
	GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error)
}

// Service owns the live Chat controllers.
type Service struct {
	previousBootEpoch      func(string) bool
	bindAdapterOwner       func(domain.SessionID, string, string, string, string) error
	shutdownPrepared       bool     // guarded by mu; admission stays fenced until detach
	shutdownPreservedSides []string // guarded by mu; successful preflight report

	shutdownQuiescing   bool // guarded by mu
	startingControllers int  // guarded by mu

	store                   Store
	settingsValidator       ports.ChatAgentSettingsValidator    // guarded by mu
	settingsMutator         ports.ChatAgentSettingsMutator      // guarded by mu
	reviewerSettingsControl ports.ReviewerChatSettingsControl   // guarded by mu
	settingsGrants          ports.AgentSettingsGrantEnvironment // guarded by mu
	reader                  SnapshotReader
	pageReader              SnapshotPageReader
	historicalReader        HistoricalSnapshotReader
	sessions                SessionReader
	drivers                 ports.ChatDriverRegistry
	nativeGuard             *NativeGuard
	activity                ActivityRecorder
	log                     *slog.Logger
	newID                   IDFactory
	now                     Clock
	after                   func(time.Duration) <-chan time.Time
	onAccountChanged        func(domain.SessionID, string, domain.AgentHarness)
	onCodexCapacityChanged  func(domain.SessionID, string, ports.CodexCapacityObservation)

	findMu         sync.Mutex
	findCache      map[string]cachedFind
	recheckAccount func(domain.SessionID, domain.AgentHarness)
	prChanged      func(domain.SessionID)
	prCreated      func(domain.SessionID, []string)
	// notify, resolveNotification and repliesNotify raise and clear the
	// "finished replying" notification (#11916).
	notify              func(context.Context, ports.NotificationIntent) error
	resolveNotification func(context.Context, ports.NotificationResolution) error
	repliesNotify       func(context.Context) bool
	v2Orchestrator      func(context.Context, domain.SessionRecord) bool
	turnsDispatched     func(domain.SessionID, []string)
	// onModelChanged syncs ChatUI's model override (including clearing it) to
	// session metadata before the next prompt routes or a later TUI rebuild.
	onModelChanged    func(domain.SessionID, string)
	onEffortChanged   func(domain.SessionID, string)
	stopProviderHost  func(context.Context, domain.SessionID) error
	reports           *reportsvc.Coordinator
	userMessage       OrchestratorUserMessage
	orchestratorReply OrchestratorReply
	renders           RenderFiles
	media             MediaFiles
	dataDir           string
	skillSharing      func(context.Context) bool
	reconcileOutput   func(context.Context, domain.SessionID) error
	renderCheck       RenderCheck
	renderMeasure     RenderMeasure
	// renderMeasures tracks background measures, so tests can wait for them.
	renderMeasures sync.WaitGroup
	sides          *sideManager
	// sideCleanupStartDelay holds the first side cleanup pass after start.
	sideCleanupStartDelay time.Duration
	wakeChat              func(context.Context, domain.SessionID) error
	hibernationEnabled    func() bool
	// orchestratorsBypass reports Orchestrator V2, whose orchestrators always run with permissions bypassed.
	orchestratorsBypass func(context.Context) (bool, error)
	// versionRefresh reports whether open sessions move to a newly installed
	// harness release, and how long they must be quiet first.
	versionRefresh func() (time.Duration, bool)
	// versionSwitches holds the release each stopped-for-refresh session is
	// moving to, until its wake succeeds or fails.
	versionSwitchMu sync.Mutex
	// queuedDeliveryCheck revalidates a queued automated message just before
	// its delivery; see SetQueuedDeliveryCheck.
	queuedDeliveryCheck queuedDeliveryCheckSlot
	versionSwitches     map[domain.SessionID]string
	// versionSwitchObserver hears how each such move ended.
	versionSwitchObserver func(id domain.SessionID, version, result string)
	viewMu                sync.Mutex
	viewLeases            map[domain.SessionID]map[string]time.Time
	viewClosedAt          map[domain.SessionID]time.Time
	// drafts holds, per session, the expiry of the app's report that its
	// composer has unsent text (see SetComposerDraft).
	draftMu            sync.Mutex
	drafts             map[domain.SessionID]composerDraft
	draftGen           uint64
	draftCleared       func(domain.SessionID)
	wakeMu             sync.Mutex
	waking             map[domain.SessionID]int
	wakeRuns           map[domain.SessionID]*wakeRun
	backgroundWakes    map[domain.SessionID]*backgroundWake
	autoResumeMu       sync.Mutex
	autoResumeRetryAt  map[string]time.Time
	autoResumeInFlight map[string]bool
	autoResumeScanning bool
	usageLimitAccounts usageLimitAccountReader
	handoffMu          sync.Mutex
	handoff            accountHandoffDeps
	handoffSince       time.Time
	handoffScanning    bool
	handoffs           map[string]*accountHandoff
	// updateStops are sessions stopped so an update could replace their
	// executable; the update starts them again, so their queue is kept.
	updateStops map[domain.SessionID]bool

	runPromptSuggestion   func(context.Context, domain.SessionID, string, string, string) (string, error)
	promptSuggestionSlots chan struct{}
	// promptSuggestions holds each session's last promptSuggestionMemo.
	promptSuggestions sync.Map

	// launchStops are sessions stopped so a changed launch setting applies;
	// their background start owns the queue until the provider runs again.
	launchStops map[domain.SessionID]bool
	// promptStops are sessions stopped to start again on a new prompt.
	promptStops map[domain.SessionID]bool
	otherWriter func(context.Context, domain.SessionRecord, time.Time) (bool, bool)

	mu                 sync.RWMutex
	controllers        map[domain.SessionID]*Controller
	taskMu             sync.Mutex
	taskSubscribers    map[chan domain.SessionID]struct{}
	deltaMu            sync.Mutex
	deltaSubscribers   map[chan domain.ChatDeltaEvent]struct{}
	onUrgentWrite      func()
	ownerControllers   map[domain.ConversationOwner]*Controller
	adapterControllers map[adapterGeneration]*Controller
	startConfigs       map[domain.ConversationOwner]StartConfig
	// starting counts Start calls in progress per owner. Requests for a session
	// whose controller is still starting answer at once instead of waiting on
	// its gate. Memory only: a daemon restart has no start in progress.
	starting               map[domain.ConversationOwner]startWindow
	nextStartToken         uint64
	beforeOrphanSettlement func() // set by a test
	// startDrain records sessions whose queue the next successful Start should drain.
	startDrain map[domain.SessionID]struct{}
	// handoffInterrupted is the provider turn each session's pending handoff
	// stopped, kept until the account move that stopped it commits.
	handoffInterrupted      map[domain.SessionID]string
	gateMu                  sync.Mutex
	gates                   map[domain.ConversationOwner]controllerGate
	intakeGates             map[domain.ConversationOwner]controllerGate
	probeMu                 sync.Mutex
	probeLocks              map[domain.AgentHarness]*sync.Mutex
	probed                  map[domain.AgentHarness]ports.ChatCapabilities
	prewarming              sync.Map // domain.AgentHarness -> struct{}
	providerSwitches        sync.Map // domain.SessionID -> chan struct{}, one switch at a time
	terminalSwitcher        TerminalProviderSwitcher
	switchModels            switchModelCatalog
	switchLaunch            ProviderSwitchLaunch
	replacementMutationGate ReplacementMutationGate
	targetEnv               TargetEnvPreparer
	// resumeAgent relaunches an exited agent so a provider switch has a source.
	resumeAgent    func(context.Context, domain.SessionID) error
	agentReadiness ports.AgentReadinessProvider
	aoMCPMu        sync.Mutex
	aoMCP          func(sessionID, computerUseTarget string) (ports.ChatMCPServerConfig, bool)
}

// OrchestratorUserMessage hears a message the user is sending an orchestrator. The note it returns travels
// with the message, hidden from the chat like piggybacked reports; accepted runs once the message is accepted,
// with noteSent false when the note did not go with it (a steer).
type OrchestratorUserMessage func(ctx context.Context, orchestrator domain.SessionRecord) (note string, accepted func(noteSent bool))

// SetOrchestratorUserMessage installs the hook for messages the user sends an orchestrator.
func (s *Service) SetOrchestratorUserMessage(hear OrchestratorUserMessage) {
	s.userMessage = hear
}

// OrchestratorReply hears the final reply of a turn a V2 orchestrator completed; byUser marks a turn the user's own message led.
type OrchestratorReply func(ctx context.Context, orchestrator domain.SessionRecord, turnID, reply string, byUser bool)

// SetOrchestratorReply installs the hook for a V2 orchestrator's finished replies.
func (s *Service) SetOrchestratorReply(hear OrchestratorReply) {
	s.orchestratorReply = hear
}

// heardUser runs the user-message hook for a message the user wrote to an orchestrator; accepted is a no-op otherwise.
func (s *Service) heardUser(ctx context.Context, record domain.SessionRecord, msg ports.ChatUserMessage) (string, func(bool)) {
	if s.userMessage == nil || record.Kind != domain.KindOrchestrator || msg.Origin == domain.MessageOriginAutomation || msg.SenderSessionID != "" {
		return "", func(bool) {}
	}
	return s.userMessage(ctx, record)
}

// SetReportCoordinator installs the report piggyback hook after daemon wiring
// has constructed both services.
func (s *Service) SetReportCoordinator(coordinator *reportsvc.Coordinator) {
	s.reports = coordinator
}

// controllerGate serializes start/stop for one session without making provider
// I/O for that session block lookups or commands for every other Chat session.
type controllerGate chan struct{}

type adapterGeneration struct {
	session    domain.SessionID
	generation string
}

type startWindow struct {
	count int
	token uint64
}

func (g controllerGate) lock(ctx context.Context) error {
	select {
	case g <- struct{}{}:
		return nil
	case <-ctx.Done():
		return errors.WithStack(ctx.Err())
	}
}

func (g controllerGate) tryLock() bool {
	select {
	case g <- struct{}{}:
		return true
	default:
		return false
	}
}

func (g controllerGate) unlock() { <-g }

// Options configures a Service. The id factory and clock are injected so tests
// are deterministic.
type Options struct {
	AppRunID         string
	Store            Store
	Reader           SnapshotReader
	PageReader       SnapshotPageReader
	HistoricalReader HistoricalSnapshotReader
	Sessions         SessionReader
	Drivers          ports.ChatDriverRegistry
	NativeGuard      *NativeGuard
	// Activity feeds derived session status from turn events. Nil leaves a chat
	// session reading as idle while it works, so production always wires it.
	Activity ActivityRecorder
	Log      *slog.Logger
	NewID    IDFactory
	Now      Clock
	// After supplies timers for reconciliation and delivery observation tests.
	After func(time.Duration) <-chan time.Time
	// OnAccountChanged invalidates daemon-owned account readiness for the
	// harness that emitted an account/updated notification.
	OnAccountChanged func(domain.SessionID, string, domain.AgentHarness)
	// RecheckAccount reads the session's account again when a turn starts while
	// a refused login is pending, so a login that works clears the notice. It
	// is not a refusal and leaves readiness alone.
	RecheckAccount func(domain.SessionID, domain.AgentHarness)
	// OnCodexCapacityChanged attributes a structured provider update to the one
	// globally active AO Codex account. The callback owns profile-independent
	// account state; conversation rows are not the authority for Codex capacity.
	OnCodexCapacityChanged func(domain.SessionID, string, ports.CodexCapacityObservation)
	// OnModelChanged syncs ChatUI's model override to session metadata before
	// the next prompt routes. Nil leaves session metadata unchanged.
	OnModelChanged func(domain.SessionID, string)
	// OnEffortChanged syncs ChatUI's effort choice to durable session metadata.
	OnEffortChanged func(domain.SessionID, string)
	// StopProviderHost destroys current ownership on explicit teardown or failed hibernation,
	// even if its daemon attachment already failed. Never used by StopAll.
	StopProviderHost func(context.Context, domain.SessionID) error
	// Renders stores agent HTML renders. Nil refuses PublishRender.
	Renders RenderFiles
	// Media stores agent inline photos and videos. Defaults to Renders when it
	// also satisfies MediaFiles. Nil refuses PublishMedia.
	Media MediaFiles
	// DataDir locates a session's artifact directory when its record names
	// none, for a render kept as an artifact.
	DataDir string
	// PreviousBootEpoch verifies a stored host identity without attaching or starting it.
	PreviousBootEpoch func(string) bool
	BindAdapterOwner  func(domain.SessionID, string, string, string, string) error
	// SkillSharingEnabled reports the "Share skills between agents" setting.
	// While it is off, chats offer no shared skills in their / menu and add no
	// shared skill's instructions to a message, even in sessions launched while
	// it was on. Nil is off.
	SkillSharingEnabled func(context.Context) bool
	// PRChanged is told when a finished agent command probably changed the
	// session's pull request (`gh pr merge`, `git push`), so the SCM observer
	// can re-read it early. Nil leaves it to the regular poll.
	PRChanged func(domain.SessionID)
	// PRCreated is told the pull requests a finished agent command opened
	// (`gh pr create`, `glab mr create`), so they are attached to the session
	// without the agent claiming them. It must not block. Nil leaves them to
	// branch attribution and the agent's own claim.
	PRCreated func(domain.SessionID, []string)
	// Notify raises a bell notification: here, a session finishing a reply to
	// a message the user sent it. Nil sends none.
	Notify func(context.Context, ports.NotificationIntent) error
	// ResolveNotification reads a session's earlier reply notification when a
	// newer one arrives, so each session keeps at most one.
	ResolveNotification func(context.Context, ports.NotificationResolution) error
	// RepliesNotify reports whether a finished reply may notify: the app's
	// Notifications revamp preview is on. Nil, or false, sends none.
	RepliesNotify func(context.Context) bool
	// V2Orchestrator reports whether a session is a V2 orchestrator, whose
	// replies never notify.
	V2Orchestrator func(ctx context.Context, rec domain.SessionRecord) bool
	// TurnsDispatched is told the client message ids of the messages a session
	// just handed to its agent, for delivery latency telemetry. It must not
	// block. Nil skips it.
	TurnsDispatched func(domain.SessionID, []string)
	// ReconcileOutputType updates a session's output type at once after a
	// render is kept as an artifact. Nil leaves it to the artifact observer.
	ReconcileOutputType func(context.Context, domain.SessionID) error
	// HibernationEnabled reads the daemon-owned feature gate. Nil is disabled.
	HibernationEnabled func() bool
	// OrchestratorPermissionsFixed reports whether orchestrator chats always run
	// with permissions bypassed (Orchestrator V2). Nil leaves the mode to the user;
	// an error (the mode could not be read) fails the start.
	OrchestratorPermissionsFixed func(context.Context) (bool, error)
	// VersionRefresh reports whether an idle session still on a replaced
	// harness release moves to the installed one on its next message, and the
	// quiet time required first. Nil never moves a session.
	VersionRefresh        func() (time.Duration, bool)
	SideCleanupStartDelay time.Duration
}

// New builds a Chat service.
func New(opts Options) *Service {
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	now := opts.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	media := opts.Media
	if media == nil {
		media, _ = opts.Renders.(MediaFiles)
	}
	svc := &Service{
		previousBootEpoch:      opts.PreviousBootEpoch,
		bindAdapterOwner:       opts.BindAdapterOwner,
		store:                  opts.Store,
		reader:                 opts.Reader,
		pageReader:             opts.PageReader,
		historicalReader:       opts.HistoricalReader,
		sessions:               opts.Sessions,
		drivers:                opts.Drivers,
		activity:               opts.Activity,
		log:                    log,
		newID:                  opts.NewID,
		now:                    now,
		after:                  opts.After,
		onAccountChanged:       opts.OnAccountChanged,
		recheckAccount:         opts.RecheckAccount,
		prChanged:              opts.PRChanged,
		prCreated:              opts.PRCreated,
		notify:                 opts.Notify,
		resolveNotification:    opts.ResolveNotification,
		repliesNotify:          opts.RepliesNotify,
		v2Orchestrator:         opts.V2Orchestrator,
		turnsDispatched:        opts.TurnsDispatched,
		onCodexCapacityChanged: opts.OnCodexCapacityChanged,
		onModelChanged:         opts.OnModelChanged,
		onEffortChanged:        opts.OnEffortChanged,
		stopProviderHost:       opts.StopProviderHost,
		renders:                opts.Renders,
		media:                  media,
		dataDir:                opts.DataDir,
		skillSharing:           opts.SkillSharingEnabled,
		reconcileOutput:        opts.ReconcileOutputType,
		hibernationEnabled:     opts.HibernationEnabled,
		orchestratorsBypass:    opts.OrchestratorPermissionsFixed,
		versionRefresh:         opts.VersionRefresh,
		sideCleanupStartDelay:  opts.SideCleanupStartDelay,
		controllers:            make(map[domain.SessionID]*Controller),
		adapterControllers:     make(map[adapterGeneration]*Controller),
		handoffInterrupted:     make(map[domain.SessionID]string),
		ownerControllers:       make(map[domain.ConversationOwner]*Controller),
		startConfigs:           make(map[domain.ConversationOwner]StartConfig),
		starting:               make(map[domain.ConversationOwner]startWindow),
		startDrain:             make(map[domain.SessionID]struct{}),
		gates:                  make(map[domain.ConversationOwner]controllerGate),
		intakeGates:            make(map[domain.ConversationOwner]controllerGate),
		probeLocks:             make(map[domain.AgentHarness]*sync.Mutex),
		probed:                 make(map[domain.AgentHarness]ports.ChatCapabilities),
		waking:                 make(map[domain.SessionID]int),
		wakeRuns:               make(map[domain.SessionID]*wakeRun),
		backgroundWakes:        make(map[domain.SessionID]*backgroundWake),
		promptSuggestionSlots:  make(chan struct{}, 2),
	}
	svc.nativeGuard = opts.NativeGuard
	if svc.nativeGuard == nil {
		durable, _ := opts.Store.(ports.SideCompactionStore)
		svc.nativeGuard = NewNativeGuard(durable)
	}
	sideStore := newMemorySideStore()
	sideStore.log = svc.log
	sideStore.durable, _ = opts.Store.(ports.SideCompactionStore)
	sideStore.attachments = attachmentstore.New(opts.DataDir)
	svc.sides = newSideManager(svc, sideStore, opts.AppRunID)
	return svc
}

func (s *Service) controllerGate(owner domain.ConversationOwner) controllerGate {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	gate := s.gates[owner]
	if gate == nil {
		gate = make(controllerGate, 1)
		s.gates[owner] = gate
	}
	return gate
}

func (s *Service) intakeGate(owner domain.ConversationOwner) controllerGate {
	s.gateMu.Lock()
	defer s.gateMu.Unlock()
	gate := s.intakeGates[owner]
	if gate == nil {
		gate = make(controllerGate, 1)
		s.intakeGates[owner] = gate
	}
	return gate
}

func conversationOwner(cfg StartConfig) domain.ConversationOwner {
	if cfg.Owner.Kind != "" && cfg.Owner.ID != "" {
		return cfg.Owner
	}
	return domain.SessionConversationOwner(cfg.SessionID)
}

func providerHostID(cfg StartConfig) domain.SessionID {
	if owner := conversationOwner(cfg); owner.Kind == domain.ConversationOwnerReview {
		return domain.SessionID("review-" + owner.ID)
	}
	return cfg.SessionID
}

// StartConfig opens a controller for a session.
type StartConfig = ports.ChatControllerStart

// liveControllerClaimer claims a generation for a Chat that reconnected to its
// still-running provider and, in the same write, keeps the harness release and
// stale-release mark the replaced generation recorded for that process.
type liveControllerClaimer interface {
	ClaimLiveChatControllerGeneration(ctx context.Context, session domain.SessionID, generation string) error
}

type reviewerConversationStore interface {
	ConversationForReview(context.Context, string) (domain.ConversationRecord, error)
	GetReviewByID(context.Context, string) (domain.Review, bool, error)
}

// claimChatController claims generation for the session. A live reconnect
// keeps the old provider process, so it carries what that process runs in the
// same write as the claim.
func (s *Service) claimChatController(ctx context.Context, id domain.SessionID, generation string, liveReconnect bool) error {
	if claimer, ok := s.store.(liveControllerClaimer); ok && liveReconnect {
		return claimer.ClaimLiveChatControllerGeneration(ctx, id, generation)
	}
	return s.store.ClaimChatControllerGeneration(ctx, id, generation)
}

// ControllerCommit is the conversation state committed by ControllerReady.
// Carrying it back across the callback avoids a fallible database read after an
// irreversible ownership transfer.
type ControllerCommit = ports.ChatControllerCommit

func conversationReconnectedLive(conv ports.ChatConversation) bool {
	reconnected, ok := conv.(ports.ChatLiveReconnector)
	return ok && reconnected.ReconnectedLive()
}

func controllerStartResult(
	controller *Controller,
	providerBoundary *domain.ConversationBranch,
	commitProviderHistory func(context.Context) error,
) StartResult {
	return StartResult{
		LiveReconnect:          conversationReconnectedLive(controller.conv),
		ProviderConversationID: controller.ProviderConversationID(),
		ControllerGeneration:   controller.Generation(),
		Conversation:           controller.conversation,
		ProviderBoundary:       providerBoundary,
		CommitProviderHistory:  commitProviderHistory,
	}
}

func notifyControllerReady(
	cfg StartConfig,
	controller *Controller,
	providerBoundary *domain.ConversationBranch,
	commitProviderHistory func(context.Context) error,
) (ControllerCommit, error) {
	if cfg.ControllerReady == nil {
		return ControllerCommit{}, nil
	}
	commit, err := cfg.ControllerReady(controllerStartResult(
		controller, providerBoundary, commitProviderHistory,
	))
	if err != nil {
		return ControllerCommit{}, errors.Errorf("commit chat controller: %w", err)
	}
	return commit, nil
}

// claudeAutoCompactWindowEnv is the token count at which Claude Code compacts on its own.
const claudeAutoCompactWindowEnv = "CLAUDE_CODE_AUTO_COMPACT_WINDOW"

// openCodeConfigContentEnv is OpenCode's inline config, merged over its config files.
const openCodeConfigContentEnv = "OPENCODE_CONFIG_CONTENT"

// withOpenCodeAutoCompactOff returns a copy of env whose inline OpenCode config
// turns compaction off.
func withOpenCodeAutoCompactOff(env map[string]string) (map[string]string, error) {
	content, err := openCodeConfigWithoutAutoCompact(env[openCodeConfigContentEnv])
	if err != nil {
		return nil, errors.Errorf("turn off OpenCode auto-compaction: %w", err)
	}
	out := make(map[string]string, len(env)+1)
	for key, value := range env {
		out[key] = value
	}
	out[openCodeConfigContentEnv] = content
	return out, nil
}

// openCodeConfigWithoutAutoCompact returns the project's inline OpenCode config
// with compaction.auto set false, keeping everything else it sets.
func openCodeConfigWithoutAutoCompact(content string) (string, error) {
	config := map[string]any{}
	if strings.TrimSpace(content) != "" {
		if err := json.Unmarshal([]byte(content), &config); err != nil {
			return "", errors.Errorf("%s must be a JSON object: %w", openCodeConfigContentEnv, err)
		}
		if config == nil {
			config = map[string]any{}
		}
	}
	compaction, ok := config["compaction"].(map[string]any)
	if !ok {
		compaction = map[string]any{}
	}
	compaction["auto"] = false
	config["compaction"] = compaction
	out, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// openCodeConfigWithAutoCompactRestored undoes openCodeConfigWithoutAutoCompact,
// leaving OpenCode's own default. Content it cannot read is returned unchanged.
func openCodeConfigWithAutoCompactRestored(content string) string {
	var config map[string]any
	if err := json.Unmarshal([]byte(content), &config); err != nil || config == nil {
		return content
	}
	compaction, ok := config["compaction"].(map[string]any)
	if !ok || compaction["auto"] != false {
		return content
	}
	delete(compaction, "auto")
	if len(compaction) == 0 {
		delete(config, "compaction")
	}
	out, err := json.Marshal(config)
	if err != nil {
		return content
	}
	return string(out)
}

func cloneStartConfig(cfg StartConfig) StartConfig {
	cloned := cfg
	if cfg.ReviewerSettings != nil {
		selection := *cfg.ReviewerSettings
		cloned.ReviewerSettings = &selection
	}
	cloned.Env = make(map[string]string, len(cfg.Env))
	for key, value := range cfg.Env {
		cloned.Env[key] = value
	}
	cloned.AdditionalDirectories = append([]string(nil), cfg.AdditionalDirectories...)
	cloned.MCPServers = make([]ports.ChatMCPServerConfig, len(cfg.MCPServers))
	for index, server := range cfg.MCPServers {
		cloned.MCPServers[index] = cloneMCPServerConfig(server)
	}
	return cloned
}

func cloneMCPServerConfig(server ports.ChatMCPServerConfig) ports.ChatMCPServerConfig {
	server.Args = append([]string(nil), server.Args...)
	env := make(map[string]string, len(server.Env))
	for key, value := range server.Env {
		env[key] = value
	}
	server.Env = env
	headers := make(map[string]string, len(server.Headers))
	for key, value := range server.Headers {
		headers[key] = value
	}
	server.Headers = headers
	if server.Relay != nil {
		relay := cloneMCPServerConfig(*server.Relay)
		server.Relay = &relay
	}
	return server
}

// settleOrphanedWork closes abandoned provider work before restarting a controller.
// A cleanup failure is logged so the session can still reopen.
func (s *Service) settleOrphanedWork(ctx context.Context, session domain.SessionID, conversationID string) {
	if s.beforeOrphanSettlement != nil {
		s.beforeOrphanSettlement()
	}
	now := s.now()
	if err := s.store.SettleOrphanedTurns(ctx, session, now); err != nil {
		s.log.Error("chat start: settle orphaned turns", "session", session, "error", err)
	}
	s.failOrphanedRequests(ctx, session, conversationID, now)
}

// failOrphanedRequests closes the approvals and questions a previous controller
// left pending. Best-effort, like settleOrphanedWork.
func (s *Service) failOrphanedRequests(ctx context.Context, session domain.SessionID, conversationID string, now time.Time) {
	// An approval left pending can never be answered: the provider call it was
	// blocking died with the process that was holding it.
	if err := s.store.FailPendingApprovals(ctx, conversationID, now); err != nil {
		s.log.Error("chat start: close pending approvals", "session", session, "error", err)
	}
	if err := s.store.FailPendingInputs(ctx, conversationID, now); err != nil {
		s.log.Error("chat start: close pending input requests", "session", session, "error", err)
	}
}

// applyConversationSettings overlays a conversation's durable choices onto the
// launch config of a provider that continues it. A chosen model and approval
// mode win over what the session was spawned with; effort follows the
// conversation outright, since an empty effort is itself the choice of the
// provider default.
func applyConversationSettings(cfg *StartConfig, settings domain.ConversationSettings) {
	if settings.Model != "" {
		cfg.Model = settings.Model
	}
	cfg.Effort = settings.ReasoningEffort
	if settings.ApprovalMode != "" {
		cfg.Permissions = settings.ApprovalMode
	}
}

// Start launches or resumes the Chat controller for a session.
//
// A resume that fails is reported as a failure rather than quietly becoming a new
// conversation: presenting unrelated history as continuous is worse than an error
// the user can act on.
//
// Resume, wake and asynchronous spawn all start here, so the session reads as
// starting for the whole call, including the wait for its gate.
func (s *Service) Start(ctx context.Context, cfg StartConfig) (*Controller, error) {
	owner := conversationOwner(cfg)
	s.mu.Lock()
	window := s.starting[owner]
	if window.count == 0 {
		s.nextStartToken++
		window.token = s.nextStartToken
	}
	window.count++
	s.starting[owner] = window
	s.mu.Unlock()
	gate := s.controllerGate(owner)
	if err := gate.lock(ctx); err != nil {
		s.endStart(owner, cfg.SessionID, false, false)
		return nil, err
	}
	controller, err := s.startLocked(ctx, cfg)
	drain := s.endStart(owner, cfg.SessionID, true, err == nil)
	gate.unlock()
	if drain && controller != nil {
		s.drainAfterStart(ctx, cfg.SessionID, controller)
	}
	return controller, err
}

func (s *Service) endStart(owner domain.ConversationOwner, id domain.SessionID, entered, succeeded bool) bool {
	if entered {
		gate := s.intakeGate(owner)
		gate <- struct{}{}
		defer gate.unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	window := s.starting[owner]
	window.count--
	if window.count == 0 {
		delete(s.starting, owner)
	} else {
		if entered {
			s.nextStartToken++
			window.token = s.nextStartToken
		}
		s.starting[owner] = window
	}
	if succeeded && owner.Kind == domain.ConversationOwnerSession {
		_, drain := s.startDrain[id]
		delete(s.startDrain, id)
		return drain
	}
	return false
}

// controllerStarting reports a session whose controller is being started and
// has no live controller yet.
func (s *Service) controllerStarting(id domain.SessionID) bool {
	return s.startToken(id) != 0
}

func (s *Service) startToken(id domain.SessionID) uint64 {
	s.mu.RLock()
	token := s.starting[domain.SessionConversationOwner(id)].token
	s.mu.RUnlock()
	if token != 0 && s.HasLiveChatController(id) {
		return 0
	}
	return token
}

func (s *Service) markStartDrain(id domain.SessionID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startDrain[id] = struct{}{}
}

// drainAfterStart sends the head of the durable queue once a controller is live.
func (s *Service) drainAfterStart(ctx context.Context, id domain.SessionID, controller *Controller) {
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := controller.drainOne(drainCtx, true); err != nil {
		s.log.Warn("chat start: drain queued input", "session", id, "error", err)
	}
}

// startLocked is the launch implementation shared by ordinary starts and the
// provider-switch saga. Callers must hold the typed controller gate.
func (s *Service) startLocked(ctx context.Context, cfg StartConfig) (*Controller, error) {
	startedAt := s.now()
	s.mu.Lock()
	if s.shutdownQuiescing {
		s.mu.Unlock()
		return nil, ports.ErrChatShutdownNotSettled
	}
	s.startingControllers++
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.startingControllers--; s.mu.Unlock() }()

	owner := conversationOwner(cfg)
	if cfg.ReviewerSettings != nil && (owner.Kind != domain.ConversationOwnerReview || cfg.ReviewerSettings.Validate() != nil) {
		return nil, ports.ErrAgentSettingsInvalid
	}
	if owner.Kind == domain.ConversationOwnerReview {
		cfg.ReadOnly = true
	}
	fixedPermissions, permissionsFixed, err := s.fixedOrchestratorPermissions(ctx, cfg)
	if err != nil {
		return nil, err
	}
	chosenPermissions := cfg.Permissions
	if permissionsFixed {
		cfg.Permissions = fixedPermissions
	}
	// A V2 orchestrator coordinates workers; the code and its edits are theirs.
	// It may not change a repo or publish; other tools and commands run (localshell.Policy).
	writesOnlyArtifacts, err := s.orchestratorWritesOnlyArtifacts(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if writesOnlyArtifacts {
		cfg.NoFileEdits = true
	}
	if cfg.Kind == domain.KindSubagent && s.sessions != nil && (cfg.ProviderConversationID == "" || cfg.ForkFirstStart) {
		if cfg.Permissions, err = s.subagentModeOutsideV2(ctx, cfg); err != nil {
			return nil, err
		}
		chosenPermissions = cfg.Permissions
	}
	if cfg.HistoryMode > ports.ChatHistoryDeferred {
		return nil, errors.New("invalid Chat history mode")
	}
	if handoff := cfg.ProviderHandoff; handoff != nil {
		if handoff.BoundaryID == "" || cfg.ProviderConversationID == "" || cfg.ControllerReady == nil ||
			(cfg.HistoryMode == ports.ChatHistoryDeferred) || (cfg.ProviderScopeID != "" && cfg.ProviderScopeID != handoff.BoundaryID) {
			return nil, errors.New("incomplete native Chat handoff reservation")
		}
		cfg.ProviderScopeID = handoff.BoundaryID
		cfg.HistoryMode = ports.ChatHistoryRequired
	}

	replayCheckpoint := nativeHistoryCheckpoint{harness: cfg.Harness}
	nativeEvidence := ""
	importingHistory := false
	if cfg.HistoryMode == ports.ChatHistoryRequired {
		if s.sessions == nil {
			return nil, errors.New("native history replay requires a session reader")
		}
		rec, found, err := s.sessions.GetSession(ctx, cfg.SessionID)
		if err != nil {
			return nil, errors.Errorf("read native history checkpoint: %w", err)
		}
		if !found {
			return nil, ports.ErrSessionNotFound
		}
		importingHistory = rec.NeedsImportResume()
		nativeEvidence = rec.Metadata.NativeCheckpointEvidence
		replayCheckpoint.latestUserPromptAt = rec.Metadata.LatestUserPromptAt
		replayCheckpoint.latestAssistantUpdateAt = rec.Metadata.LatestAssistantUpdateAt
		checkpointState := rec.Metadata.ConversationCheckpointState
		if checkpointState == "" {
			checkpointState = domain.ConversationCheckpointLegacy
		}
		trustedProvenance := checkpointState.Trusted() &&
			rec.Metadata.ConversationCheckpointGeneration != "" &&
			rec.Metadata.ConversationCheckpointNativeID != ""
		trusted := trustedProvenance &&
			rec.Metadata.ConversationCheckpointNativeID == cfg.ProviderConversationID
		if rec.Harness == domain.HarnessClaudeCode && trustedProvenance && nativeEvidence == "" {
			replayCheckpoint.hardMismatches = append(replayCheckpoint.hardMismatches, ports.ChatHistoryMismatchUnsettledBoundary)
		}
		if rec.Metadata.ConversationCheckpointUnsettled ||
			(checkpointState == domain.ConversationCheckpointComplete &&
				strings.TrimSpace(rec.Metadata.LatestUserPrompt) == "" &&
				strings.TrimSpace(rec.Metadata.LatestAssistantUpdate) != "") {
			// A Stop without its prompt/turn identity cannot be matched safely by
			// text: two turns may have identical answers. This hard gate is never
			// waived by provider-history recovery.
			replayCheckpoint.hardMismatches = append(replayCheckpoint.hardMismatches,
				ports.ChatHistoryMismatchUnsettledBoundary)
		}
		switch {
		case trustedProvenance && !trusted:
			// A trusted checkpoint belongs to one exact provider-native thread.
			// Explicit provider-history consent can waive ambiguous legacy text,
			// never an identity boundary such as /clear selecting a new thread.
			replayCheckpoint.hardMismatches = append(replayCheckpoint.hardMismatches,
				ports.ChatHistoryMismatchNativeIdentity)
		case trusted:
			replayCheckpoint.providerTurnID = rec.Metadata.ConversationCheckpointTurnID
			replayCheckpoint.latestUserPrompt = strings.TrimSpace(rec.Metadata.LatestUserPrompt)
			replayCheckpoint.userMismatch = ports.ChatHistoryMismatchTrustedUserText
			if checkpointState == domain.ConversationCheckpointComplete {
				replayCheckpoint.completedUserPrompt = true
				replayCheckpoint.latestAssistantUpdate = strings.TrimSpace(rec.Metadata.LatestAssistantUpdate)
				replayCheckpoint.assistantMismatch = ports.ChatHistoryMismatchTrustedAssistantText
			}
		case cfg.HistoryPolicy != domain.SessionInterfaceTransitionHistoryProvider:
			// Coordination does not erase preceding human text. Its old state
			// format did not preserve that text's trust; like legacy provenance,
			// bypassing it requires explicit provider-history consent.
			replayCheckpoint.latestUserPrompt = strings.TrimSpace(rec.Metadata.LatestUserPrompt)
			replayCheckpoint.latestAssistantUpdate = strings.TrimSpace(rec.Metadata.LatestAssistantUpdate)
			replayCheckpoint.userMismatch = ports.ChatHistoryMismatchUntrustedUserText
			replayCheckpoint.assistantMismatch = ports.ChatHistoryMismatchUntrustedAssistantText
		}
	}

	s.mu.RLock()
	existing := s.ownerControllers[owner]
	s.mu.RUnlock()
	if existing != nil && cfg.ProviderSwitch == nil {
		if existing.State() != ports.ChatControllerStopped {
			return existing, nil
		}
		// A stopped event can reach the UI before the projector finishes its final
		// durable cleanup and the registry goroutine releases the entry. Never hand
		// that dead controller back as a successful resume. Wait for its stream to
		// finish, then remove only that generation before opening the replacement.
		select {
		case <-existing.stopped:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		s.mu.Lock()
		if current := s.ownerControllers[owner]; current == existing {
			delete(s.ownerControllers, owner)
			if owner.Kind == domain.ConversationOwnerSession {
				delete(s.controllers, cfg.SessionID)
			}
		}
		s.mu.Unlock()
	}

	driver, err := s.drivers.Driver(cfg.Harness)
	if err != nil {
		return nil, errors.Errorf("chat driver for %s: %w", cfg.Harness, err)
	}
	resume := driver.Resume
	if cfg.ReconnectOnly {
		reconnector, ok := driver.(ports.ChatDriverReconnector)
		if !ok || cfg.ProviderConversationID == "" {
			return nil, ports.ErrChatHostNotRunning
		}
		resume = reconnector.Reconnect
	}
	if nativeEvidence != "" {
		for _, mismatch := range replayCheckpoint.hardMismatches {
			if mismatch == ports.ChatHistoryMismatchNativeIdentity {
				return nil, &ports.ChatHistoryUnsettledError{Dimensions: replayCheckpoint.hardMismatches}
			}
		}
		verifier, ok := driver.(ports.NativeCheckpointVerifier)
		if !ok {
			return nil, &ports.ChatHistoryUnsettledError{Dimensions: []ports.ChatHistoryMismatchDimension{ports.ChatHistoryMismatchUnsettledBoundary}}
		}
		boundary, verifyErr := verifyNativeCheckpoint(ctx, verifier, ports.NativeCheckpointRequest{
			ProviderConversationID: cfg.ProviderConversationID, Env: cfg.Env, Evidence: nativeEvidence,
		})
		if verifyErr != nil {
			return nil, verifyErr
		}
		// The provider proved every retained observation against exact native
		// ancestry. Replace the hook-inferred text pair, not AO's high-water gate
		// (which is populated later from the durable conversation).
		verified := nativeHistoryCheckpoint{nativeBoundary: &boundary}
		// Native Stop evidence does not waive a legacy/coordination prompt that
		// strict policy still requires. Only explicit provider-history consent
		// may drop those untrusted text dimensions.
		if replayCheckpoint.userMismatch == ports.ChatHistoryMismatchUntrustedUserText {
			verified.latestUserPrompt = replayCheckpoint.latestUserPrompt
			verified.latestAssistantUpdate = replayCheckpoint.latestAssistantUpdate
			verified.userMismatch = replayCheckpoint.userMismatch
			verified.assistantMismatch = replayCheckpoint.assistantMismatch
		}
		verified.harness = cfg.Harness
		replayCheckpoint = verified
	}

	var caps ports.ChatCapabilities
	if cfg.ProviderConversationID == "" {
		caps, err = s.driverCapabilities(ctx, cfg.Harness, driver)
		if err != nil {
			return nil, err
		}
		if err := chatAdmissionError(driver, cfg.Harness, caps, cfg.Permissions); err != nil {
			return nil, err
		}
	}

	// One read of the session serves every first-controller decision below. A
	// provisioning retry is not necessarily the first controller: only durable
	// controller ownership or provider history proves work was dispatched.
	var sessionRecord domain.SessionRecord
	sessionFound := false
	if s.sessions != nil {
		var readErr error
		sessionRecord, sessionFound, readErr = s.sessions.GetSession(ctx, cfg.SessionID)
		if readErr != nil {
			return nil, errors.Errorf("read chat session before start: %w", readErr)
		}
	}
	firstController := sessionFound && sessionRecord.ProvisionState.IsProvisioning() &&
		sessionRecord.Metadata.ControllerGeneration == "" && sessionRecord.Metadata.ProviderConversationID == ""

	scope := domain.ConversationScopeSession
	if cfg.Kind == domain.KindOrchestrator {
		scope = domain.ConversationScopeProject
	}
	now := s.now()
	var resetBoundary domain.ConversationActivity
	freshProjectContext := scope == domain.ConversationScopeProject &&
		cfg.ProviderConversationID == "" && cfg.ProviderSwitch == nil
	if freshProjectContext {
		detail, marshalErr := json.Marshal(map[string]string{
			"event":  "context.reset",
			"reason": "native conversation was unavailable",
		})
		if marshalErr != nil {
			return nil, errors.Errorf("encode fresh context boundary: %w", marshalErr)
		}
		resetBoundary = domain.ConversationActivity{
			ID:             s.newID(),
			Kind:           domain.ActivityKindSystem,
			Status:         domain.ActivityStatusCompleted,
			Summary:        "Agent context reset.",
			Detail:         detail,
			ProviderItemID: domain.ConversationContextResetProviderItemID(cfg.SessionID),
		}
	}
	conversationID := s.newID()
	var conversation domain.ConversationRecord
	if owner.Kind == domain.ConversationOwnerReview {
		if cfg.ProviderHandoff != nil || owner.ID == "" {
			return nil, errors.New("reviewer chat does not support provider handoff")
		}
		conversation, err = s.store.CreateReviewConversation(ctx, conversationID, owner.ID, cfg.ProjectID, cfg.SessionID, now)
	} else if cfg.ProviderHandoff != nil {
		// Read the observed owner without rebinding it. Provider I/O can fail;
		// ownership changes only with the prepared history's lifecycle commit.
		handoff := cfg.ProviderHandoff
		conversation, err = s.store.ConversationForSession(ctx, handoff.PreviousSessionID)
		if err == nil && (conversation.ID != handoff.ConversationID ||
			conversation.ActiveBranchID != handoff.PreviousBranchID || conversation.LatestSequence != handoff.PreviousSequence) {
			err = errors.New("native Chat handoff conversation changed")
		}
	} else if providerSwitch := cfg.ProviderSwitch; providerSwitch != nil {
		conversation, err = s.store.ConversationForSession(ctx, cfg.SessionID)
		if err == nil && (conversation.ID != providerSwitch.ConversationID ||
			conversation.ActiveBranchID != providerSwitch.SourceBranchID ||
			conversation.LatestSequence != providerSwitch.SourceSequence) {
			err = errors.New("provider switch conversation changed")
		}
	} else if freshProjectContext && firstController {
		// What the user typed while this orchestrator provisioned waits in a
		// session-scoped row. It moves to the project conversation with the rebind
		// (#6523); a later controller must not replay it.
		conversation, err = s.store.CreateProjectConversationAdoptingQueue(
			ctx, conversationID, cfg.ProjectID, cfg.SessionID, resetBoundary, now)
	} else if freshProjectContext {
		conversation, err = s.store.CreateProjectConversationWithContextReset(
			ctx, conversationID, cfg.ProjectID, cfg.SessionID, resetBoundary, now)
	} else if scope == domain.ConversationScopeProject &&
		cfg.ProviderConversationID != "" && cfg.ProviderScopeID != "" {
		// A coordinator-reserved provider boundary is an ownership transfer, not
		// permission to steal a project narrative from a newer orchestrator.
		// Require the durable current_session_id proof the coordinator observed;
		// ControllerReady/CommitChatSpawn rechecks it after provider I/O.
		conversation, err = s.store.ConversationForSession(ctx, cfg.SessionID)
	} else if cfg.ProviderConversationID != "" {
		conversation, err = s.store.OpenNativeConversation(
			ctx, conversationID, scope, cfg.ProjectID, cfg.SessionID, now)
	} else {
		conversation, err = s.store.CreateConversation(
			ctx, conversationID, scope, cfg.ProjectID, cfg.SessionID, now)
	}
	if err != nil {
		return nil, errors.Errorf("open conversation: %w", err)
	}
	var repairedBranch domain.ConversationBranch
	var restoredProviderOwner bool
	if cfg.ProviderHandoff == nil && cfg.ProviderSwitch == nil && owner.Kind != domain.ConversationOwnerReview {
		repairedBranch, restoredProviderOwner, err = s.store.RepairIncompleteConversationEdit(
			ctx, cfg.SessionID, conversation.ID, s.now())
		if err != nil {
			return nil, errors.Errorf("repair incomplete conversation edit: %w", err)
		}
	}
	if repairedBranch.ID != "" {
		conversation.ActiveBranchID = repairedBranch.ID
		// An ordinary restart was handed the abandoned child's provider handle.
		// A coordinator-supplied scope belongs to a pending provider boundary (for
		// example, agent switching) and must keep its independently reserved handle.
		if restoredProviderOwner && cfg.ProviderScopeID == "" {
			cfg.ProviderConversationID = repairedBranch.ProviderConversationID
		}
	}
	activeBranch, err := s.store.ConversationBranch(ctx, conversation.ID, conversation.ActiveBranchID)
	if err != nil {
		return nil, errors.Errorf("load active conversation branch: %w", err)
	}
	if note := strings.TrimSpace(cfg.ForkHandoffNote); note != "" && cfg.ProviderSwitch == nil && activeBranch.HandoffNote == "" {
		keeper, ok := s.store.(forkHandoffNoteKeeper)
		if !ok {
			return nil, errors.New("chat start: store can't keep a fork's copied conversation")
		}
		if err := keeper.SetConversationBranchHandoffNote(ctx, conversation.ID, activeBranch.ID, note); err != nil {
			return nil, errors.Errorf("keep fork's copied conversation: %w", err)
		}
		activeBranch.HandoffNote = note
	}
	providerScopeID := activeBranch.ProviderScopeID
	providerHandleOwnedByActiveBranch := true
	if cfg.ProviderScopeID != "" {
		providerScopeID = cfg.ProviderScopeID
		providerHandleOwnedByActiveBranch = providerScopeID == activeBranch.ProviderScopeID
	}
	// A running provider turn also proves dispatch; queued-only intake must
	// survive a failed first drain.
	queuedBeforeFirstController := false
	preserveUndispatchedQueue := false
	settingsAccount := s.settingsAccountBeforeLaunch(ctx, cfg.SessionID, cfg.Harness)
	executionAccount := settingsAccount
	if selected, ok := ports.AgentAccountFromContext(ctx); ok {
		if provider, managed := domain.AgentAccountProviderFor(cfg.Harness); managed && selected.Provider == provider && selected.AccountID != "" {
			executionAccount = selected.AccountID
		}
	}
	waking := s.isWaking(cfg.SessionID)
	committedAccountMove := false
	if sessionFound && !sessionRecord.IsTerminated && owner.Kind == domain.ConversationOwnerSession &&
		settingsAccount != "" && settingsAccount == executionAccount && sessionRecord.Metadata.ControllerGeneration != "" &&
		cfg.ProviderSwitch == nil && cfg.ProviderHandoff == nil && providerHandleOwnedByActiveBranch &&
		activeBranch.SessionID == cfg.SessionID && cfg.ProviderConversationID != "" &&
		cfg.ProviderConversationID == sessionRecord.Metadata.ProviderConversationID &&
		cfg.ProviderConversationID == activeBranch.ProviderConversationID {
		var err error
		committedAccountMove, err = s.committedAccountMove(ctx, cfg.SessionID, executionAccount, cfg.ProviderConversationID)
		if err != nil {
			return nil, fmt.Errorf("read account move before starting Chat: %w", err)
		}
	}
	if committedAccountMove {
		waking = true
		// The durable binding survived even if the daemon died before the
		// transition's first drain. Let Start wake that same durable queue.
		s.markStartDrain(cfg.SessionID)
	}
	if s.stoppedForLaunchChange(cfg.SessionID) {
		waking = true
	}
	// A session whose move to a new harness release failed kept its queued
	// messages for this start, the way a wake does (see versionSwitchFailed).
	if sessionFound && sessionRecord.StaleBinary != nil && sessionRecord.StaleBinary.SwitchFailedAt != nil {
		waking = true
	}
	if sessionFound && s.accountMoveAwaitingTarget(ctx, cfg.SessionID) {
		waking = true
	}
	if sessionFound && !waking && owner.Kind == domain.ConversationOwnerSession && cfg.ProviderConversationID == sessionRecord.Metadata.ProviderConversationID {
		move, err := s.ownedVersionMove(ctx, sessionRecord)
		if err != nil {
			return nil, errors.Errorf("read version move before chat start: %w", err)
		}
		waking = move != nil
	}
	hadProviderHistory := false
	if sessionFound && (sessionRecord.ProvisionState.IsProvisioning() || waking) {
		hadProviderHistory = sessionRecord.Metadata.ProviderConversationID != ""
		running, listErr := s.store.ListVisibleRunningTurnProviderIDs(ctx, conversation.ID)
		if listErr != nil {
			return nil, errors.Errorf("read running chat turns before start: %w", listErr)
		}
		queuedBeforeFirstController = firstController && len(running) == 0
		preserveUndispatchedQueue = len(running) == 0 && (sessionRecord.ProvisionState.IsProvisioning() || waking)
	}
	// A switch to another agent starts under the same session, so the start below
	// would settle the chat's queued messages as work a dead controller left. The
	// switch says when they are not that: they are what a failed turn's queue hold
	// kept waiting (a usage limit), and they go on to the new agent with the chat.
	// The switch decides this before starting a new provider branch.
	switchKeepsQueue := sessionFound && cfg.ProviderSwitch != nil && cfg.ProviderSwitch.KeepQueue
	if switchKeepsQueue {
		preserveUndispatchedQueue = true
	}
	providerBoundaryID := ""
	if cfg.ProviderSwitch != nil {
		providerBoundaryID = s.newID()
		providerScopeID = providerBoundaryID
		providerHandleOwnedByActiveBranch = false
	} else if !providerHandleOwnedByActiveBranch {
		providerBoundaryID = providerScopeID
	} else if cfg.ProviderConversationID == "" && cfg.ProviderScopeID == "" &&
		// An inherited branch belongs to the previous orchestrator even if it
		// never recorded a provider thread. This session's queued intake is new.
		(activeBranch.SessionID != cfg.SessionID || activeBranch.ProviderConversationID != "" || hadProviderHistory ||
			(!preserveUndispatchedQueue && conversation.LatestSequence > 0)) {
		// This conversation already owns provider history, but the caller proved it
		// cannot resume that provider thread. Reserve the next provider boundary
		// before connect so every opaque id emitted by the fresh process is born in
		// the same namespace that ControllerReady will durably publish.
		providerBoundaryID = s.newID()
		providerScopeID = providerBoundaryID
		providerHandleOwnedByActiveBranch = false
	}
	if cfg.ProviderConversationID != "" && providerHandleOwnedByActiveBranch {
		if activeBranch.ProviderConversationID != "" &&
			activeBranch.ProviderConversationID != cfg.ProviderConversationID {
			// Retrying cannot change either handle, so this is a resume failure
			// the user must act on, not an internal error.
			return nil, errors.Errorf("%w: active conversation branch provider handle %q does not match session handle %q",
				ports.ErrChatResumeFailed, activeBranch.ProviderConversationID, cfg.ProviderConversationID)
		}
	}
	// A new conversation starts with the auto-compaction picked for it; the
	// block below that records its first settings saves it. Fast mode is
	// seeded above from the durable AgentFastMode choice.
	if cfg.ProviderConversationID == "" && cfg.ProviderSwitch == nil {
		if cfg.AutoCompactWindow != "" {
			conversation.Settings.AutoCompactWindow = cfg.AutoCompactWindow
		}
	}
	// A switch to Claude Code or OpenCode sets its auto-compaction, Auto (empty) included.
	if cfg.ProviderSwitch != nil && (cfg.Harness == domain.HarnessClaudeCode || domain.CanTurnOffAutoCompact(cfg.Harness)) {
		// The switch's config is the source's, which may still carry what AO set
		// for an earlier start: Claude Code's window, or OpenCode's compaction
		// turned off. Drop that so the new choice, Auto included, is what starts;
		// a project's own window stays.
		if previous := domain.AutoCompactTokens[conversation.Settings.AutoCompactWindow]; previous > 0 &&
			cfg.Env[claudeAutoCompactWindowEnv] == fmt.Sprint(previous) {
			cfg.Env = cloneStartConfig(cfg).Env
			delete(cfg.Env, claudeAutoCompactWindowEnv)
		}
		if content, ok := cfg.Env[openCodeConfigContentEnv]; ok && conversation.Settings.AutoCompactWindow == domain.AutoCompactOff {
			cfg.Env = cloneStartConfig(cfg).Env
			cfg.Env[openCodeConfigContentEnv] = openCodeConfigWithAutoCompactRestored(content)
		}
		conversation.Settings.AutoCompactWindow = cfg.ProviderSwitch.AutoCompactWindow
	}
	// Claude Code reads its compaction window when it starts. Auto leaves any
	// window the project's environment sets. The map is copied because the
	// caller's may be the one saved for later restarts.
	if tokens := domain.AutoCompactTokens[conversation.Settings.AutoCompactWindow]; cfg.Harness == domain.HarnessClaudeCode && tokens > 0 {
		cfg.Env = cloneStartConfig(cfg).Env
		cfg.Env[claudeAutoCompactWindowEnv] = fmt.Sprint(tokens)
	}
	// A frozen reviewer pass owns its settings even while resuming the same
	// native history. Nil keeps legacy/worker conversation restore semantics.
	if selection := cfg.ReviewerSettings; selection != nil {
		cfg.Model, cfg.Effort, cfg.FastMode = string(selection.Model), string(selection.Effort), selection.FastMode
	}
	// OpenCode reads its compaction setting from its config when it starts; Auto
	// leaves whatever the project's config says.
	// The environment a persistent host prepares at launch replaces this one, so it
	// is turned off there too.
	compactionOff := conversation.Settings.AutoCompactWindow == domain.AutoCompactOff && domain.CanTurnOffAutoCompact(cfg.Harness)
	if compactionOff {
		env, err := withOpenCodeAutoCompactOff(cfg.Env)
		if err != nil {
			return nil, err
		}
		cfg.Env = env
	}
	// A fork's first start resumes the provider conversation copied for it,
	// into a conversation with no settings saved yet: it starts with the
	// session's, as a new conversation does, not with empty ones.
	if cfg.ReviewerSettings == nil && cfg.ProviderConversationID != "" && cfg.ForkFirstStart && cfg.ProviderSwitch == nil {
		conversation.Settings.Model = cfg.Model
		conversation.Settings.ReasoningEffort = cfg.Effort
		if err := s.saveStartSettings(ctx, &conversation, chosenPermissions, cfg.Permissions); err != nil {
			return nil, errors.Errorf("record initial conversation settings: %w", err)
		}
	}
	// Conversation settings are durable user choices. Restore the selected
	// model when rebuilding a controller after a daemon restart; the caller's
	// session default must not silently replace it.
	restoringSettings := cfg.ReviewerSettings == nil && cfg.ProviderConversationID != ""
	modeChanged := restoringSettings && !permissionsFixed && restoreReplacedMode(&conversation)
	if cfg.ReviewerSettings == nil && cfg.ProviderConversationID != "" && conversation.Settings.Model != "" {
		cfg.Model = conversation.Settings.Model
	}
	if cfg.ReviewerSettings == nil && cfg.ProviderConversationID != "" {
		cfg.Effort = conversation.Settings.ReasoningEffort
	}
	if cfg.ReviewerSettings == nil && cfg.ProviderConversationID != "" {
		cfg.FastMode = conversation.Settings.AgentFastMode
	}
	if cfg.FastMode == "" {
		cfg.FastMode = domain.AgentFastDefault
	}
	if cfg.ReviewerSettings == nil && cfg.ProviderConversationID != "" && conversation.Settings.ApprovalMode != "" {
		cfg.Permissions = conversation.Settings.ApprovalMode
	}
	if restoringSettings {
		// A V2 orchestrator's saved mode gives way to the fixed one, and is saved
		// so every reader agrees. The user's own returns once nothing fixes it.
		if permissionsFixed && conversation.Settings.ApprovalMode != fixedPermissions {
			cfg.Permissions = fixedPermissions
			modeChanged = true
		}
		if modeChanged {
			// A provider still running from before was launched in the old mode,
			// and some agents (Cursor, Grok) refuse to be adopted in another one.
			// Stop it so this resume launches a fresh one in the new mode.
			if s.stopProviderHost != nil {
				if err := s.stopProviderHost(ctx, cfg.SessionID); err != nil {
					return nil, errors.Errorf("stop provider before changing orchestrator permissions: %w", err)
				}
			}
			if permissionsFixed {
				conversation.Settings.ApprovalMode = fixedPermissions
				err = s.store.FixConversationApprovalMode(ctx, conversation.ID, fixedPermissions, s.now())
			} else {
				err = s.store.SetConversationSettings(ctx, conversation.ID, conversation.Settings, s.now())
			}
			if err != nil {
				return nil, errors.Errorf("record orchestrator permissions: %w", err)
			}
			if cfg.ReconnectOnly {
				// The provider it would reconnect to is gone; the next start launches
				// one. Close what the stopped provider left open first.
				s.settleOrphanedWork(ctx, cfg.SessionID, conversation.ID)
				return nil, errors.Errorf("%w: %w", ports.ErrChatHostNotRunning, ports.ErrChatLaunchChanged)
			}
		}
	}
	if cfg.ProviderConversationID == "" {
		if err := chatAdmissionError(driver, cfg.Harness, caps, cfg.Permissions); err != nil {
			return nil, err
		}
	}
	if cfg.ProviderConversationID == "" || cfg.ReviewerSettings != nil {
		conversation.Settings.Model = cfg.Model
		conversation.Settings.ReasoningEffort = cfg.Effort
		conversation.Settings.AgentFastMode = cfg.FastMode
		conversation.Settings.FastMode = cfg.FastMode == domain.AgentFastOn
		conversation.Settings.ApprovalMode = cfg.Permissions
		// A switch target's settings are saved by the switch's commit.
		if cfg.ProviderSwitch == nil && (cfg.Harness != domain.HarnessAgy || providerBoundaryID == "" || cfg.ControllerReady == nil) {
			if err := s.saveStartSettings(ctx, &conversation, chosenPermissions, cfg.Permissions); err != nil {
				return nil, errors.Errorf("record initial conversation settings: %w", err)
			}
		}
	}

	generation := strings.TrimSpace(cfg.ControllerGeneration)
	if generation == "" {
		generation = s.newID()
	}
	cfg.Env, err = s.settingsLaunchEnvironment(ctx, cfg, generation, cfg.Env)
	if err != nil {
		return nil, err
	}
	var prepareEnv func(context.Context) (map[string]string, error)
	if cfg.PrepareControllerEnv != nil {
		prepareEnv = func(prepareCtx context.Context) (map[string]string, error) {
			env, prepareErr := cfg.PrepareControllerEnv(prepareCtx, cfg.ExpectedControllerOwner)
			if prepareErr != nil {
				return nil, errors.Errorf("prepare chat controller environment: %w", prepareErr)
			}
			if compactionOff {
				if env, prepareErr = withOpenCodeAutoCompactOff(env); prepareErr != nil {
					return nil, prepareErr
				}
			}
			return pinnedSettingsGrantEnvironment(cfg.Env, env), nil
		}
	}

	// A provider that took over through a switch keeps its handoff note for the
	// life of its branch: the switch supplies it, a later restart reads it back.
	handoffNote := activeBranch.HandoffNote
	if cfg.ProviderSwitch != nil {
		handoffNote = cfg.ProviderSwitch.Bootstrap
	}
	providerSystemPrompt := withHandoffNote(cfg.SystemPrompt, handoffNote)

	var conv ports.ChatConversation
	hostID := providerHostID(cfg)
	freshIfMissing := cfg.FreshIfProviderConversationMissing
	nativeSuggestions := s.providerWritesSuggestions(ctx, cfg)
	if cfg.ProviderConversationID != "" {
		// A target that has not answered yet still needs its standing context, though
		// the source's turns come before it.
		unanswered := s.branchUnanswered(ctx, cfg.SessionID, conversation.ID, activeBranch)
		// Replacement and a committed account move depend on continuing the
		// same provider conversation. Other resumes keep their fresh policy.
		freshIfMissing = (freshIfMissing || unanswered) && !cfg.DisableFreshProviderFallback && !committedAccountMove
		conv, err = resume(ctx, ports.ChatResumeConfig{
			SessionID:              hostID,
			ProviderConversationID: cfg.ProviderConversationID,
			FreshIfMissing:         freshIfMissing,
			HasPriorTurns:          conversation.LatestSequence > 0 && !unanswered && !s.everyTurnRolledBack(ctx, conversation.ID),
			DataDir:                cfg.DataDir,
			WorkspacePath:          cfg.WorkspacePath,
			Env:                    cfg.Env,
			PrepareEnv:             prepareEnv,
			Model:                  cfg.Model,
			Effort:                 cfg.Effort,
			FastMode:               cfg.FastMode,
			Permissions:            cfg.Permissions,
			ReadOnly:               cfg.ReadOnly,
			NoFileEdits:            cfg.NoFileEdits,
			SystemPrompt:           providerSystemPrompt,
			ProviderScopeID:        providerScopeID,
			ProviderIDsScoped:      providerBoundaryID != "" || activeBranch.ProviderIDsScoped,
			AdditionalDirectories:  cfg.AdditionalDirectories,
			MCPServers:             cfg.MCPServers,
			PromptSuggestions:      nativeSuggestions,
			RequireHistory:         cfg.HistoryMode == ports.ChatHistoryRequired,
		})
	} else {
		conv, err = driver.Start(ctx, ports.ChatStartConfig{
			ProviderIDsScoped:     providerBoundaryID != "" || activeBranch.ProviderIDsScoped,
			SessionID:             hostID,
			DataDir:               cfg.DataDir,
			WorkspacePath:         cfg.WorkspacePath,
			Env:                   cfg.Env,
			PrepareEnv:            prepareEnv,
			Model:                 cfg.Model,
			Effort:                cfg.Effort,
			FastMode:              cfg.FastMode,
			Permissions:           cfg.Permissions,
			ReadOnly:              cfg.ReadOnly,
			NoFileEdits:           cfg.NoFileEdits,
			SystemPrompt:          providerSystemPrompt,
			ProviderScopeID:       providerScopeID,
			AdditionalDirectories: cfg.AdditionalDirectories,
			MCPServers:            cfg.MCPServers,
			PromptSuggestions:     nativeSuggestions,
		})
	}
	if err != nil {
		return nil, redactSettingsGrantError(err, cfg.Env)
	}
	liveReconnect := false
	if reconnected, ok := conv.(ports.ChatLiveReconnector); ok {
		liveReconnect = reconnected.ReconnectedLive()
	}
	freshReplacement := false
	if cfg.ProviderConversationID != "" &&
		conv.ProviderConversationID() != cfg.ProviderConversationID {
		returned := conv.ProviderConversationID()
		if !freshIfMissing || liveReconnect || returned == "" {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, errors.Errorf(
				"resumed provider conversation handle %q does not match requested handle %q",
				returned, cfg.ProviderConversationID,
			)
		}
		// The provider never persisted the requested conversation and started a
		// fresh one in its place. ControllerReady rebinds the session to it.
		freshReplacement = true
		if !cfg.FreshIfProviderConversationMissing {
			// A switch branch that never had a turn: its branch row names the old
			// handle too, so it moves with the session once the start commits.
			cfg.ControllerReady = s.rebindBranchOnReady(ctx, cfg.ControllerReady, conversation.ID, activeBranch.ID, cfg.ProviderConversationID)
		}
	}
	replacementLookup := cfg.ReconnectOnly && cfg.DisableFreshProviderFallback && cfg.HistoryPolicy == domain.SessionInterfaceTransitionHistoryStrict
	replacementReplay := cfg.Kind == domain.KindOrchestrator && cfg.Harness == domain.HarnessClaudeCode && cfg.HistoryMode == ports.ChatHistoryRequired && cfg.HistoryPolicy == domain.SessionInterfaceTransitionHistoryStrict && cfg.DisableFreshProviderFallback
	var launchVerifier string
	if replacementReplay {
		if proof, ok := conv.(ports.ChatLaunchCapabilityVerifier); ok {
			launchVerifier = proof.LaunchCapabilityVerifier()
		}
		if launchVerifier == "" {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, fmt.Errorf("%w: provider launch capability proof unavailable", ports.ErrChatRecoveryInconclusive)
		}
	}

	if (cfg.HistoryMode == ports.ChatHistoryRequired) && liveReconnect && !replacementLookup {
		// A TUI handoff needs a fresh, verified native-history admission. A host
		// left alive by an unpublished target is not an established Chat owner,
		// and adopting it must not take the ordinary live-reconnect fast path.
		// Detach here; the transition coordinator owns conclusive host shutdown.
		cleanupErr := cleanupUnpublishedConversation(conv, false)
		return nil, errors.Join(errors.Errorf("%w: native-history handoff cannot adopt an existing live provider; a fresh observation is required",
			ports.ErrChatRecoveryInconclusive), cleanupErr)
	}
	if cfg.ProviderConversationID != "" {
		// Resume owns live-host adoption before installation/auth discovery. A
		// desktop update can move a binary while its old process is still running.
		// Admit using what this connection actually negotiated, not a fresh probe.
		caps = maps.Clone(conv.Capabilities())
		if liveReconnect {
			// Live continuation does not require native load/resume support; that
			// capability is relevant only after the provider process itself dies.
			if caps == nil {
				caps = make(ports.ChatCapabilities)
			}
			caps[ports.ChatCapabilityResume] = true
		}
		if err := chatAdmissionError(driver, cfg.Harness, caps, cfg.Permissions); err != nil {
			if cleanupErr := cleanupUnpublishedConversation(conv, false); cleanupErr != nil {
				return nil, errors.Errorf("%w: admission rejected and host shutdown failed: %w",
					ports.ErrChatRecoveryInconclusive, errors.Join(err, cleanupErr))
			}
			return nil, err
		}
	}
	if freshReplacement {
		// No native history exists to import; continue as a fresh start.
		cfg.ProviderConversationID = ""
	}
	// A fixed orchestrator keeps the bypass default: a saved OpenCode agent, tier
	// or custom, could run it in another mode.
	if !liveReconnect && !permissionsFixed && isOpenCodeHarness(cfg.Harness) && conversation.Settings.OpenCodeMode != "" {
		if err := restoreOpenCodeMode(ctx, conv, conversation.Settings.OpenCodeMode); err != nil {
			_ = cleanupUnpublishedConversation(conv, cfg.ProviderConversationID == "")
			return nil, err
		}
	}
	if !liveReconnect && cfg.Harness == domain.HarnessCopilot && cfg.ProviderConversationID != "" {
		if err := sanitizeCopilotLoadedMode(ctx, conv); err != nil {
			_ = cleanupUnpublishedConversation(conv, cfg.ProviderConversationID == "")
			return nil, err
		}
	}
	var liveRows ConversationRows
	if liveReconnect {
		if s.reader == nil {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, errors.Errorf("%w: durable conversation snapshot is unavailable", ports.ErrChatRecoveryInconclusive)
		}
		liveRows, err = s.reader.LoadConversationSnapshot(ctx, conversation.ID)
		if err != nil {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, errors.Errorf("%w: load live conversation before reconnect: %w", ports.ErrChatRecoveryInconclusive, err)
		}
	}
	if owner.Kind == domain.ConversationOwnerReview && !liveReconnect {
		if reviewStore, ok := s.store.(reviewerConversationStore); ok {
			review, found, readErr := reviewStore.GetReviewByID(ctx, owner.ID)
			if readErr != nil {
				_ = cleanupUnpublishedConversation(conv, cfg.ProviderConversationID == "")
				return nil, errors.Errorf("read reviewer Chat owner before start: %w", readErr)
			}
			if found {
				if _, cleanupErr := s.store.CleanupOwnedReviewControllerWork(ctx, owner.ID, conversation.ID, review.ControllerGeneration, s.now()); cleanupErr != nil {
					_ = cleanupUnpublishedConversation(conv, cfg.ProviderConversationID == "")
					return nil, errors.Errorf("settle previous reviewer Chat work: %w", cleanupErr)
				}
			}
		}
	}

	// Reconcile legacy demands before replacing the owning generation, while
	// durable successful turns can still prove recovery for that epoch.
	if _, err := s.store.ReconcileConversationAuthentication(ctx, conversation.ID, "", "", s.now()); err != nil {
		_ = cleanupUnpublishedConversation(conv, false)
		return nil, errors.Errorf("reconcile conversation authentication: %w", err)
	}

	// Claim the durable fence before the controller starts consuming events. A
	// pending provider boundary claims it in ControllerReady's atomic ownership
	// commit instead, so a failed provider connect or callback cannot split the
	// session owner from the conversation head.
	if providerBoundaryID == "" {
		if owner.Kind == domain.ConversationOwnerReview {
			claimed, claimErr := s.store.ClaimReviewChatController(ctx, owner.ID, conv.ProviderConversationID(), generation, s.now())
			if claimErr != nil || !claimed {
				_ = cleanupUnpublishedConversation(conv, cfg.ProviderConversationID == "")
				if claimErr != nil {
					return nil, errors.Errorf("claim reviewer chat controller: %w", claimErr)
				}
				return nil, errors.New("reviewer chat controller ownership changed")
			}
		} else if err := s.claimChatController(ctx, cfg.SessionID, generation, liveReconnect); err != nil {
			_ = cleanupUnpublishedConversation(conv, cfg.ProviderConversationID == "")
			return nil, errors.Errorf("claim chat controller: %w", err)
		}
	}
	if liveReconnect {
		// A provider may have accepted a prompt before its ID could be bound.
		// Its replayed events will be adopted separately; leave bound live work
		// and queued intake intact while closing the unbound visible spinner.
		for _, turn := range liveRows.Turns {
			if turn.State != domain.TurnStateRunning || turn.ProviderTurnID != "" || turn.RolledBackAt != nil {
				continue
			}
			if err := s.store.SettleUnboundRunningTurn(ctx, conversation.ID, cfg.SessionID, turn.ID, s.now()); err != nil {
				s.log.Error("chat start: settle unbound running turn", "session", cfg.SessionID, "turn", turn.ID, "error", err)
			}
		}
	}
	providerBoundary := (*domain.ConversationBranch)(nil)
	if providerBoundaryID != "" {
		providerBoundary = &domain.ConversationBranch{
			ID: providerBoundaryID, ConversationID: conversation.ID, SessionID: cfg.SessionID,
			ProviderConversationID: conv.ProviderConversationID(), ParentBranchID: activeBranch.ID,
			ForkAfterSequence: conversation.LatestSequence, ProviderScopeID: providerScopeID,
			ProviderIDsScoped: true,
			CreatedAt:         s.now(),
		}
		if cfg.ProviderSwitch != nil {
			providerBoundary.Strategy = domain.ConversationBranchStrategyApproximateContext
			if cfg.ProviderSwitch.ResetContext {
				providerBoundary.Strategy = domain.ConversationBranchStrategyContextReset
			}
			providerBoundary.ReplayCutoffSequence = cfg.ProviderSwitch.SourceSequence
			providerBoundary.ReplayTruncated = !cfg.ProviderSwitch.ResetContext
			// Stored with the branch, so a later restart of its provider reads it back.
			providerBoundary.HandoffNote = cfg.ProviderSwitch.Bootstrap
		}
	}
	// If the daemon died before stream cleanup, close abandoned provider work
	// here. Undispatched input stays in the durable queue for this controller.
	if !liveReconnect && cfg.ProviderHandoff == nil &&
		owner.Kind != domain.ConversationOwnerReview &&
		!queuedBeforeFirstController && !preserveUndispatchedQueue {
		intake := s.intakeGate(owner)
		if err := intake.lock(ctx); err != nil {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, err
		}
		s.settleOrphanedWork(ctx, cfg.SessionID, conversation.ID)
		intake.unlock()
	} else if switchKeepsQueue {
		// The queued messages go on to the new agent, but the approvals and
		// questions the old one left cannot be answered there. A forced switch
		// reports them as failed, so they must not stay open.
		s.failOrphanedRequests(ctx, cfg.SessionID, conversation.ID, s.now())
	}
	// A fresh generation per launch, so events from the controller this one
	// replaced can be told apart from the current one's.
	controller := newController(
		cfg.SessionID, owner, conversation, generation, cfg.Harness, cfg.WorkspacePath, conv, s.store, s.activity, s.log, s.newID, s.now, s.onAccountChanged, s.recheckAccount, s.prChanged, s.prCreated, s.onCodexCapacityChanged, s.runQueuedSwitch, s.reader)
	if switchKeepsQueue {
		controller.pendingResume, _ = ctx.Value(resumeSwitchKey{}).(*switchResume)
	}
	controller.turnsDispatched = s.turnsDispatched
	controller.onUsageLimitResetMissing = s.backfillUsageLimitReset
	controller.onTurnFinished = s.notifyTurnFinished
	// A live host kept the options it was launched with.
	controller.nativeSuggestions = nativeSuggestions && !liveReconnect
	if owner.Kind != domain.ConversationOwnerReview {
		controller.canRefreshEndpoint = s.canRefreshEndpoint
		controller.endpointRefresh = s.requestEndpointRefresh
		s.watchBackgroundTasks(controller)
		controller.artifactDir = s.sessionArtifactDir(ctx, cfg.SessionID)
		controller.workspaceDir = cfg.WorkspacePath
		controller.dataDir = s.dataDir
		controller.skillSharing = s.skillSharing
		controller.freshEmptyArtifacts = cfg.ProviderConversationID == "" && !cfg.ForkFirstStart && cfg.ForkHandoffNote == ""
		controller.onChatDelta = func(delta domain.ChatDeltaEvent) { s.notifyChatDelta(controller, delta) }
		controller.onUrgentWrite = s.notifyUrgentWrite
	}
	controller.queuedDeliveryCheck = &s.queuedDeliveryCheck
	var commitProviderHistory func(context.Context) error
	if liveReconnect {
		if err := s.store.FailReservedQueuedBatch(ctx, conversation.ID, s.now()); err != nil {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, errors.Errorf("settle uncertain queued batch: %w", err)
		}
		providerTurnID := controller.restoreLiveTurnOwnership(liveRows.Turns)
		if activator, ok := conv.(ports.ChatLiveReconnectActivator); ok {
			if err := activator.ActivateLiveReconnect(ctx, providerTurnID); err != nil {
				_ = cleanupUnpublishedConversation(conv, false)
				return nil, err
			}
		}
		// An archived unknown reply is deduplicated on replay. Restore this
		// admission gate before publishing, rather than waiting for projection.
		if tracker, ok := conv.(ports.ChatCompactionTracker); ok && providerTurnID != "" && tracker.PendingCompactionID() == providerTurnID {
			controller.mu.Lock()
			controller.compactionPending = true
			controller.mu.Unlock()
		}
	}
	if cfg.ProviderConversationID != "" && cfg.HistoryMode != ports.ChatHistoryDeferred && (!liveReconnect || replacementLookup) {
		// The provider's native thread is the continuity authority across TUI and
		// Chat. Import it before the live projector starts so the first notification
		// cannot appear ahead of the older prompt, tool work, and answer it follows.
		//
		// Read AO's existing projection too. ACP message/turn ids are opaque, and an
		// agent may assign a different persisted user id from the id AO supplied at
		// prompt time. Reconciliation must therefore happen before projection; doing
		// it in a Claude binding would leave every other ACP harness with the same
		// restart duplication race.
		var existing ConversationRows
		if s.reader != nil {
			existing, err = s.reader.LoadConversationSnapshot(ctx, conversation.ID)
			if err != nil {
				_ = cleanupUnpublishedConversation(conv, false)
				return nil, errors.Errorf("load conversation before native history import: %w", err)
			}
		}
		retained := existing
		if cfg.ProviderHandoff != nil {
			// Independent context: retain only the current Terminal hook proof.
			existing = ConversationRows{}
		} else {
			existing, err = s.nativeReplayRows(ctx, activeBranch, existing)
			if err != nil {
				_ = cleanupUnpublishedConversation(conv, false)
				return nil, err
			}
			// Older builds carried legacy hook text across edits. Trusted native
			// checkpoints always retain their identity and content requirements.
			// The edit's timestamp proves those facts predate this continuation;
			// newer or undated hooks still gate replay, as does its AO high-water mark.
			if activeBranch.ReplacedTurnID != "" {
				if replayCheckpoint.userMismatch == ports.ChatHistoryMismatchUntrustedUserText &&
					!replayCheckpoint.latestUserPromptAt.IsZero() && replayCheckpoint.latestUserPromptAt.Before(activeBranch.CreatedAt) {
					replayCheckpoint.latestUserPrompt = ""
				}
				if replayCheckpoint.assistantMismatch == ports.ChatHistoryMismatchUntrustedAssistantText &&
					!replayCheckpoint.latestAssistantUpdateAt.IsZero() && replayCheckpoint.latestAssistantUpdateAt.Before(activeBranch.CreatedAt) {
					replayCheckpoint.latestAssistantUpdate = ""
				}
			}
		}
		if cfg.HistoryMode == ports.ChatHistoryRequired {
			if cfg.Harness == domain.HarnessCodex {
				if err := s.loadNativeThreadCheckpoint(ctx, &replayCheckpoint, activeBranch, existing.Turns, cfg); err != nil {
					_ = cleanupUnpublishedConversation(conv, false)
					return nil, fmt.Errorf("load native thread checkpoint: %w", err)
				}
			}
			replayCheckpoint.captureAOHighWater(
				cfg.SessionID, existing.Turns, existing.Messages, existing.Activities,
			)
		}
		events, historyErr := controller.readNativeHistory(
			ctx, existing.Turns, existing.Messages, existing.Activities,
			(cfg.HistoryMode == ports.ChatHistoryRequired), replayCheckpoint,
		)
		if historyErr == nil && importingHistory && !slices.ContainsFunc(events, func(event ports.ChatEvent) bool {
			return (event.Kind == ports.ChatEventUserMessageCompleted || event.Kind == ports.ChatEventMessageCompleted) &&
				strings.TrimSpace(event.Text) != ""
		}) {
			historyErr = errors.Errorf("%w: the provider returned no readable messages for the imported conversation", ports.ErrChatHistoryUnavailable)
		}
		replayed := len(events)
		if historyErr != nil {
			if cleanupErr := cleanupUnpublishedConversation(conv, false); cleanupErr != nil && (cfg.HistoryMode == ports.ChatHistoryRequired) {
				return nil, errors.Errorf("%w: failed history target shutdown: %w",
					ports.ErrChatRecoveryInconclusive, errors.Join(historyErr, cleanupErr))
			}
			return nil, historyErr
		}
		events, err = s.withoutInheritedHistory(ctx, conv, activeBranch, retained, events)
		if err != nil {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, err
		}
		events = reconcileNativeHistoryForHarness(cfg.Harness, events, existing.Turns, existing.Messages, existing.Activities)
		reconciledKinds := chatEventKindCounts(events)
		skippedEvents, skippedTurns := 0, 0
		if providerBoundary == nil {
			// A resume or wake re-reads the whole native history. Turns AO already
			// holds with the same outcome and plan would only be rewritten.
			events, skippedEvents, skippedTurns = skipSettledReplay(events, existing.Turns, existing.Activities)
		}
		s.log.Info("chat native history import", "session", cfg.SessionID, "replayed", replayed,
			"reconciled", reconciledKinds, "skipped_events", skippedEvents, "skipped_turns", skippedTurns,
			"projected", chatEventKindCounts(events))
		if providerBoundary != nil {
			if cfg.ProviderHandoff != nil {
				// Visible, boundary-keyed provenance: earlier rows are retained but
				// are not represented as context inherited by this native provider.
				events = append([]ports.ChatEvent{{
					Kind:            ports.ChatEventActivityCompleted,
					ProviderEventID: providerBoundary.ID + ":context-boundary",
					ProviderItemID:  providerBoundary.ID + ":context-boundary",
					ActivityKind:    domain.ActivityKindSystem, ActivityStatus: domain.ActivityStatusCompleted,
					Summary: "Native conversation changed. Earlier messages are retained; continuity with this agent's context is not verified.",
					Detail:  []byte(`{"event":"context.boundary","reason":"native_terminal_handoff"}`),
				}}, events...)
			}
			// The pending branch does not exist yet. Carry its stable replay into
			// ControllerReady so SQLite can insert/activate the boundary, stage the
			// generation, project every event onto that branch, and publish the
			// live session as one transaction. Until then the terminated target is
			// not exposed to input and no event can be attributed to the old root.
			commitProviderHistory = func(commitCtx context.Context) error {
				if handoff := cfg.ProviderHandoff; handoff != nil {
					// Settle the retired owner's work in the publication transaction.
					// A failed replay must leave it untouched; a successful handoff
					// must not dispatch its queue into an independent native context.
					if err := s.store.SettleRetiredControllerTurns(commitCtx, handoff.PreviousSessionID, s.now()); err != nil {
						return err
					}
					if err := s.store.FailPendingApprovals(commitCtx, conversation.ID, s.now()); err != nil {
						return err
					}
					if err := s.store.FailPendingInputs(commitCtx, conversation.ID, s.now()); err != nil {
						return err
					}
				}
				return controller.projectNativeHistory(commitCtx, events)
			}
		} else if err := controller.projectNativeHistory(ctx, events); err != nil {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, err
		}
	}
	if replacementReplay {
		current, err := s.requireChatSession(ctx, cfg.SessionID)
		expected := cfg.ExpectedControllerOwner
		if providerBoundaryID == "" {
			expected.ControllerGeneration = generation
		}
		if err != nil || current.Metadata.BrowserCapabilityVerifier != launchVerifier || current.ControllerOwner() != expected {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, fmt.Errorf("%w: provider launch capability no longer matches ready admission", ports.ErrChatRecoveryInconclusive)
		}
	}
	var commitModelAfterActivation func(context.Context) error
	if cfg.Harness == domain.HarnessAgy && cfg.ProviderSwitch == nil && !liveReconnect {
		commitModel, modelErr := s.prepareAgyOpeningModel(ctx, controller, cfg.Model, providerBoundary)
		if modelErr != nil {
			_ = cleanupUnpublishedConversation(conv, cfg.ProviderConversationID == "")
			return nil, modelErr
		}
		if providerBoundary != nil && cfg.ControllerReady != nil {
			commitHistory := commitProviderHistory
			commitProviderHistory = func(commitCtx context.Context) error {
				if commitHistory != nil {
					if err := commitHistory(commitCtx); err != nil {
						return err
					}
				}
				if commitModel != nil {
					return commitModel(commitCtx)
				}
				return controller.SetSettings(commitCtx, controller.Settings())
			}
		} else if providerBoundary != nil {
			// Review and other callback-free starts activate their branch below.
			// Write its notice afterwards so it belongs to the new branch.
			commitModelAfterActivation = commitModel
		} else if commitModel != nil {
			if err := commitModel(ctx); err != nil {
				_ = cleanupUnpublishedConversation(conv, cfg.ProviderConversationID == "")
				return nil, err
			}
		}
	}
	if pauseDrainOnStart(ctx) {
		controller.beginSwitchContinuePause()
	}
	commit, err := notifyControllerReady(
		cfg, controller, providerBoundary, commitProviderHistory,
	)
	if err != nil {
		_ = cleanupUnpublishedConversation(conv, cfg.ProviderConversationID == "")
		return nil, err
	}
	if providerBoundary != nil {
		if cfg.ControllerReady == nil {
			if commitProviderHistory != nil {
				_ = cleanupUnpublishedConversation(conv, false)
				return nil, errors.New("commit native history: atomic provider-boundary lifecycle is unavailable")
			}
			var err error
			if owner.Kind == domain.ConversationOwnerReview {
				err = s.store.CreateAndActivateReviewConversationBranch(ctx, owner.ID, *providerBoundary, generation, s.now())
			} else {
				err = s.store.CreateAndActivateConversationBranch(ctx, cfg.SessionID, *providerBoundary, generation, s.now())
			}
			if err != nil {
				_ = cleanupUnpublishedConversation(conv, false)
				return nil, errors.Errorf("commit fresh provider boundary: %w", err)
			}
			commit.Conversation = controller.conversation
			commit.Conversation.ActiveBranchID = providerBoundary.ID
			commit.Conversation.UpdatedAt = s.now()
		} else if commit.Conversation.ActiveBranchID != providerBoundary.ID {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, errors.Errorf("commit chat controller: provider boundary %s was not activated", providerBoundary.ID)
		}
	}
	if commitModelAfterActivation != nil {
		if err := commitModelAfterActivation(ctx); err != nil {
			_ = cleanupUnpublishedConversation(conv, cfg.ProviderConversationID == "")
			return nil, err
		}
	}
	if commit.Conversation.ID != "" {
		// The controller has not been published and its projector has not started,
		// so this is the one safe point where the activation-mutated cache fields
		// move together. Preserve immutable identity from the controller itself:
		// after ControllerReady commits ownership, synchronization must be an
		// infallible assignment rather than another operation that can strand it.
		controller.conversation.ActiveBranchID = commit.Conversation.ActiveBranchID
		controller.conversation.Settings = commit.Conversation.Settings
		controller.conversation.UpdatedAt = commit.Conversation.UpdatedAt
		controller.settings = commit.Conversation.Settings
	}
	if commit.ControllerOwner != (domain.SessionControllerOwner{}) {
		cfg.ExpectedControllerOwner = commit.ControllerOwner
	} else {
		cfg.ExpectedControllerOwner.Harness = cfg.Harness
		cfg.ExpectedControllerOwner.Mode = domain.SessionModeChat
		cfg.ExpectedControllerOwner.IsTerminated = false
		cfg.ExpectedControllerOwner.RuntimeLaunchID = ""
		cfg.ExpectedControllerOwner.ProviderConversationID = controller.ProviderConversationID()
		cfg.ExpectedControllerOwner.ControllerGeneration = controller.Generation()
	}
	controller.settingsObservationOwner = controller.observationOwner(executionAccount)
	var resumeSettledQueue bool
	var retrySettledTurn *domain.ConversationTurn
	if liveReconnect {
		resumeSettledQueue, retrySettledTurn = controller.restoreACPDeliveryHold(ctx, liveRows.Turns)
	}
	s.configureAgentSettingsController(controller)
	tentativeAccount := owner.Kind == domain.ConversationOwnerSession && executionAccount != settingsAccount
	controller.settingsAwaitingAccountCommit = tentativeAccount || committedAccountMove
	recheckSettings := false
	if tentativeAccount {
		// A tentative target owns its actual provider account, but must not
		// touch preferences or inputs until the durable binding matches it.
		controller.settingsInitializationError = ports.ErrAgentSettingsConflict
	} else {
		recheckSettings = controller.initializeAgentSettings(ctx)
	}
	if replacementReplay {
		current, err := s.requireChatSession(ctx, cfg.SessionID)
		if err != nil || current.Metadata.BrowserCapabilityVerifier != launchVerifier || current.ControllerOwner() != cfg.ExpectedControllerOwner {
			_ = cleanupUnpublishedConversation(conv, false)
			return nil, fmt.Errorf("%w: replay owner changed after ready publication", ports.ErrChatRecoveryInconclusive)
		}
		controller.strictReplacementReplay = &replacementReplayProof{owner: current.ControllerOwner(), capabilityVerifier: launchVerifier}
	}
	if !liveReconnect {
		controller.startedAt = startedAt
	}
	s.bindControllerAdapter(controller)
	s.mu.Lock()
	s.publishControllerLocked(owner, controller)
	// Provisioning drains its opening prompt and reports delivery errors itself.
	if owner.Kind == domain.ConversationOwnerSession && cfg.ProviderSwitch == nil &&
		!sessionRecord.ProvisionState.IsProvisioning() && sessionRecord.Metadata.ControllerGeneration != "" {
		s.startDrain[cfg.SessionID] = struct{}{}
	}
	// A committed reservation is consumed. Internal controller restarts must
	// resume the now-current branch, not retry its old ownership snapshot.
	cfg.ProviderHandoff = nil
	cfg.ProviderSwitch = nil
	cfg.ProviderScopeID = ""
	cfg.HistoryMode = ports.ChatHistoryImport
	cfg.DisableFreshProviderFallback = false
	// The starting auto-compaction is saved with the conversation now; a
	// restart must not put it back over a later change.
	cfg.AutoCompactWindow = ""
	s.startConfigs[owner] = cloneStartConfig(cfg)
	// A replayed event could start the monitor before it receives the retry turn.
	controller.startDeliveryMonitor(retrySettledTurn)
	controller.start()
	s.mu.Unlock()
	if resumeSettledQueue || recheckSettings {
		controller.queueSettingsRecheck()
	}
	if owner.Kind == domain.ConversationOwnerSession {
		// A live reconnect can bring back tasks that kept running.
		s.publishBackgroundTasksChanged(cfg.SessionID)
		if liveReconnect && !controller.busy() && controller.needsEndpointRefresh() {
			controller.tryTriggerEndpointRefresh()
		}
	}

	// Drop the registry entry when the provider stream ends, so a later command
	// reports ErrNoController instead of writing into a dead controller.
	go func() {
		controller.Wait()
		controller.waitForBranchHandoff()
		s.mu.Lock()
		if current, ok := s.ownerControllers[owner]; ok && current == controller {
			delete(s.ownerControllers, owner)
			if owner.Kind == domain.ConversationOwnerSession {
				delete(s.controllers, cfg.SessionID)
			}
		}
		s.mu.Unlock()
		if owner.Kind == domain.ConversationOwnerSession {
			// The stopped controller's tasks can no longer be read.
			s.publishBackgroundTasksChanged(cfg.SessionID)
		}
	}()

	return controller, nil
}

// cleanupUnpublishedConversation rolls back a provider opened before its AO
// controller was published. A fresh host must be destroyed even when it opened a
// stored provider conversation; only a proven attachment to the same live host
// is detached so transient AO persistence cannot interrupt work in flight.
func cleanupUnpublishedConversation(conv ports.ChatConversation, fresh bool) error {
	terminator, canTerminate := conv.(ports.ChatProviderTerminator)
	liveReconnect := false
	if reconnected, ok := conv.(ports.ChatLiveReconnector); ok {
		liveReconnect = reconnected.ReconnectedLive()
	}
	// A newly launched persistent process must not be orphaned merely because it
	// was opening an existing provider conversation. Only attachment to the same
	// already-live process is preserve-on-failure ownership.
	if canTerminate && (fresh || !liveReconnect) {
		return terminator.Terminate()
	}
	return conv.Close()
}

// Bind the adapter after committing the controller's generation and before
// consuming its stream or dispatching input on that generation.
func (s *Service) bindControllerAdapter(controller *Controller) {
	epoch, ok := controller.conv.(ports.ChatDeliveryEpochReporter)
	owner := controller.owner()
	if !ok || owner.Kind != domain.ConversationOwnerSession || s.bindAdapterOwner == nil {
		return
	}
	key := adapterGeneration{controller.sessionID, controller.Generation()}
	s.mu.Lock()
	s.adapterControllers[key] = controller
	s.mu.Unlock()
	go func() {
		controller.Wait()
		// Start and branch replacement hold this gate through initialization,
		// private dispatch, and publication or rollback, even after stream EOF.
		gate := s.controllerGate(owner)
		gate <- struct{}{}
		gate.unlock()
		// Any dispatch that entered before the projector stopped can still bind a turn.
		controller.sendMu.Lock()
		defer controller.sendMu.Unlock()
		s.mu.Lock()
		if s.adapterControllers[key] == controller {
			delete(s.adapterControllers, key)
		}
		s.mu.Unlock()
	}()
	conversation := controller.conversation
	if err := s.bindAdapterOwner(controller.sessionID, epoch.OutboundProviderEpoch(), conversation.ID, conversation.ActiveBranchID, controller.Generation()); err != nil {
		s.log.Warn("chat adapter lifetime ownership unavailable", "session", controller.sessionID)
	}
}

func (s *Service) publishControllerLocked(owner domain.ConversationOwner, controller *Controller) {
	if owner.Kind == domain.ConversationOwnerSession {
		s.controllers[controller.sessionID] = controller
	}
	s.ownerControllers[owner] = controller
}

// Controller returns a session's live controller.
func (s *Service) Controller(sessionID domain.SessionID) (*Controller, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	controller, ok := s.controllers[sessionID]
	if !ok {
		return nil, ErrNoController
	}
	return controller, nil
}

// ControllerForOwner returns a live controller using the typed durable owner.
func (s *Service) ControllerForOwner(owner domain.ConversationOwner) (*Controller, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	controller, ok := s.ownerControllers[owner]
	if !ok {
		return nil, ErrNoController
	}
	return controller, nil
}

// HasLiveChatController reports whether the service owns a controller that can
// still process provider events. A stopped controller can remain in the registry
// briefly while its final cleanup lands; Start waits for that cleanup before
// replacing it rather than treating the dead entry as a successful resume.
func (s *Service) HasLiveChatController(sessionID domain.SessionID) bool {
	s.mu.RLock()
	controller := s.controllers[sessionID]
	s.mu.RUnlock()
	return controller != nil && controller.State() != ports.ChatControllerStopped
}

// AdapterGenerationStopped reports whether this generation can no longer
// start or project work for the bound adapter.
func (s *Service) AdapterGenerationStopped(id domain.SessionID, generation string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.adapterControllers[adapterGeneration{id, generation}] == nil
}

// HasLiveControllerForOwner is the typed-owner form used by reviewer chats.
func (s *Service) HasLiveControllerForOwner(owner domain.ConversationOwner) bool {
	controller, err := s.ControllerForOwner(owner)
	return err == nil && controller.State() != ports.ChatControllerStopped
}

// PreservesProviderOnRestart reports only established live ownership. Unknown
// or recovering sessions remain conservative for the desktop update warning.
func (s *Service) PreservesProviderOnRestart(sessionID domain.SessionID) bool {
	controller, err := s.Controller(sessionID)
	if err != nil || controller.State() == ports.ChatControllerStopped {
		return false
	}
	preserver, ok := controller.conv.(ports.ChatProviderPreserver)
	return ok && preserver.PreservesProviderOnClose()
}

// requireChatSession reads the persisted mode and refuses anything that is not a
// Chat session. Dispatch is decided by durable state, never by the caller.
func (s *Service) requireChatSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, error) {
	record, found, err := s.sessions.GetSession(ctx, id)
	if err != nil {
		return domain.SessionRecord{}, errors.Errorf("read session %s: %w", id, err)
	}
	if !found {
		return domain.SessionRecord{}, ports.ErrSessionNotFound
	}
	if domain.NormalizeSessionMode(record.Mode) != domain.SessionModeChat {
		return domain.SessionRecord{}, ErrNotChatMode
	}
	return record, nil
}

func sharesImportedClaudeTranscript(rec domain.SessionRecord) bool {
	source := rec.Metadata.ImportSource
	return rec.Harness == domain.HarnessClaudeCode && source != nil &&
		(rec.Metadata.ProviderConversationID == "" ||
			rec.Metadata.ProviderConversationID == cmp.Or(source.ResumeNativeID, source.NativeID))
}

// Send delivers a message to a session's agent.
func (s *Service) Send(
	ctx context.Context,
	id domain.SessionID,
	msg ports.ChatUserMessage,
) (domain.ConversationTurn, error) {
	record, err := s.requireChatSession(ctx, id)
	if err != nil {
		return domain.ConversationTurn{}, err
	}
	if record.IsTerminated && record.Kind == domain.KindOrchestrator {
		return s.QueueReplacementIntake(ctx, id, msg)
	}
	if err := validateFileReferenceContent(msg, string(id)); err != nil {
		return domain.ConversationTurn{}, err
	}
	refreshed, writerErr := s.checkOtherWriter(ctx, record)
	if writerErr != nil {
		if turn, found, err := s.replaySendReceipt(ctx, id, msg); found || err != nil {
			return retriedTurn(turn), err
		}
		return domain.ConversationTurn{}, writerErr
	}
	if refreshed || s.switchBeforeSend(ctx, record) {
		if record, err = s.requireChatSession(ctx, id); err != nil {
			return domain.ConversationTurn{}, err
		}
	}
	if record.HibernatedAt != nil && s.otherWriter != nil && sharesImportedClaudeTranscript(record) {
		if turn, found, err := s.replaySendReceipt(ctx, id, msg); found || err != nil {
			return retriedTurn(turn), err
		}
		// Reload native history before assigning a sequence to the next prompt.
		// Replacement keeps its established durable queue and wake fence.
		if fenceErr := s.replacementWakeFence(ctx, id); fenceErr == nil {
			if err := s.wakeHibernated(ctx, id); err != nil {
				return domain.ConversationTurn{}, fmt.Errorf("%w: reload imported conversation: %w", ports.ErrChatResumeFailed, err)
			}
			if record, err = s.requireChatSession(ctx, id); err != nil {
				return domain.ConversationTurn{}, err
			}
		} else if !errors.Is(fenceErr, domain.ErrReplacementIntakeFenced) {
			return domain.ConversationTurn{}, fenceErr
		}
	}
	behindAccountMove := !record.ProvisionState.IsProvisioning() && record.HibernatedAt == nil &&
		s.accountMoveAwaitingTarget(ctx, id)
	if msg.ClientMessageID != "" && len(msg.Excerpts) > 0 {
		if controller, controllerErr := s.Controller(id); controllerErr == nil {
			if existing, found, lookupErr := controller.store.ConversationMessageByClientID(ctx, controller.conversation.ID, msg.ClientMessageID); lookupErr != nil {
				return domain.ConversationTurn{}, errors.Errorf("read message delivery: %w", lookupErr)
			} else if found {
				if !fileReferenceContentsMatch(existing.DeliveryContentJSON, msg.Content) {
					return domain.ConversationTurn{}, domain.ErrClientMessageConflict
				}
				if err := validateSnapshotRetry(msg, existing); err != nil {
					return domain.ConversationTurn{}, err
				}
				msg.ClientPayloadHash = existing.ClientPayloadHash
				return controller.Send(ctx, msg)
			}
		}
	}
	msg.ClientPayloadHash, err = clientPayloadHash(msg)
	if err != nil {
		return domain.ConversationTurn{}, err
	}
	orchestratorNote, heard := s.heardUser(ctx, record, msg)
	var reports reportsvc.PreparedBatch
	if s.reports != nil && msg.Origin != domain.MessageOriginAutomation {
		var err error
		reports, err = s.reports.PreparePiggyback(ctx, id)
		if err != nil {
			return domain.ConversationTurn{}, errors.Errorf("prepare worker reports: %w", err)
		}
		msg.Text = reports.AppendToUserMessage(msg.Text)
	}
	msg.Text = reportsvc.AppendNoteToUserMessage(msg.Text, orchestratorNote)
	msg.Text = reportsvc.AppendNoteToUserMessage(msg.Text, msg.AgentNote)
	var turn domain.ConversationTurn
	if record.ProvisionState.IsProvisioning() || record.HibernatedAt != nil || s.controllerStarting(id) || behindAccountMove {
		// Keep messages on the durable queue until provisioning finishes so a
		// new message cannot overtake the opening prompt during handoff. A
		// controller that is starting takes them once it is up.
		turn, err = s.queueWithoutController(ctx, record, msg, behindAccountMove, false)
		if errors.Is(err, ErrNotProvisioning) {
			// Startup may have become ready after the first read. The store
			// refused a stale queue append; hand the message to its controller.
			latest, readErr := s.requireChatSession(ctx, id)
			if readErr == nil && !latest.IsTerminated && latest.ProvisionState.WithDefault() == domain.SessionProvisionReady {
				var controller *Controller
				var release func()
				controller, release, err = s.admitControllerWork(ctx, id, wakeForWork, controllerIntake)
				if err == nil {
					if hydrateErr := hydrateExcerptReferences(ctx, controller, &msg); hydrateErr != nil {
						err = hydrateErr
					} else {
						turn, err = controller.Send(ctx, msg)
					}
					release()
				}
			}
		}
		if err == nil && record.HibernatedAt != nil && turn.ID != "" {
			s.startBackgroundWake(id)
		}
	} else {
		var controller *Controller
		var release func()
		controller, release, err = s.admitControllerWork(ctx, id, wakeForWork, controllerIntake)
		if err == nil {
			if hydrateErr := hydrateExcerptReferences(ctx, controller, &msg); hydrateErr != nil {
				err = hydrateErr
			} else {
				turn, err = controller.Send(ctx, msg)
			}
			release()
		}
	}
	// Report ownership follows the durable turn outcome, even if the request
	// disconnected while the controller was recovering accepted input.
	reportCtx := context.WithoutCancel(ctx)

	if err != nil {
		if s.reports != nil {
			s.releasePiggyback(reportCtx, id, reports, err)
		}
		return turn, err
	}
	heard(turn.ID != "")
	if s.reports != nil {
		if turn.ID == "" {
			// A retried client message did not record the newly claimed reports.
			s.releasePiggyback(reportCtx, id, reports, errors.New("duplicate chat message"))
			return turn, nil
		}
		if err := s.reports.AcceptPiggyback(reportCtx, reports, turn.ID); err != nil {
			return domain.ConversationTurn{}, fmt.Errorf("acknowledge worker reports: %w", err)
		}
	}
	return turn, nil
}

func (s *Service) releasePiggyback(ctx context.Context, id domain.SessionID, reports reportsvc.PreparedBatch, cause error) {
	if err := s.reports.ReleasePiggyback(ctx, reports, cause); err != nil {
		s.log.Error("chat send: release worker reports", "session", id, "error", err)
	}
}

// SendForOwner sends a user message to an owner-specific chat controller.
func (s *Service) SendForOwner(ctx context.Context, owner domain.ConversationOwner, msg ports.ChatUserMessage) (domain.ConversationTurn, error) {
	for _, block := range msg.Content {
		if block.Type == "file_reference" {
			return domain.ConversationTurn{}, errors.Errorf("%w: file annotations require the main chat", ErrExcerptInvalid)
		}
	}
	controller, err := s.ControllerForOwner(owner)
	if err != nil {
		return domain.ConversationTurn{}, err
	}
	// A crash-safe retry may arrive after its source message changed. Once this
	// client id is already durable, the controller's existing idempotency path is
	// authoritative and must not be blocked by re-validating old selection text.
	if msg.ClientMessageID != "" && len(msg.Excerpts) > 0 {
		if existing, found, lookupErr := controller.store.ConversationMessageByClientID(
			ctx, controller.conversation.ID, msg.ClientMessageID,
		); lookupErr != nil {
			return domain.ConversationTurn{}, errors.Errorf("read message delivery: %w", lookupErr)
		} else if found {
			if !fileReferenceContentsMatch(existing.DeliveryContentJSON, msg.Content) {
				return domain.ConversationTurn{}, domain.ErrClientMessageConflict
			}
			if err := validateSnapshotRetry(msg, existing); err != nil {
				return domain.ConversationTurn{}, err
			}
			msg.ClientPayloadHash = existing.ClientPayloadHash
			return controller.Send(ctx, msg)
		}
	}
	if hasExcerptSnapshots(msg.Excerpts) {
		hash, err := clientPayloadHash(msg)
		if err != nil {
			return domain.ConversationTurn{}, err
		}
		msg.ClientPayloadHash = hash
	}
	if err := hydrateExcerptReferences(ctx, controller, &msg); err != nil {
		return domain.ConversationTurn{}, err
	}
	return controller.Send(ctx, msg)
}

func hydrateExcerptReferences(ctx context.Context, controller *Controller, msg *ports.ChatUserMessage) error {
	return hydrateExcerptConversation(ctx, controller.store, controller.conversation.ID, msg)
}

func hydrateExcerptConversation(ctx context.Context, store Store, conversationID string, msg *ports.ChatUserMessage) error {
	if len(msg.Excerpts) == 0 {
		return nil
	}
	if err := validateExcerptReferences(msg.Excerpts, conversationID); err != nil {
		return err
	}
	if hasExcerptSnapshots(msg.Excerpts) {
		var legacy []ports.ChatExcerptReference
		for _, ref := range msg.Excerpts {
			if ref.Snapshot != nil {
				msg.Content = append(msg.Content, snapshotExcerptContent(ref))
			} else {
				legacy = append(legacy, ref)
			}
		}
		msg.Excerpts = legacy
		if len(legacy) == 0 {
			return nil
		}
	}
	transcript, err := loadExcerptTranscript(ctx, store, conversationID)
	if err != nil {
		return err
	}
	pairedTurns, pairedBytes := map[string]bool{}, 0
	for _, excerpt := range msg.Excerpts {
		text := strings.TrimSpace(excerpt.Text)
		source, userText, assistantText, err := transcript.resolve(ctx, excerpt)
		if err != nil {
			return err
		}
		turnKey := source.TurnID
		if turnKey == "" {
			turnKey = "message:" + source.ID
		}
		if size := len(userText) + len(assistantText); pairedTurns[turnKey] || pairedBytes+size > maxExcerptPairedTotalBytes {
			userText, assistantText = "", ""
		} else {
			pairedTurns[turnKey] = true
			pairedBytes += size
		}
		msg.Content = append(msg.Content, ports.ChatContent{
			Type: "excerpt", URI: ports.ChatExcerptResourceURIPrefix + source.ID,
			Name: fmt.Sprintf("%s message", source.Role), MIMEType: "text/plain", Text: text,
			Excerpt: &ports.ChatExcerptContext{
				Reference: excerpt, SelectedText: text,
				UserMessage: userText, AssistantMessage: assistantText,
			},
		})
	}
	msg.Excerpts = nil
	return nil
}

// excerptTranscript reads the transcript once and builds each source message and turn once per send.
type excerptTranscript struct {
	store          Store
	conversationID string
	messages       map[string]domain.ConversationMessage
	turnRows       map[string][]domain.ConversationMessage
	matchers       map[string]func(string) bool
	turns          map[string]excerptTurn
}

type excerptTurn struct {
	user, assistant string
	err             error
}

func loadExcerptTranscript(ctx context.Context, store Store, conversationID string) (*excerptTranscript, error) {
	rows, err := store.ConversationMessages(ctx, conversationID)
	if err != nil {
		return nil, errors.Errorf("read excerpt transcript: %w", err)
	}
	t := &excerptTranscript{
		store:          store,
		conversationID: conversationID,
		messages:       make(map[string]domain.ConversationMessage, len(rows)),
		turnRows:       map[string][]domain.ConversationMessage{},
		matchers:       map[string]func(string) bool{},
		turns:          map[string]excerptTurn{},
	}
	for _, row := range rows {
		if _, seen := t.messages[row.ID]; !seen {
			t.messages[row.ID] = row
		}
		if row.TurnID != "" && !row.Streaming {
			t.turnRows[row.TurnID] = append(t.turnRows[row.TurnID], row)
		}
	}
	return t, nil
}

func (t *excerptTranscript) resolve(ctx context.Context, excerpt ports.ChatExcerptReference) (domain.ConversationMessage, string, string, error) {
	source, found := t.messages[excerpt.MessageID]
	if !found || source.Revision != excerpt.Revision || source.Streaming || (source.Role != domain.MessageRoleUser && source.Role != domain.MessageRoleAssistant) {
		return source, "", "", errors.Errorf("%w: source message changed or no longer contains the selection; reselect it", ErrExcerptStale)
	}
	match, ok := t.matchers[source.ID]
	if !ok {
		match = excerptSelectionMatcher(source)
		t.matchers[source.ID] = match
	}
	if !match(strings.TrimSpace(excerpt.Text)) {
		return source, "", "", errors.Errorf("%w: source message changed or no longer contains the selection; reselect it", ErrExcerptStale)
	}
	if source.TurnID == "" {
		// Provider output with no AO turn, such as Claude Code answering a
		// finished background task. It is settled transcript with no paired
		// prompt, so the message itself is the only context.
		if source.Role == domain.MessageRoleUser {
			return source, truncateExcerptContext(source.Text), "", nil
		}
		return source, "", truncateExcerptContext(source.Text), nil
	}
	turn, ok := t.turns[source.TurnID]
	if !ok {
		turn = t.pairTurn(ctx, source.TurnID)
		t.turns[source.TurnID] = turn
	}
	return source, turn.user, turn.assistant, turn.err
}

func (t *excerptTranscript) pairTurn(ctx context.Context, turnID string) excerptTurn {
	turn, err := t.store.TurnByID(ctx, turnID)
	if err != nil && !errors.Is(err, domain.ErrNoConversationTurn) {
		return excerptTurn{err: fmt.Errorf("read excerpt turn: %w", err)}
	}
	if err != nil || turn.ConversationID != t.conversationID || turn.State != domain.TurnStateCompleted || turn.RolledBackAt != nil {
		return excerptTurn{err: errors.Errorf("%w: source turn is not complete", ErrExcerptStale)}
	}
	var user, assistant strings.Builder
	for _, row := range t.turnRows[turnID] {
		text := &user
		switch row.Role {
		case domain.MessageRoleUser:
		case domain.MessageRoleAssistant:
			text = &assistant
		default:
			continue
		}
		if text.Len() > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(row.Text)
	}
	if user.Len() == 0 || assistant.Len() == 0 {
		return excerptTurn{err: errors.Errorf("%w: source turn has no complete user and assistant messages", ErrExcerptStale)}
	}
	return excerptTurn{user: truncateExcerptContext(user.String()), assistant: truncateExcerptContext(assistant.String())}
}

// validateExcerptReferences checks what can be checked without the transcript,
// so a send queued before its controller starts is bounded the same way.
func validateExcerptReferences(excerpts []ports.ChatExcerptReference, conversationID string) error {
	if err := validateExcerptReferenceShapes(excerpts); err != nil {
		return err
	}
	for _, excerpt := range excerpts {
		if excerpt.ConversationID != conversationID {
			return fmt.Errorf("%w: source conversation, message, revision, and text are required", ErrExcerptInvalid)
		}
	}
	return nil
}

func validateExcerptReferenceShapes(excerpts []ports.ChatExcerptReference) error {
	total, rawTotal := 0, 0
	for _, excerpt := range excerpts {
		text := strings.TrimSpace(excerpt.Text)
		if excerpt.ConversationID == "" || excerpt.MessageID == "" || (text == "" && !isFlowchartOnlySnapshot(excerpt.Snapshot)) || excerpt.Revision < 0 {
			return fmt.Errorf("%w: source conversation, message, revision, and text are required", ErrExcerptInvalid)
		}
		if utf8.RuneCountInString(excerpt.Comment) > maxExcerptCommentRunes {
			return errors.Errorf("%w: annotation comment exceeds %d characters", ErrExcerptInvalid, maxExcerptCommentRunes)
		}
		if excerpt.Snapshot != nil {
			if err := validateExcerptSnapshot(excerpt.Snapshot); err != nil {
				return err
			}
			rawTotal += len(excerpt.Snapshot.RawText)
			if rawTotal > maxExcerptTextBytes {
				return errors.Errorf("%w: raw excerpts exceed %d bytes", ErrExcerptInvalid, maxExcerptTextBytes)
			}
		}
		total += len(excerpt.Text)
		if total > maxExcerptTextBytes {
			return errors.Errorf("%w: attached excerpts exceed %d bytes", ErrExcerptInvalid, maxExcerptTextBytes)
		}
	}
	return nil
}

func truncateExcerptContext(text string) string {
	if len(text) <= maxExcerptPairedTextBytes {
		return text
	}
	return truncateUTF8Head(text, maxExcerptPairedTextBytes) + "\n[truncated]"
}

// Resolve answers a pending approval.
func (s *Service) Resolve(
	ctx context.Context,
	id domain.SessionID,
	requestID string,
	decision ports.ChatDecision,
) error {
	if _, err := s.requireChatSession(ctx, id); err != nil {
		return err
	}
	controller, err := s.Controller(id)
	if err != nil {
		return err
	}
	if err := s.store.RecordSessionEngaged(ctx, id, s.now()); err != nil {
		return err
	}
	return controller.Resolve(ctx, requestID, decision)
}

// ResolveForOwner resolves a pending approval for an owner-specific controller.
func (s *Service) ResolveForOwner(ctx context.Context, owner domain.ConversationOwner, requestID string, decision ports.ChatDecision) error {
	controller, err := s.ControllerForOwner(owner)
	if err != nil {
		return err
	}
	return controller.Resolve(ctx, requestID, decision)
}

// ResolveInput answers a structured user-input request. It remains a separate
// command from approval resolution because the response carries typed form data
// (or URL consent), not a provider-offered permission id.
func (s *Service) ResolveInput(
	ctx context.Context,
	id domain.SessionID,
	requestID string,
	response ports.ChatInputResponse,
) error {
	if _, err := s.requireChatSession(ctx, id); err != nil {
		return err
	}
	controller, err := s.Controller(id)
	if err != nil {
		return err
	}
	if err := s.store.RecordSessionEngaged(ctx, id, s.now()); err != nil {
		return err
	}
	err = controller.ResolveInput(ctx, requestID, response)
	var asMessage *ports.ChatInputAnswerMessage
	if !errors.As(err, &asMessage) {
		return err
	}
	_, err = s.Send(ctx, id, asMessage.UserMessage(requestID))
	return err
}

// ResolveInputForOwner answers structured input for an owner-specific controller.
func (s *Service) ResolveInputForOwner(ctx context.Context, owner domain.ConversationOwner, requestID string, response ports.ChatInputResponse) error {
	controller, err := s.ControllerForOwner(owner)
	if err != nil {
		return err
	}
	err = controller.ResolveInput(ctx, requestID, response)
	var asMessage *ports.ChatInputAnswerMessage
	if !errors.As(err, &asMessage) {
		return err
	}
	_, err = s.SendForOwner(ctx, owner, asMessage.UserMessage(requestID))
	return err
}

// Interrupt cancels a session's in-flight turn.
func (s *Service) Interrupt(ctx context.Context, id domain.SessionID) error {
	ctx, releaseMutation, err := s.beginReplacementMutation(ctx, id)
	if err != nil {
		return err
	}
	defer releaseMutation()
	if _, err := s.requireChatSession(ctx, id); err != nil {
		return err
	}
	controller, err := s.Controller(id)
	if err != nil {
		return err
	}
	return controller.Interrupt(ctx)
}

// InterruptPreservingQueue interrupts a session's in-flight turn without cancelling queued messages.
func (s *Service) InterruptPreservingQueue(ctx context.Context, id domain.SessionID) error {
	if _, err := s.requireChatSession(ctx, id); err != nil {
		return err
	}
	controller, err := s.Controller(id)
	if err != nil {
		return err
	}
	return controller.InterruptPreservingQueue(ctx)
}

// InterruptTurn cancels a session's in-flight turn only while it is still the
// turn the user pressed Stop on. See Controller.InterruptTurn.
func (s *Service) InterruptTurn(ctx context.Context, id domain.SessionID, turnID string) error {
	return s.InterruptTurnWithCleanup(ctx, id, turnID, nil)
}

// InterruptTurnWithCleanup defers queued switches until the stopped turn's subagent cleanup returns.
func (s *Service) InterruptTurnWithCleanup(ctx context.Context, id domain.SessionID, turnID string, cleanup func() error) error {
	if _, err := s.requireChatSession(ctx, id); err != nil {
		return err
	}
	controller, err := s.Controller(id)
	if err != nil {
		return err
	}
	if cleanup == nil {
		return controller.InterruptTurn(ctx, turnID)
	}
	controller.mu.Lock()
	controller.stopCleanups++
	controller.mu.Unlock()
	defer func() {
		controller.mu.Lock()
		controller.stopCleanups--
		release := controller.stopCleanups == 0 && controller.queuedSwitchDeferred
		if release {
			controller.queuedSwitchDeferred = false
		}
		controller.mu.Unlock()
		if release {
			controller.triggerDrain()
		}
	}()
	if err := controller.InterruptTurn(ctx, turnID); err != nil {
		return err
	}
	return cleanup()
}

// InterruptForOwner cancels the in-flight turn for an owner-specific controller.
func (s *Service) InterruptForOwner(ctx context.Context, owner domain.ConversationOwner) error {
	controller, err := s.ControllerForOwner(owner)
	if err != nil {
		return err
	}
	return controller.Interrupt(ctx)
}

// ArmChatHandoff closes source intake and queue dispatch at
// interface-transition acceptance time. It is a reversible fence; durable queue
// settlement waits until target preflight succeeds.
func (s *Service) ArmChatHandoff(
	ctx context.Context,
	id domain.SessionID,
	policy domain.SessionInterfaceTransitionPolicy,
) error {
	controller, err := s.Controller(id)
	if errors.Is(err, ErrNoController) {
		return nil
	}
	if err != nil {
		return err
	}
	if controller.State() == ports.ChatControllerStopped {
		return nil
	}
	return controller.ArmHandoff(ctx, policy)
}

// PrepareChatHandoff closes source intake and makes the controller quiescent.
// Session Manager remains responsible for stopping it and starting the target;
// keeping that sequencing outside this package preserves the one-writer rule.
func (s *Service) PrepareChatHandoff(
	ctx context.Context,
	id domain.SessionID,
	policy domain.SessionInterfaceTransitionPolicy,
) error {
	controller, err := s.Controller(id)
	if errors.Is(err, ErrNoController) {
		// A dead/missing source controller is already quiescent. Session Manager
		// can safely stop (a no-op) and resume the native conversation in TUI,
		// which is also the useful recovery path for a broken Chat process.
		return nil
	}
	if err != nil {
		return err
	}
	if controller.State() == ports.ChatControllerStopped {
		return nil
	}
	if err := controller.BeginHandoff(ctx, policy); err != nil {
		return err
	}
	s.mu.Lock()
	if turn := controller.HandoffInterruptedTurn(); turn != "" {
		s.handoffInterrupted[id] = turn
	} else {
		delete(s.handoffInterrupted, id)
	}
	s.mu.Unlock()
	return nil
}

// AbortChatHandoff reopens the existing controller when the user cancels before
// Session Manager has stopped it.
func (s *Service) AbortChatHandoff(id domain.SessionID) {
	s.mu.Lock()
	delete(s.handoffInterrupted, id)
	s.mu.Unlock()
	controller, err := s.Controller(id)
	if err == nil {
		controller.AbortHandoff()
	}
}

// Stop closes a session's controller. Safe to call for a session that has none.
func (s *Service) Stop(ctx context.Context, id domain.SessionID) error {
	return s.stop(ctx, id, false)
}

// RetireChat closes the controller and settles its queue for a permanent Kill.
func (s *Service) RetireChat(ctx context.Context, id domain.SessionID) error {
	return s.stop(ctx, id, true)
}

func (s *Service) stop(ctx context.Context, id domain.SessionID, retireQueue bool) (err error) {
	owner := domain.SessionConversationOwner(id)
	gate := s.controllerGate(owner)
	if err := gate.lock(ctx); err != nil {
		return err
	}
	defer gate.unlock()
	if retireQueue {
		defer func() {
			if err == nil {
				err = s.store.SettleRetiredControllerTurns(ctx, id, s.now())
			}
		}()
	}
	// Each side is marked closed before its host stops, and a host that fails to
	// stop stays queued for the periodic cleanup retry. Stopping the main chat
	// (Exit agent, agent switch, spawn rollback) must not depend on it.
	if err := s.closeSessionSides(ctx, id); err != nil {
		s.log.Warn("side chat cleanup deferred while stopping session", "session", id, "error", err)
	}
	s.viewMu.Lock()
	delete(s.viewClosedAt, id)
	delete(s.viewLeases, id)
	s.viewMu.Unlock()

	s.mu.RLock()
	controller, ok := s.controllers[id]
	s.mu.RUnlock()
	if !ok {
		s.mu.Lock()
		delete(s.startConfigs, owner)
		s.mu.Unlock()
		var stopErr error
		if s.stopProviderHost != nil {
			stopErr = s.stopProviderHost(ctx, id)
		}
		if _, canDiagnose := s.store.(outboundAttentionStore); s.stopProviderHost != nil && stopErr == nil && canDiagnose {
			if conversation, lookupErr := s.store.ConversationForSession(ctx, id); lookupErr == nil {
				if attentionErr := outboundAttention(ctx, s.store, id, "conversation:"+conversation.ID, true, s.now()); attentionErr != nil {
					s.log.Warn("outbound attention cleanup failed", "session", id, "code", "CHAT_ATTENTION_CLEANUP_FAILED")
				}
			} else {
				s.log.Warn("outbound attention owner unavailable", "session", id, "code", "CHAT_ATTENTION_CLEANUP_FAILED")
			}
		}
		return errors.Join(stopErr, s.clearHibernation(ctx, id))
	}
	controller.mu.Lock()
	preserved := controller.preserveProviderOnStop
	hibernating := controller.handoff == controllerHandoffHibernate
	controller.mu.Unlock()
	var hostErr error
	if hibernating && s.stopProviderHost != nil {
		// Hibernate may already have consumed the adapter's close-once guard.
		// Explicit Kill can still retry authenticated shutdown of this owner.
		hostErr = s.stopProviderHost(ctx, id)
	}
	err = errors.Join(hostErr, controller.Terminate(ctx))
	if preserved && !hibernating && s.stopProviderHost != nil {
		// Close may already have retired this handle (for example after a failed
		// projection). Explicit Stop targets current session ownership under the
		// start/stop gate; a stale handle's Terminate must not target a replacement.
		err = errors.Join(err, s.stopProviderHost(ctx, id))
	}

	// Keep the only handle to a controller whose event stream has not ended. A
	// caller can then retry the idempotent close rather than assuming a timeout
	// killed it and launching a second writer. Once stopped, remove only this
	// generation so a concurrent replacement can never be deleted accidentally.
	select {
	case <-controller.stopped:
		if hibernating {
			// Hibernation may have stopped the projector before it could settle in-flight work.
			err = errors.Join(err, controller.cleanupOwnedControllerWork(ctx, s.now()))
		}
		s.mu.Lock()
		if current, found := s.controllers[id]; found && current == controller {
			delete(s.controllers, id)
		}
		delete(s.startConfigs, owner)
		s.mu.Unlock()
	default:
	}
	err = errors.Join(err, s.clearHibernation(ctx, id))
	if err == nil {
		if attentionErr := controller.outboundAttention(ctx, true); attentionErr != nil {
			s.log.Warn("outbound attention cleanup failed", "session", id, "code", "CHAT_ATTENTION_CLEANUP_FAILED")
		}
	}
	return err
}

// ReviewStopScope reads the original provider scope from a specific reviewer controller.
func (s *Service) ReviewStopScope(ctx context.Context, reviewID, generation string) (*domain.CompactionProcessScope, error) {
	controller, err := s.ControllerForOwner(domain.ReviewConversationOwner(reviewID))
	if err != nil {
		return nil, err
	}
	if generation == "" || controller.generation != generation {
		return nil, ErrNoController
	}
	reader, ok := controller.conv.(ports.ChatCompactionScopeReader)
	if !ok {
		return nil, ports.ErrChatCompactionScopeUnsupported
	}
	scopeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	scope, err := reader.CompactionScope(scopeCtx)
	return scope.Processes, err
}

// StopReviewGeneration closes only the expected reviewer controller.
func (s *Service) StopReviewGeneration(ctx context.Context, reviewID, generation string) error {
	if generation == "" {
		return ErrNoController
	}
	return s.stopForOwner(ctx, domain.ReviewConversationOwner(reviewID), generation)
}

// StopForOwner closes a typed-owner controller without touching its parent
// worker's Chat controller.
func (s *Service) StopForOwner(ctx context.Context, owner domain.ConversationOwner) error {
	return s.stopForOwner(ctx, owner, "")
}

func (s *Service) stopForOwner(ctx context.Context, owner domain.ConversationOwner, expectedGeneration string) error {
	if owner.Kind == domain.ConversationOwnerSession {
		return s.Stop(ctx, domain.SessionID(owner.ID))
	}
	gate := s.controllerGate(owner)
	if err := gate.lock(ctx); err != nil {
		return err
	}
	defer gate.unlock()

	controller, err := s.ControllerForOwner(owner)
	if expectedGeneration != "" && (err != nil || controller.generation != expectedGeneration) {
		return ErrNoController
	}
	if errors.Is(err, ErrNoController) {
		s.mu.Lock()
		delete(s.startConfigs, owner)
		s.mu.Unlock()
		return nil
	}
	if err != nil {
		return err
	}
	err = controller.Terminate(ctx)
	if err == nil && expectedGeneration != "" && !controller.providerTerminationStarted {
		err = ports.ErrChatRecoveryInconclusive
	}
	select {
	case <-controller.stopped:
		s.mu.Lock()
		if s.ownerControllers[owner] == controller {
			delete(s.ownerControllers, owner)
			delete(s.startConfigs, owner)
			if owner.Kind == domain.ConversationOwnerSession {
				delete(s.controllers, controller.sessionID)
			}
		}
		s.mu.Unlock()
	default:
	}
	if err == nil {
		if attentionErr := controller.outboundAttention(ctx, true); attentionErr != nil {
			s.log.Warn("outbound attention cleanup failed", "session", controller.sessionID, "code", "CHAT_ATTENTION_CLEANUP_FAILED")
		}
	}
	return err
}

// TerminateAll stops every owned provider on explicit desktop quit.
func (s *Service) TerminateAll(ctx context.Context) error {
	if s.sides != nil {
		s.sides.stopAll()
	}
	s.mu.RLock()
	owners := make([]domain.ConversationOwner, 0, len(s.ownerControllers))
	for owner := range s.ownerControllers {
		owners = append(owners, owner)
	}
	s.mu.RUnlock()
	errs := make(chan error, len(owners))
	var workers sync.WaitGroup
	for _, owner := range owners {
		workers.Go(func() {
			if err := s.StopForOwner(ctx, owner); err != nil {
				errs <- errors.Errorf("stop chat owner %s/%s: %w", owner.Kind, owner.ID, err)
			}
		})
	}
	workers.Wait()
	close(errs)
	var failures []error
	for err := range errs {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// StopAll closes every controller, for daemon shutdown.
func (s *Service) StopAll(ctx context.Context) error {
	if err := s.PreflightShutdown(ctx); err != nil {
		return err
	}
	if s.sides != nil {
		s.sides.stopAll()
		s.sides.clearSettledAttention(ctx)
	}
	s.mu.Lock()
	type shutdownTarget struct {
		owner      domain.ConversationOwner
		id         domain.SessionID
		controller *Controller
	}
	targets := make([]shutdownTarget, 0, len(s.ownerControllers))
	for owner, controller := range s.ownerControllers {
		targets = append(targets, shutdownTarget{owner: owner, id: controller.sessionID, controller: controller})
	}
	s.mu.Unlock()
	slices.SortFunc(targets, func(a, b shutdownTarget) int {
		return strings.Compare(string(a.owner.Kind)+":"+a.owner.ID, string(b.owner.Kind)+":"+b.owner.ID)
	})

	var closeErrors []error
	for _, target := range targets {
		gate := s.controllerGate(target.owner)
		// Take an uncontended gate immediately so an expired shared shutdown
		// context cannot skip Close. If Start/Stop/edit/branch already holds it,
		// wait only until the original deadline — never past ShutdownTimeout.
		if !gate.tryLock() {
			if err := gate.lock(ctx); err != nil {
				s.log.Error("failed to lock chat controller gate during shutdown", "session", target.id, "error", err)
				closeErrors = append(closeErrors, ports.ErrChatShutdownNotSettled)
				continue
			}
		}
		s.mu.RLock()
		current, ok := s.ownerControllers[target.owner]
		s.mu.RUnlock()
		if !ok || current != target.controller {
			gate.unlock()
			continue
		}
		if err := target.controller.closeAfterPreflight(ctx); err != nil {
			closeErrors = append(closeErrors, err)
		}
		select {
		case <-target.controller.stopped:
			s.mu.Lock()
			if current, ok := s.ownerControllers[target.owner]; ok && current == target.controller {
				delete(s.ownerControllers, target.owner)
				delete(s.startConfigs, target.owner)
				if target.owner.Kind == domain.ConversationOwnerSession {
					delete(s.controllers, target.id)
				}
			}
			s.mu.Unlock()
		default:
		}
		gate.unlock()
	}
	return errors.Join(closeErrors...)
}

// Snapshot is the durable read model a client bootstraps from.
type Snapshot struct {
	Conversation                     domain.ConversationRecord
	ActiveBranch                     domain.ConversationBranch
	EditFloorSequence                int64
	NativeForkAvailableAfterSequence int64
	SessionID                        domain.SessionID
	Harness                          domain.AgentHarness
	Mode                             domain.SessionMode
	Controller                       ports.ChatControllerState
	Turns                            []domain.ConversationTurn
	Messages                         []domain.ConversationMessage
	Activities                       []domain.ConversationActivity
	BranchPoints                     []domain.ConversationBranchPoint
	BranchedFromEarlierMessage       bool
	OldestSequence                   int64
	HasMoreBefore                    bool
	// AfterSequence is the floor of a tail read, or zero for a whole page.
	AfterSequence int64
	// BatchedDeliveries links queued turns AO batched into another turn's input.
	BatchedDeliveries []domain.ConversationBatchedDelivery
	// Usage and RateLimits are current state carried on the snapshot the client
	// already polls, rather than timeline entries or a second request. Both are nil
	// until the provider has reported, so a client can tell "not known yet" from a
	// real zero.
	Usage      *domain.ConversationUsage
	RateLimits *domain.ConversationRateLimits
	// Capabilities is what this session's provider can actually do, so a client can
	// decide what to offer BEFORE offering it. Without this the only way to find out
	// is to try: a session whose harness cannot steer would still draw "Steer this
	// turn", take the press, and withdraw the control on the refusal — which reads
	// as a bug rather than as a harness difference. That matters as soon as a second
	// driver lands, and the abilities already differ per install today. Nil when no
	// controller is live, because an unstarted session's abilities are not yet known
	// and guessing them is how a control appears and then vanishes.
	Capabilities ports.ChatCapabilities
}

// SnapshotReader is the durable read the service serves snapshots from. Kept
// separate from Store so the write path and the read path can be satisfied
// independently.
type SnapshotReader interface {
	LoadConversationSnapshot(ctx context.Context, conversationID string) (ConversationRows, error)
}

// SnapshotPageReader is the production bounded-history path. It is separate from
// SnapshotReader so existing tests and recovery tools can still request a full
// snapshot explicitly.
type SnapshotPageReader interface {
	// afterSequence is a floor: rows at or below it are left out. Zero reads a whole page.
	LoadConversationSnapshotPage(ctx context.Context, conversationID string, beforeSequence, afterSequence, limit int64) (ConversationRows, error)
}

// skipSettledReplay drops a replayed turn's lifecycle and plan events when
// projecting them would change nothing (SDR-PR1 D7): AO holds the same turn,
// the settlement would write AO's current state (the store's own keep-failure
// rule decides), no other event of that turn survived reconciliation, and its
// last plan encodes as AO's plan row. Anything else is projected as before, in
// order. It returns the kept events and the skipped event and turn counts.
func skipSettledReplay(events []ports.ChatEvent, turns []domain.ConversationTurn, activities []domain.ConversationActivity) ([]ports.ChatEvent, int, int) {
	stored := make(map[string]domain.ConversationTurn, len(turns))
	for _, turn := range turns {
		if turn.ProviderTurnID != "" {
			stored[turn.ProviderTurnID] = turn
		}
	}
	planRows := make(map[string][]byte)
	for _, activity := range activities {
		if activity.Kind == domain.ActivityKindPlan && strings.HasPrefix(activity.ProviderItemID, "ao-plan-") {
			planRows[activity.ProviderItemID] = activity.Detail
		}
	}
	type replayTurn struct {
		completed *ports.ChatEvent
		plan      *domain.ConversationPlan
		other     bool
	}
	replay := make(map[string]*replayTurn)
	for i, event := range events {
		if event.ProviderTurnID == "" {
			continue
		}
		turn := replay[event.ProviderTurnID]
		if turn == nil {
			turn = &replayTurn{}
			replay[event.ProviderTurnID] = turn
		}
		switch event.Kind {
		case ports.ChatEventTurnStarted:
		case ports.ChatEventTurnCompleted:
			turn.completed = &events[i]
		case ports.ChatEventPlanUpdated:
			if event.Plan != nil {
				turn.plan = event.Plan
			}
		default:
			turn.other = true
		}
	}
	skip := make(map[string]bool)
	for id, turn := range replay {
		current, ok := stored[id]
		if !ok || turn.other || turn.completed == nil || unknownCompaction(*turn.completed) {
			continue
		}
		message := ""
		if turn.completed.Err != nil {
			message = turn.completed.Err.Error()
		}
		if domain.SettledTurnStateKeepingFailure(current.State, current.ErrorMessage, settledTurnState(*turn.completed), message) != current.State {
			continue
		}
		if turn.plan != nil && !samePlanDetail(planDetail(*turn.plan, time.Time{}), planRows["ao-plan-"+id]) {
			continue
		}
		skip[id] = true
	}
	if len(skip) == 0 {
		return events, 0, 0
	}
	// A cross-turn list's current copy is the one written last. Once an earlier
	// copy is re-projected (its turn changed), every later copy must be written
	// again after it, as an unfiltered replay would, or the older list would
	// become current.
	spanningFrom := len(events)
	for i, event := range events {
		if event.Kind == ports.ChatEventPlanUpdated && event.Plan != nil && event.Plan.SpansTurns && !skip[event.ProviderTurnID] {
			spanningFrom = i
			break
		}
	}
	kept := make([]ports.ChatEvent, 0, len(events))
	for i, event := range events {
		laterSpanningCopy := event.Kind == ports.ChatEventPlanUpdated && event.Plan != nil && event.Plan.SpansTurns && i > spanningFrom
		if skip[event.ProviderTurnID] && !laterSpanningCopy && (event.Kind == ports.ChatEventTurnStarted || event.Kind == ports.ChatEventTurnCompleted || event.Kind == ports.ChatEventPlanUpdated) {
			continue
		}
		kept = append(kept, event)
	}
	return kept, len(events) - len(kept), len(skip)
}

// samePlanDetail compares two plan payloads by content. A cross-turn list's
// writtenAt and superseded flag, and each step's worked mark, are AO's own
// bookkeeping (ReconcileSpanningPlans recomputes which copy is current), not
// the plan, and a skipped turn leaves AO's flags as they are.
func samePlanDetail(replayed, stored []byte) bool {
	var a, b map[string]any
	if json.Unmarshal(replayed, &a) != nil || json.Unmarshal(stored, &b) != nil {
		return false
	}
	for _, detail := range []map[string]any{a, b} {
		delete(detail, "writtenAt")
		delete(detail, "superseded")
		steps, _ := detail["steps"].([]any)
		for _, step := range steps {
			if fields, ok := step.(map[string]any); ok {
				delete(fields, "worked")
			}
		}
	}
	return reflect.DeepEqual(a, b)
}

// chatEventKindCounts summarizes events by kind for the import log (counts only).
func chatEventKindCounts(events []ports.ChatEvent) string {
	counts := make(map[ports.ChatEventKind]int)
	for _, event := range events {
		counts[event.Kind]++
	}
	kinds := make([]string, 0, len(counts))
	for kind, n := range counts {
		kinds = append(kinds, string(kind)+"="+strconv.Itoa(n))
	}
	slices.Sort(kinds)
	return strings.Join(kinds, ",")
}

// ConversationRows is the raw durable read.
type ConversationRows struct {
	Conversation                     domain.ConversationRecord
	ActiveBranch                     domain.ConversationBranch
	EditFloorSequence                int64
	NativeForkAvailableAfterSequence int64
	Turns                            []domain.ConversationTurn
	Messages                         []domain.ConversationMessage
	Activities                       []domain.ConversationActivity
	BranchPoints                     []domain.ConversationBranchPoint
	BranchedFromEarlierMessage       bool
	OldestSequence                   int64
	HasMoreBefore                    bool
	AfterSequence                    int64
	// BatchedDeliveries links queued turns AO batched into another turn's input.
	BatchedDeliveries []domain.ConversationBatchedDelivery
}

// idleControllerState is what a session with no live controller reports. A
// session that is still starting is connecting, not stopped: nothing has
// stopped, and a client that reads "stopped" hides the composer on a session
// the user is meant to keep typing into.
func idleControllerState(record domain.SessionRecord) ports.ChatControllerState {
	if record.IsTerminated {
		return ports.ChatControllerStopped
	}
	if record.ProvisionState.IsProvisioning() {
		return ports.ChatControllerConnecting
	}
	if record.HibernatedAt != nil {
		return ports.ChatControllerHibernated
	}
	return ports.ChatControllerStopped
}

// withDispatchingTurnRunning reports the turn being dispatched as running. Its row
// stays queued until the provider binds it, but a client reads queued as "waiting
// behind other work", which is false for a message sent to an idle agent.
func withDispatchingTurnRunning(turns []domain.ConversationTurn, dispatching ...string) []domain.ConversationTurn {
	var out []domain.ConversationTurn
	for i := range turns {
		if turns[i].State != domain.TurnStateQueued || !slices.Contains(dispatching, turns[i].ID) {
			continue
		}
		if out == nil {
			out = append([]domain.ConversationTurn(nil), turns...)
		}
		out[i].State = domain.TurnStateRunning
	}
	if out == nil {
		return turns
	}
	return out
}

// Snapshot reads a session's conversation.
//
// It does not require a live controller: history must remain readable after the
// agent process is gone, which is the whole point of persisting it. The
// controller state is reported separately so the client can distinguish "no
// history" from "agent not running".
func (s *Service) Snapshot(ctx context.Context, id domain.SessionID) (Snapshot, error) {
	record, err := s.requireReadableConversation(ctx, id)
	if err != nil {
		return Snapshot{}, err
	}

	if record.NeedsImportResume() {
		return s.importedSnapshot(ctx, record, 0, 100)
	}

	conversation, err := s.store.ConversationForSession(ctx, id)
	if errors.Is(err, domain.ErrNoConversation) {
		return s.snapshotWithoutCurrentConversation(ctx, record, 0, 0)
	}

	if err != nil {
		return Snapshot{}, errors.Errorf("conversation for %s: %w", id, err)
	}

	rows, err := s.reader.LoadConversationSnapshot(ctx, conversation.ID)
	if err != nil {
		return Snapshot{}, errors.Errorf("load conversation %s: %w", conversation.ID, err)
	}

	waking := s.isWaking(id)
	state := idleControllerState(record)
	if waking && !record.IsTerminated && state == ports.ChatControllerStopped {
		state = ports.ChatControllerHibernated
	}
	var caps ports.ChatCapabilities
	var dispatching []string
	if controller, err := s.Controller(id); err == nil {
		dispatching = controller.DispatchingTurnIDs()
		if live := controller.State(); (record.HibernatedAt == nil && !waking) || live != ports.ChatControllerStopped {
			state = live
			caps = controller.Capabilities()
		}
		// Overlay current controller choices; plan mode remains live-only.
		live := controller.Settings()
		rows.Conversation.Settings.FastMode, rows.Conversation.Settings.AgentFastMode, rows.Conversation.Settings.PlanMode = live.FastMode, live.AgentFastMode, live.PlanMode
		rows.Conversation.Settings, err = controller.projectedLegacySettings(ctx, rows.Conversation.Settings)
		if err != nil {
			return Snapshot{}, err
		}
	}
	// A controller that is starting is connecting, not stopped: the UI shows
	// its progress instead of offering Resume.
	if state == ports.ChatControllerStopped && !record.IsTerminated && s.controllerStarting(id) {
		state = ports.ChatControllerConnecting
	}

	return Snapshot{
		Conversation:                     rows.Conversation,
		ActiveBranch:                     rows.ActiveBranch,
		EditFloorSequence:                rows.EditFloorSequence,
		NativeForkAvailableAfterSequence: rows.NativeForkAvailableAfterSequence,
		SessionID:                        id,
		Harness:                          record.Harness,
		Mode:                             domain.NormalizeSessionMode(record.Mode),
		Controller:                       state,
		Turns:                            withDispatchingTurnRunning(rows.Turns, dispatching...),
		Messages:                         rows.Messages,
		Activities:                       rows.Activities,
		BranchPoints:                     rows.BranchPoints,
		BranchedFromEarlierMessage:       rows.BranchedFromEarlierMessage,
		BatchedDeliveries:                rows.BatchedDeliveries,
		Capabilities:                     caps,
		Usage:                            rows.Conversation.Usage,
		RateLimits:                       rows.Conversation.RateLimits,
	}, nil
}

// SnapshotForReview reads a reviewer-owned chat narrative without treating the
// reviewer row as an AO session.
func (s *Service) SnapshotForReview(ctx context.Context, reviewID string) (Snapshot, error) {
	store, ok := s.store.(reviewerConversationStore)
	if !ok {
		return Snapshot{}, errors.New("reviewer conversation store is unavailable")
	}
	review, found, err := store.GetReviewByID(ctx, reviewID)
	if err != nil {
		return Snapshot{}, err
	}
	if !found {
		return Snapshot{}, ports.ErrSessionNotFound
	}
	if review.InterfaceMode != domain.ReviewerInterfaceChat {
		return Snapshot{}, ErrNotChatMode
	}
	conversation, err := store.ConversationForReview(ctx, reviewID)
	if errors.Is(err, domain.ErrNoConversation) {
		return Snapshot{SessionID: review.SessionID, Harness: domain.AgentHarness(review.Harness), Mode: domain.SessionModeChat, Controller: ports.ChatControllerStopped}, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	rows, err := s.reader.LoadConversationSnapshot(ctx, conversation.ID)
	if err != nil {
		return Snapshot{}, err
	}
	return s.snapshotForReviewRows(review, rows), nil
}

func (s *Service) snapshotForReviewRows(review domain.Review, rows ConversationRows) Snapshot {
	state := ports.ChatControllerStopped
	var caps ports.ChatCapabilities
	var dispatching []string
	if controller, err := s.ControllerForOwner(domain.ReviewConversationOwner(review.ID)); err == nil {
		state, caps = controller.State(), controller.Capabilities()
		dispatching = controller.DispatchingTurnIDs()
	}
	return Snapshot{Conversation: rows.Conversation, ActiveBranch: rows.ActiveBranch, EditFloorSequence: rows.EditFloorSequence, NativeForkAvailableAfterSequence: rows.NativeForkAvailableAfterSequence, SessionID: review.SessionID, Harness: domain.AgentHarness(review.Harness), Mode: domain.SessionModeChat, Controller: state, Turns: withDispatchingTurnRunning(rows.Turns, dispatching...), Messages: rows.Messages, Activities: rows.Activities, BranchPoints: rows.BranchPoints, BranchedFromEarlierMessage: rows.BranchedFromEarlierMessage, OldestSequence: rows.OldestSequence, HasMoreBefore: rows.HasMoreBefore, BatchedDeliveries: rows.BatchedDeliveries, Capabilities: caps, Usage: rows.Conversation.Usage, RateLimits: rows.Conversation.RateLimits}
}

// SnapshotPage reads one bounded timeline page. The live conversation metadata
// remains current on every page; only turns/messages/activities are windowed.
//
// A positive afterSequence reads only the tail after it; AfterSequence echoes it
// when the reader applied it.
func (s *Service) SnapshotPage(ctx context.Context, id domain.SessionID, beforeSequence, afterSequence, limit int64) (Snapshot, error) {
	record, err := s.requireReadableConversation(ctx, id)
	if err != nil {
		return Snapshot{}, err
	}
	if record.NeedsImportResume() {
		return s.importedSnapshot(ctx, record, beforeSequence, limit)
	}

	conversation, err := s.store.ConversationForSession(ctx, id)
	if errors.Is(err, domain.ErrNoConversation) {
		return s.snapshotWithoutCurrentConversation(ctx, record, beforeSequence, limit)
	}

	if err != nil {
		return Snapshot{}, errors.Errorf("conversation for %s: %w", id, err)
	}
	if s.pageReader == nil {
		// A non-production reader (normally a focused test fake) can retain the
		// old full read. Production always wires PageReader.
		return s.Snapshot(ctx, id)
	}
	rows, err := s.pageReader.LoadConversationSnapshotPage(ctx, conversation.ID, beforeSequence, afterSequence, limit)
	if err != nil {
		return Snapshot{}, errors.Errorf("load conversation page %s: %w", conversation.ID, err)
	}
	if source := record.Metadata.ImportSource; source != nil && source.HistoryThrough > 0 && !rows.HasMoreBefore && rows.AfterSequence == 0 {
		if rows, err = s.withImportedHistory(ctx, id, source.HistoryThrough, rows, beforeSequence, limit); err != nil {
			return Snapshot{}, err
		}
	}
	waking := s.isWaking(id)
	state := idleControllerState(record)
	if waking && !record.IsTerminated && state == ports.ChatControllerStopped {
		state = ports.ChatControllerHibernated
	}
	var caps ports.ChatCapabilities
	var dispatching []string
	if controller, err := s.Controller(id); err == nil {
		dispatching = controller.DispatchingTurnIDs()
		if live := controller.State(); (record.HibernatedAt == nil && !waking) || live != ports.ChatControllerStopped {
			state = live
			caps = controller.Capabilities()
		}
		// Overlay current controller choices; plan mode remains live-only.
		live := controller.Settings()
		rows.Conversation.Settings.FastMode, rows.Conversation.Settings.AgentFastMode, rows.Conversation.Settings.PlanMode = live.FastMode, live.AgentFastMode, live.PlanMode
		rows.Conversation.Settings, err = controller.projectedLegacySettings(ctx, rows.Conversation.Settings)
		if err != nil {
			return Snapshot{}, err
		}
	}
	// A controller that is starting is connecting, not stopped: the UI shows
	// its progress instead of offering Resume.
	if state == ports.ChatControllerStopped && !record.IsTerminated && s.controllerStarting(id) {
		state = ports.ChatControllerConnecting
	}
	return Snapshot{
		Conversation:                     rows.Conversation,
		ActiveBranch:                     rows.ActiveBranch,
		EditFloorSequence:                rows.EditFloorSequence,
		NativeForkAvailableAfterSequence: rows.NativeForkAvailableAfterSequence,
		SessionID:                        id,
		Harness:                          record.Harness,
		Mode:                             domain.NormalizeSessionMode(record.Mode),
		Controller:                       state,
		Turns:                            withDispatchingTurnRunning(rows.Turns, dispatching...),
		Messages:                         rows.Messages,
		Activities:                       rows.Activities,
		BranchPoints:                     rows.BranchPoints,
		BranchedFromEarlierMessage:       rows.BranchedFromEarlierMessage,
		OldestSequence:                   rows.OldestSequence,
		HasMoreBefore:                    rows.HasMoreBefore,
		AfterSequence:                    rows.AfterSequence,
		BatchedDeliveries:                rows.BatchedDeliveries,
		Capabilities:                     caps,
		Usage:                            rows.Conversation.Usage,
		RateLimits:                       rows.Conversation.RateLimits,
	}, nil
}

// SnapshotPageForReview returns a paginated snapshot of a reviewer-owned chat.
func (s *Service) SnapshotPageForReview(ctx context.Context, reviewID string, beforeSequence, limit int64) (Snapshot, error) {
	if s.pageReader == nil {
		return s.SnapshotForReview(ctx, reviewID)
	}
	store, ok := s.store.(reviewerConversationStore)
	if !ok {
		return Snapshot{}, errors.New("reviewer conversation store is unavailable")
	}
	review, found, err := store.GetReviewByID(ctx, reviewID)
	if err != nil {
		return Snapshot{}, err
	}
	if !found {
		return Snapshot{}, ports.ErrSessionNotFound
	}
	if review.InterfaceMode != domain.ReviewerInterfaceChat {
		return Snapshot{}, ErrNotChatMode
	}
	conversation, err := store.ConversationForReview(ctx, reviewID)
	if errors.Is(err, domain.ErrNoConversation) {
		return s.SnapshotForReview(ctx, reviewID)
	}
	if err != nil {
		return Snapshot{}, err
	}
	rows, err := s.pageReader.LoadConversationSnapshotPage(ctx, conversation.ID, beforeSequence, 0, limit)
	if err != nil {
		return Snapshot{}, err
	}
	return s.snapshotForReviewRows(review, rows), nil
}

// SnapshotReaderFunc adapts a plain function to SnapshotReader. The daemon wiring
// uses it to convert the store's own snapshot type, so this package never has to
// import the storage layer.
type SnapshotReaderFunc func(ctx context.Context, conversationID string) (ConversationRows, error)

// LoadConversationSnapshot satisfies SnapshotReader.
func (f SnapshotReaderFunc) LoadConversationSnapshot(
	ctx context.Context,
	conversationID string,
) (ConversationRows, error) {
	return f(ctx, conversationID)
}

// SnapshotPageReaderFunc adapts a function to SnapshotPageReader.
type SnapshotPageReaderFunc func(ctx context.Context, conversationID string, beforeSequence, afterSequence, limit int64) (ConversationRows, error)

// LoadConversationSnapshotPage satisfies SnapshotPageReader.
func (f SnapshotPageReaderFunc) LoadConversationSnapshotPage(
	ctx context.Context,
	conversationID string,
	beforeSequence, afterSequence, limit int64,
) (ConversationRows, error) {
	return f(ctx, conversationID, beforeSequence, afterSequence, limit)
}

/* ---- session_manager.ChatLauncher ---------------------------------------- */

// The methods below let the session manager launch a chat controller during spawn
// without importing this package's config types. They are deliberately narrow:
// the manager decides when, this package decides how.

// SupportsChat reports whether a harness has a Chat driver at all, without
// probing the local install. Use it to decide whether Chat is even offerable.
func (s *Service) SupportsChat(harness domain.AgentHarness) bool {
	return s.drivers.SupportsChat(harness)
}

// PreflightChat reports whether a harness can start in chat mode right now.
//
// Called before any durable state exists, so an unsupported request costs nothing
// — no terminated orphan row, no wasted worktree. It never downgrades to TUI:
// that would put the user in a terminal they did not ask for.
func (s *Service) PreflightChat(
	ctx context.Context,
	harness domain.AgentHarness,
	permissions ports.PermissionMode,
) error {
	driver, err := s.drivers.Driver(harness)
	if err != nil {
		return errors.Errorf("%w: %s has no chat driver", ports.ErrChatUnsupported, harness)
	}
	caps, err := s.driverCapabilities(ctx, harness, driver)
	if err != nil {
		return err
	}
	return chatAdmissionError(driver, harness, caps, permissions)
}

// PreflightReplacementChat also requires native resume before a replacement
// can retire its source. Probing starts no controller or provider conversation.
func (s *Service) PreflightReplacementChat(ctx context.Context, harness domain.AgentHarness, permissions ports.PermissionMode) error {
	driver, err := s.drivers.Driver(harness)
	if err != nil {
		return errors.Errorf("%w: %s has no chat driver", ports.ErrChatUnsupported, harness)
	}
	caps, err := s.driverCapabilities(ctx, harness, driver)
	if err != nil {
		return err
	}
	if err := capabilityAdmissionError(harness, caps, permissions); err != nil {
		return err
	}
	if !caps.Has(ports.ChatCapabilityResume) {
		return fmt.Errorf("%w: %s cannot resume a native conversation", ports.ErrChatUnsupported, harness)
	}
	return nil
}

// PermissionModes lists, strictest first, the permission modes harness can run a
// chat in: the ones its capabilities admit (Pi cannot ask, so only bypass) and
// its agent accepts (Kimi runs only in its default). It starts nothing.
func (s *Service) PermissionModes(ctx context.Context, harness domain.AgentHarness) ([]ports.PermissionMode, error) {
	driver, err := s.drivers.Driver(harness)
	if err != nil {
		return nil, errors.Errorf("%w: %s has no chat driver", ports.ErrChatUnsupported, harness)
	}
	caps, err := s.driverCapabilities(ctx, harness, driver)
	if err != nil {
		return nil, err
	}
	checker, _ := driver.(ports.ChatPermissionModeChecker)
	var modes []ports.PermissionMode
	for _, mode := range ports.PermissionModesStrictestFirst {
		if len(ports.MissingCapabilitiesForPermissions(caps, mode)) == 0 && (checker == nil || checker.SupportsPermissionMode(mode)) {
			modes = append(modes, mode)
		}
	}
	return modes, nil
}

// chatAdmissionError keeps preflight and controller admission on the same
// transport floor and provider-native permission contract.
func chatAdmissionError(driver ports.ChatDriver, harness domain.AgentHarness, caps ports.ChatCapabilities, permissions ports.PermissionMode) error {
	if err := capabilityAdmissionError(harness, caps, permissions); err != nil {
		return err
	}
	if checker, ok := driver.(ports.ChatPermissionModeChecker); ok && !checker.SupportsPermissionMode(ports.NormalizePermissionMode(permissions)) {
		return errors.Errorf("%w: %s cannot run with %q", ports.ErrChatPermissionModeUnsupported, harness, permissions)
	}
	return nil
}

// PreflightChatWithEnv checks the task's native prerequisites separately from
// cached global capabilities, before the session manager allocates durable state.
func (s *Service) PreflightChatWithEnv(
	ctx context.Context,
	harness domain.AgentHarness,
	permissions ports.PermissionMode,
	env map[string]string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	driver, err := s.drivers.Driver(harness)
	if err != nil {
		return errors.Errorf("%w: %s has no chat driver", ports.ErrChatUnsupported, harness)
	}
	if validator, ok := driver.(ports.ChatEnvironmentValidator); ok {
		if err := validator.ValidateEnvironment(ctx, env); err != nil {
			return err
		}
	}
	return s.PreflightChat(ctx, harness, permissions)
}

func capabilityAdmissionError(
	harness domain.AgentHarness,
	caps ports.ChatCapabilities,
	permissions ports.PermissionMode,
) error {
	missing := ports.MissingCapabilitiesForPermissions(caps, permissions)
	if len(missing) == 0 {
		return nil
	}
	var allowed []ports.PermissionMode
	for _, mode := range ports.PermissionModesStrictestFirst {
		if mode != ports.NormalizePermissionMode(permissions) && len(ports.MissingCapabilitiesForPermissions(caps, mode)) == 0 {
			allowed = append(allowed, mode)
		}
	}
	return &ports.ChatCapabilityError{
		Harness:                harness,
		Missing:                append([]ports.ChatCapability(nil), missing...),
		AllowedPermissionModes: allowed,
	}
}

// ChatUnavailable maps each of harnesses whose chat adapter is missing to the
// reason. It starts nothing, so it is cheap enough for a picker to ask.
func (s *Service) ChatUnavailable(ctx context.Context, harnesses []domain.AgentHarness) map[domain.AgentHarness]string {
	out := map[domain.AgentHarness]string{}
	for _, harness := range harnesses {
		driver, err := s.drivers.Driver(harness)
		if err != nil {
			continue
		}
		if checker, ok := driver.(ports.ChatInstallChecker); ok {
			if err := checker.CheckChatInstall(ctx); err != nil {
				out[harness] = err.Error()
			}
		}
	}
	return out
}

// branchProviderRebinder moves a branch that never had a turn to a new
// provider conversation.
type branchProviderRebinder interface {
	RebindUnansweredBranchProvider(ctx context.Context, conversationID, branchID, previous, provider string) error
}

// rebindBranchOnReady wraps ready so a committed fresh start also rebinds the
// branch that named the conversation the provider never saved.
func (s *Service) rebindBranchOnReady(
	ctx context.Context,
	ready func(StartResult) (ControllerCommit, error),
	conversationID, branchID, previous string,
) func(StartResult) (ControllerCommit, error) {
	return func(started StartResult) (ControllerCommit, error) {
		commit := ControllerCommit{Conversation: started.Conversation}
		if ready != nil {
			var err error
			if commit, err = ready(started); err != nil {
				return commit, err
			}
		}
		if rebinder, ok := s.store.(branchProviderRebinder); ok {
			if err := rebinder.RebindUnansweredBranchProvider(context.WithoutCancel(ctx), conversationID, branchID, previous, started.ProviderConversationID); err != nil {
				s.log.Warn("rebind unanswered switch branch", "branch", branchID, "error", err)
			}
		}
		return commit, nil
	}
}

// withHandoffNote adds a switch's handoff note to the agent's system prompt. A
// branch keeps its note for life, so every launch on it passes the note again.
// forkHandoffNoteKeeper stores the note a text-handoff fork's agent starts
// with on the branch it runs on.
type forkHandoffNoteKeeper interface {
	SetConversationBranchHandoffNote(ctx context.Context, conversationID, branchID, note string) error
}

func withHandoffNote(systemPrompt, note string) string {
	if note == "" {
		return systemPrompt
	}
	return strings.TrimSpace(strings.TrimSpace(systemPrompt) + "\n\nAO provider handoff context:\n\n" + note)
}

// everyTurnRolledBack reports a conversation that had turns and has none left
// on its active branch that reached the agent: each was rolled back, so the
// agent holds no history either, and the next prompt is its first and must
// carry the standing instructions again. A prompt since that has not reached
// the agent, such as one queued while the session slept or one that failed
// before it was sent, does not count.
// The sequence only grows, so it cannot tell this apart from a conversation
// that still has turns. False when it cannot be read.
func (s *Service) everyTurnRolledBack(ctx context.Context, conversationID string) bool {
	reader, ok := s.store.(interface {
		HasConversationTurns(ctx context.Context, conversationID string) (bool, error)
		HasDispatchedConversationTurn(ctx context.Context, conversationID string) (bool, error)
	})
	if !ok {
		return false
	}
	if had, err := reader.HasConversationTurns(ctx, conversationID); err != nil || !had {
		return false
	}
	kept, err := reader.HasDispatchedConversationTurn(ctx, conversationID)
	return err == nil && !kept
}

// branchUnanswered reports a branch whose agent never had a turn, so its
// provider may never have saved the conversation: one a switch opened (its
// handoff note holds the context), or a provider boundary the session reserved
// for itself, as a replacement orchestrator's first start does over inherited
// project history. Resuming it would fail forever; it can start fresh.
func (s *Service) branchUnanswered(ctx context.Context, session domain.SessionID, conversationID string, branch domain.ConversationBranch) bool {
	switchBranch := branch.Strategy == domain.ConversationBranchStrategyApproximateContext && branch.HandoffNote != ""
	ownBoundary := branch.ParentBranchID != "" && branch.SessionID == session
	turns, ok := s.sessions.(branchTurnReader)
	if !ok || !switchBranch && !ownBoundary {
		return false
	}
	visible, err := turns.ConversationBranchHasVisibleTurn(ctx, conversationID, branch.ID)
	return err == nil && !visible
}

// branchTurnReader answers branchUnanswered with one point query instead of
// loading the whole conversation snapshot on every resume.
type branchTurnReader interface {
	ConversationBranchHasVisibleTurn(ctx context.Context, conversationID, branchID string) (bool, error)
}

// PrewarmChat runs PreflightChat's capability probe in the background so a
// later switch to harness finds it cached: the probe's throwaway provider
// process (up to ~1.3s) otherwise lands on the switch. Failures are not
// cached, so a later switch still reports them. One check per harness runs at a time.
func (s *Service) PrewarmChat(harness domain.AgentHarness) {
	driver, err := s.drivers.Driver(harness)
	if err != nil {
		return
	}
	if _, running := s.prewarming.LoadOrStore(harness, struct{}{}); running {
		return
	}
	go func() {
		defer s.prewarming.Delete(harness)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = s.driverCapabilities(ctx, harness, driver)
	}()
}

// driverCapabilities performs the provider capability probe once per harness for
// the lifetime of this service. Reconciliation can resume many sessions using
// the same provider; launching a throwaway provider process for every one makes
// startup scale with twice the number of sessions. Only successful probes are
// cached, so a repaired install can be retried without a daemon restart. The raw
// capabilities are cached because admission depends on each session's requested
// permission mode.
func (s *Service) driverCapabilities(
	ctx context.Context,
	harness domain.AgentHarness,
	driver ports.ChatDriver,
) (ports.ChatCapabilities, error) {
	s.probeMu.Lock()
	lock := s.probeLocks[harness]
	if lock == nil {
		lock = &sync.Mutex{}
		s.probeLocks[harness] = lock
	}
	s.probeMu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	s.probeMu.Lock()
	caps, ok := s.probed[harness]
	s.probeMu.Unlock()
	if ok {
		return caps, nil
	}
	caps, err := driver.Probe(ctx)
	if err != nil {
		return nil, err
	}
	s.probeMu.Lock()
	s.probed[harness] = caps
	s.probeMu.Unlock()
	return caps, nil
}

// StartChat launches the controller for a freshly created session.
func (s *Service) StartChat(ctx context.Context, cfg StartConfig) (StartResult, error) {
	controller, err := s.Start(ctx, cfg)
	if err != nil {
		return StartResult{}, err
	}
	return controllerStartResult(controller, nil, nil), nil
}

// StartResult is the durable outcome of a launch.
type StartResult = ports.ChatControllerStarted

// StartChatTurn delivers the initial prompt as a normal turn. sender is the
// session (the orchestrator that spawned this one) or automation that wrote it, or empty.
//
// It goes through the controller rather than the mode-gated Send, because the
// session row is still being written when spawn calls this: reading the persisted
// mode here would race the write that sets it.
func (s *Service) StartChatTurn(ctx context.Context, id domain.SessionID, text string, sender ports.PromptSender) (string, error) {
	controller, err := s.Controller(id)
	if err != nil {
		return "", err
	}
	turn, err := controller.Send(ctx, s.resolveSteerSender(ctx, ports.ChatUserMessage{
		Text:               text,
		SenderSessionID:    string(sender.SessionID),
		SenderDisplayName:  sender.AutomationName,
		ClientMessageID:    string(sender.AutomationRunID),
		SpawnOpeningPrompt: true,
		// A brief an orchestrator wrote is still the user's task: it is delivered and
		// queued as theirs, and the sender only names who wrote it.
		AuthoredByUser: sender.SessionID != "",
		// The initial prompt is the user's task brief. Origin records who AUTHORED
		// a message, not who delivered it — the daemon carrying it to the provider
		// no more makes it the daemon's message than the network makes it the
		// network's. Attributing it to the daemon rendered the user's own request
		// as a system notice.
		Origin: domain.MessageOriginHuman,
	}))
	if err != nil {
		return "", err
	}
	return turn.ID, nil
}

// ErrModelsUnsupported reports a driver whose provider cannot enumerate models.
// Distinct from an empty list: "this agent does not offer a choice" is a different
// answer for a client to render than "you have no models available".
var ErrModelsUnsupported = errors.New("chat driver cannot list models")

// ErrConfigOptionsUnsupported reports a conversation whose provider does not
// advertise live session controls. This is an ordinary capability answer: native
// drivers can continue using AO's model/settings surface.
var ErrConfigOptionsUnsupported = errors.New("chat driver has no session config options")

// Models reports what the provider offers for this session, plus what is selected.
//
// Read from the live conversation rather than a table in AO: models are added,
// renamed, hidden per account and gated by entitlement the provider knows about.
func (s *Service) Models(ctx context.Context, id domain.SessionID) ([]ports.ChatModel, domain.ConversationSettings, error) {
	controller, _, release, err := s.readingController(ctx, id)
	if err != nil {
		return nil, domain.ConversationSettings{}, err
	}
	defer release()
	return listModels(ctx, controller)
}

// ModelsForOwner reads the catalog from the owner-specific provider.
func (s *Service) ModelsForOwner(ctx context.Context, owner domain.ConversationOwner) ([]ports.ChatModel, domain.ConversationSettings, error) {
	controller, err := s.ControllerForOwner(owner)
	if err != nil {
		return nil, domain.ConversationSettings{}, err
	}
	models, settings, err := listModels(ctx, controller)
	if err != nil {
		return models, settings, err
	}
	if owner.Kind == domain.ConversationOwnerReview {
		settings, err = s.projectReviewerSettings(ctx, owner.ID, settings)
	}
	return models, settings, err
}

func listModels(ctx context.Context, controller *Controller) ([]ports.ChatModel, domain.ConversationSettings, error) {
	lister, ok := controller.conv.(ports.ChatModelLister)
	if !ok {
		return nil, controller.Settings(), ErrModelsUnsupported
	}
	models, err := lister.ListModels(ctx)
	if err != nil {
		return nil, controller.Settings(), err
	}
	return models, controller.Settings(), nil
}

// ConfigOptions reads provider-owned choices and projects an unstarted local
// selection for polling menus. Entitlements and dependent choices remain live;
// current-turn and effective observations use unprojected provider state.
func (s *Service) ConfigOptions(ctx context.Context, id domain.SessionID) ([]ports.ChatConfigOption, error) {
	controller, record, release, err := s.readingController(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	configurer, ok := controller.conv.(ports.ChatConfigOptionController)
	if !ok {
		return nil, ErrConfigOptionsUnsupported
	}
	options, err := configurer.ListConfigOptions(ctx)
	options = composerConfigOptions(record.Harness, permissionConfigOptions(record.Harness, options))
	if err != nil {
		return options, err
	}
	return controller.projectedLegacyOptions(ctx, options)
}

// SetConfigOption applies one provider-advertised value and returns the complete
// post-change catalog. Callers replace their list because changing the model can
// add or remove effort, fast-mode, and other dependent controls.
func (s *Service) SetConfigOption(
	ctx context.Context,
	id domain.SessionID,
	configID string,
	value ports.ChatConfigOptionValue,
) ([]ports.ChatConfigOption, error) {
	record, err := s.requireChatSession(ctx, id)
	if err != nil {
		return nil, err
	}
	controller, release, err := s.admitControllerWork(ctx, id, wakeForSettings, controllerProviderWork)
	if err != nil {
		return nil, err
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	defer controller.settingsGate.unlock()
	configurer, ok := controller.conv.(ports.ChatConfigOptionController)
	if !ok {
		return nil, ErrConfigOptionsUnsupported
	}
	mutator := controller.agentSettingsMutator()
	if mutator == nil && settingsIdentityPresent(ctx) {
		return nil, apierr.Forbidden("AGENT_SETTINGS_TARGET_DENIED", "This target has no managed settings scheduler")
	}
	if mutator != nil {
		patch, scheduled, err := controller.legacyConfigOptionPatch(ctx, configID, value)
		if err != nil {
			return nil, err
		}
		if scheduled {
			// The durable CAS and controller handoff fence replacement. Like
			// QueueAgentSettings, release this request's work before quiescence.
			release()
			release = nil
			if _, err := mutator.ChangeAgentSettings(ctx, id, patch, controller); err != nil {
				return nil, err
			}
			options, err := configurer.ListConfigOptions(ctx)
			if err != nil {
				return nil, err
			}
			return controller.projectedLegacyOptions(ctx, options)
		}
	}
	controller.sendMu.Lock()
	defer controller.sendMu.Unlock()
	if err := controller.rejectPendingAgentSettings(ctx); err != nil {
		return nil, err
	}
	return s.setConfigOptionLocked(ctx, record, controller, configID, value)
}

// setConfigOptionLocked runs with the controller's settings gate and sendMu held.
func (s *Service) setConfigOptionLocked(
	ctx context.Context,
	record domain.SessionRecord,
	controller *Controller,
	configID string,
	value ports.ChatConfigOptionValue,
) ([]ports.ChatConfigOption, error) {
	id := record.ID
	configurer, ok := controller.conv.(ports.ChatConfigOptionController)
	if !ok {
		return nil, ErrConfigOptionsUnsupported
	}
	if record.Harness == domain.HarnessCopilot {
		if err := copilotConfigOptionAllowed(configID, value); err != nil {
			return nil, err
		}
	}
	previous := controller.Settings()
	_, approvalFixed, err := s.fixedPermissionsFor(ctx, record.Kind, controller.harness)
	if err != nil {
		// A mode pick needs the answer; any other pick just keeps the saved mode.
		if configID == "mode" {
			return nil, err
		}
		approvalFixed = true
	}
	if approvalFixed && configID == "mode" {
		if value.Select, err = fixedModePick(ctx, configurer, record.Harness, value.Select, previous.ApprovalMode); err != nil {
			return nil, err
		}
	}
	aoAutoApprove := record.Harness == domain.HarnessAgy && configID == "mode" && value.Select == agyAOApprovalChoice
	var options []ports.ChatConfigOption
	if aoAutoApprove {
		options, err = configurer.ListConfigOptions(ctx)
	} else {
		options, err = configurer.SetConfigOption(ctx, configID, value)
	}
	if err != nil {
		return nil, err
	}
	if len(options) == 0 {
		if listed, listErr := configurer.ListConfigOptions(ctx); listErr == nil {
			options = listed
		}
	}
	options = permissionConfigOptions(record.Harness, options)
	settings, _ := settingsFromConfigOptions(record.Harness, previous, options, configID, approvalFixed)
	if configID == "mode" && !approvalFixed {
		if mode, ok := explicitModeApproval(options, value.Select); ok {
			settings.ApprovalMode = mode
		}
	}
	if aoAutoApprove && !approvalFixed && settings.ApprovalMode != domain.PermissionModeAuto && settings.ApprovalMode != domain.PermissionModeBypassPermissions {
		settings.ApprovalMode = domain.PermissionModeAuto
	}
	if record.Harness == domain.HarnessClaudeCode {
		// A picked "default" is saved so a relaunch passes --model default and gets
		// the model the picker showed; without it Claude uses settings.json's model.
		if settings.Model == "default" && configID != "model" {
			settings.Model = previous.Model
		}
		if settings.ReasoningEffort == "default" {
			settings.ReasoningEffort = ""
		}
	}
	if isOpenCodeHarness(record.Harness) && configID == "mode" {
		for _, option := range options {
			if option.ID == "mode" {
				settings.OpenCodeMode = option.Current.Select
			}
		}
	}
	if settings != previous {
		if err := controller.setSettingsLocked(ctx, settings); err != nil {
			return nil, err
		}
		// The config-options route is how provider-owned pickers (e.g. Claude
		// Code's model menu) change the model; it must persist the pick the same
		// way the turn-settings route does.
		s.persistPickedSelection(id, previous, settings)
	}
	// A mode with no AO setting (Claude's Don't Ask) moves no column the settings trigger watches.
	if !storedSettingsChanged(previous, settings) {
		_ = controller.NoteConfigOptionsChanged(ctx, s.now())
	}
	return composerConfigOptions(record.Harness, options), nil
}

// composerConfigOptions leaves out `agy acp`'s mode list. AO's auto and bypass
// tiers both run as its accept-edits mode (sessionModeForAgent in agyacp), and
// AO sets the mode from its own tier at every turn, so the list can neither
// show those tiers nor keep agy's own auto. Without it the composer keeps AO's
// approval picker, as before the chat opened. Agy's own auto and plan modes go
// with the list on purpose, and with plan the Plan Mode toggle: AO re-sends
// the mode from its tier on every turn, so neither could take effect. The
// separate server's modes map one to one onto AO's tiers and stay.
func composerConfigOptions(harness domain.AgentHarness, options []ports.ChatConfigOption) []ports.ChatConfigOption {
	if harness != domain.HarnessAgy {
		return options
	}
	return slices.DeleteFunc(slices.Clone(options), func(option ports.ChatConfigOption) bool {
		return option.ID == "mode" && slices.ContainsFunc(option.Choices, func(choice ports.ChatConfigOptionChoice) bool {
			return choice.Value == "accept-edits"
		})
	})
}

func isOpenCodeHarness(harness domain.AgentHarness) bool {
	return harness == domain.HarnessOpenCode || harness == domain.HarnessOpenCodeV2
}

// Restore the provider-owned choice before publishing a controller. A rejected
// Plan restore must not silently leave a usable controller in Build mode.
func restoreOpenCodeMode(ctx context.Context, conv ports.ChatConversation, mode string) error {
	configurer, ok := conv.(ports.ChatConfigOptionController)
	if !ok {
		return errors.Errorf("restore OpenCode mode %q: %w", mode, ErrConfigOptionsUnsupported)
	}
	options, err := configurer.SetConfigOption(ctx, "mode", ports.ChatConfigOptionValue{Select: mode})
	if err != nil {
		return errors.Errorf("restore OpenCode mode %q: %w", mode, err)
	}
	for _, option := range options {
		if option.ID == "mode" && option.Current.Select == mode {
			return nil
		}
	}
	return errors.Errorf("restore OpenCode mode %q: provider did not confirm selected mode", mode)
}

// explicitModeApproval applies a mode the user picked through the config-option
// route, overriding the passive catalog reconciliation that keeps agy's shared
// accept-edits mode from downgrading auto and bypass.
func explicitModeApproval(options []ports.ChatConfigOption, selected string) (domain.PermissionMode, bool) {
	for _, option := range options {
		if option.ID != "mode" || option.Current.Select != selected {
			continue
		}
		for _, choice := range option.Choices {
			if choice.Value == selected && choice.PermissionMode != "" {
				return choice.PermissionMode, true
			}
		}
	}
	return "", false
}

// fixedModePick returns the provider mode to send for a mode pick on a session
// whose approval mode is fixed. The provider runs ask-first there so AO can check
// each edit and command, so turning Plan off, which picks the saved mode or the
// default one, returns the provider to its default mode and never to bypass.
// Any other approval mode is refused; a mode with none, such as Plan, is kept.
func fixedModePick(
	ctx context.Context,
	configurer ports.ChatConfigOptionController,
	harness domain.AgentHarness,
	selected string,
	current domain.PermissionMode,
) (string, error) {
	options, err := configurer.ListConfigOptions(ctx)
	if err != nil {
		return "", err
	}
	for _, option := range permissionConfigOptions(harness, options) {
		if option.ID != "mode" {
			continue
		}
		var picked domain.PermissionMode
		askFirst := ""
		for _, choice := range option.Choices {
			if choice.Value == selected {
				picked = choice.PermissionMode
			}
			if askFirst == "" && choice.PermissionMode == domain.PermissionModeDefault {
				askFirst = choice.Value
			}
		}
		if picked == "" {
			return selected, nil
		}
		if askFirst == "" || (picked != current && picked != domain.PermissionModeDefault) {
			return "", ErrOrchestratorPermissionsFixed
		}
		return askFirst, nil
	}
	return selected, nil
}

// A fixed approval mode is never taken from the agent's report.
func settingsFromConfigOptions(
	harness domain.AgentHarness,
	settings domain.ConversationSettings,
	options []ports.ChatConfigOption,
	changedConfigID string,
	approvalFixed bool,
) (domain.ConversationSettings, bool) {
	next := settings
	hasEffort := false
	for _, option := range options {
		for _, choice := range option.Choices {
			if !approvalFixed && choice.Value == option.Current.Select && choice.PermissionMode != "" {
				// agy acp runs AO's auto and bypass tiers in accept-edits, and until
				// the next turn applies one it still reports the mode before it, so a
				// passive echo must not downgrade them. An explicit mode selection is
				// applied by explicitModeApproval.
				if harness == domain.HarnessAgy && choice.PermissionMode != domain.PermissionModeAuto &&
					(settings.ApprovalMode == domain.PermissionModeAuto || settings.ApprovalMode == domain.PermissionModeBypassPermissions) {
					continue
				}
				next.ApprovalMode = choice.PermissionMode
			}
		}
		switch {
		// A complete catalog also echoes provider defaults, not just user intent.
		case option.ID == "fast" && changedConfigID == "fast":
			mode := domain.AgentFastMode(option.Current.Select)
			if option.Type == ports.ChatConfigOptionBoolean {
				if option.Current.Boolean == nil {
					continue
				}
				mode = domain.AgentFastOff
				if *option.Current.Boolean {
					mode = domain.AgentFastOn
				}
			}
			if mode == domain.AgentFastOn || mode == domain.AgentFastOff {
				next.AgentFastMode = mode
				next.FastMode = mode == domain.AgentFastOn
			}
		case option.ID == "model" || option.Category == "model":
			if option.Current.Select != "" {
				next.Model = option.Current.Select
			}
		case option.ID == "effort" || option.Category == "thought_level":
			hasEffort = true
			next.ReasoningEffort = option.Current.Select
		}
	}
	if !hasEffort {
		next.ReasoningEffort = ""
	}
	return next, next != settings
}

// Compact asks the provider to summarize earlier history and reclaim context.
//
// Why this exists at all: every turn re-sends the whole conversation, so context
// fills on its own and a long conversation eventually cannot accept another turn.
// Compaction is the difference between a session that works for an hour and one
// that works for a day.
//
// The result reports what is about to be reclaimed, not what was. The provider
// accepts the request immediately and does the work as its own turn over the next
// ten seconds or so; the settled figures arrive on the timeline as a compaction
// entry.
func (s *Service) Compact(ctx context.Context, id domain.SessionID) (ports.ChatCompactionResult, error) {
	controller, release, err := s.workingController(ctx, id)
	if err != nil {
		return ports.ChatCompactionResult{}, err
	}
	defer release()
	return controller.Compact(ctx)
}

// ReloadMCPServers restarts the provider's tool servers for this session.
//
// The failure it addresses is not the agent's. An MCP server that fails to start
// stays failed for the life of the provider process, so a session loses a tool for
// good and the only other way back is to throw the conversation away. Same for a
// server whose config changed on disk, or one whose auth expired: the agent has no
// way to notice and nothing it can do about it.
//
// It returns the servers' state so a caller sees the outcome without polling,
// though the provider's own startup notifications remain the authoritative report
// and land on the conversation regardless of who asked.
func (s *Service) ReloadMCPServers(
	ctx context.Context,
	id domain.SessionID,
) ([]domain.ConversationMCPServer, error) {
	controller, release, err := s.workingController(ctx, id)
	if err != nil {
		return nil, err
	}
	defer release()
	return controller.ReloadMCPServers(ctx)
}

// RetryTurn re-dispatches a failed turn's durable prompt as a new turn.
// The content is loaded from AO's own rows, never from the caller, so the daemon
// owns what gets sent again. The current next-turn settings apply.
func (s *Service) RetryTurn(
	ctx context.Context,
	id domain.SessionID,
	turnID string,
) (domain.ConversationTurn, error) {
	return s.retryTurn(ctx, id, turnID, false)
}

func (s *Service) retryTurn(ctx context.Context, id domain.SessionID, turnID string, autoResume bool) (domain.ConversationTurn, error) {
	controller, release, err := s.workingController(ctx, id)
	if err != nil {
		return domain.ConversationTurn{}, err
	}
	defer release()
	var result domain.ConversationTurn
	if autoResume {
		result, err = controller.retryUsageLimitTurn(ctx, turnID)
	} else {
		result, err = controller.RetryTurn(ctx, turnID)
	}
	if err != nil {
		return domain.ConversationTurn{}, err
	}
	return result, nil
}

// SetTurnSettings records the provider choices for this session's next turn.
//
// Applied per turn, so nothing restarts: the running turn keeps whatever it was
// dispatched with, and the choice takes effect on the next one.
func (s *Service) SetTurnSettings(
	ctx context.Context,
	id domain.SessionID,
	settings domain.ConversationSettings,
) (domain.ConversationSettings, error) {
	if _, err := s.requireChatSession(ctx, id); err != nil {
		return domain.ConversationSettings{}, err
	}
	controller, release, err := s.admitControllerWork(ctx, id, wakeForSettings, controllerProviderWork)
	if err != nil {
		return domain.ConversationSettings{}, err
	}
	if controller.agentSettingsMutator() != nil {
		// setTurnSettings takes the settings gate again, after the work is released.
		controller.settingsGate.unlock()
		release()
		return s.setTurnSettings(ctx, controller, domain.SessionConversationOwner(id), settings)
	}
	defer release()
	defer controller.settingsGate.unlock()
	return s.setTurnSettingsLocked(ctx, controller, domain.SessionConversationOwner(id), settings, false)
}

// ErrReviewerPermissionsFixed rejects changes to unattended reviewer approval policy.
var ErrReviewerPermissionsFixed = errors.New("reviewer approval permissions are fixed")

// ErrOrchestratorPermissionsFixed rejects changes to a V2 orchestrator's approval mode.
var ErrOrchestratorPermissionsFixed = errors.New("orchestrator approval permissions are fixed")

// fixedOrchestratorPermissions is the mode a V2 orchestrator chat always runs
// in: permissions bypassed, so it starts and steers workers without asking.
// An agent that cannot run bypassed keeps the user's choice. A failed probe of
// the agent's modes fails the start rather than running in a saved mode.
func (s *Service) fixedOrchestratorPermissions(ctx context.Context, cfg StartConfig) (ports.PermissionMode, bool, error) {
	if cfg.Kind != domain.KindOrchestrator || conversationOwner(cfg).Kind != domain.ConversationOwnerSession {
		return "", false, nil
	}
	return s.fixedPermissionsFor(ctx, domain.KindOrchestrator, cfg.Harness)
}

// subagentModeOutsideV2 is the mode a subagent starts in: no looser than the
// mode V2 replaced for the orchestrator it works for. That orchestrator's bypass
// is safe only behind its shell allow-list, which the subagent does not have.
func (s *Service) subagentModeOutsideV2(ctx context.Context, cfg StartConfig) (ports.PermissionMode, error) {
	id, seen := cfg.SessionID, map[domain.SessionID]bool{}
	for !seen[id] {
		seen[id] = true
		record, ok, err := s.sessions.GetSession(ctx, id)
		if err != nil {
			return "", errors.Errorf("read session %s for its permission mode: %w", id, err)
		}
		if !ok {
			return cfg.Permissions, nil
		}
		if record.Kind == domain.KindSubagent && record.ParentSessionID != "" {
			id = record.ParentSessionID
			continue
		}
		conversation, err := s.store.ConversationForSession(ctx, id)
		if errors.Is(err, domain.ErrNoConversation) {
			return cfg.Permissions, nil
		}
		if err != nil {
			return "", errors.Errorf("read conversation of %s for its permission mode: %w", id, err)
		}
		if conversation.ReplacedApprovalMode == nil {
			return cfg.Permissions, nil
		}
		ceiling := domain.PortablePermissionMode(record.Harness, cmp.Or(*conversation.ReplacedApprovalMode, record.Metadata.Permissions, ports.PermissionModeAuto))
		return s.loosestWithin(ctx, cfg.Harness, cfg.Permissions, ceiling)
	}
	return cfg.Permissions, nil
}

// loosestWithin is mode when it is no looser than ceiling, else the loosest the agent supports that is.
func (s *Service) loosestWithin(ctx context.Context, harness domain.AgentHarness, mode, ceiling ports.PermissionMode) (ports.PermissionMode, error) {
	rank := func(mode ports.PermissionMode) int {
		return slices.Index(ports.PermissionModesStrictestFirst, domain.PortablePermissionMode(harness, mode))
	}
	limit := slices.Index(ports.PermissionModesStrictestFirst, ceiling)
	if rank(cmp.Or(mode, ports.PermissionModeAuto)) <= limit {
		return mode, nil
	}
	supported, err := s.PermissionModes(ctx, harness)
	if err != nil {
		return "", errors.Errorf("permission modes for %s: %w", harness, err)
	}
	best := ceiling
	found := false
	for _, candidate := range supported {
		if rank(candidate) <= limit && (!found || rank(candidate) > rank(best)) {
			best, found = candidate, true
		}
	}
	return best, nil
}

// releasedSettings is the source's settings, with the mode V2 replaced put back
// when V2 no longer sets it: a chat still running from V2 holds the old one.
func (s *Service) releasedSettings(ctx context.Context, source *Controller) domain.ConversationSettings {
	settings := source.Settings()
	conversation, err := s.store.ConversationForSession(ctx, source.sessionID)
	if err != nil || conversation.ReplacedApprovalMode == nil || s.sessions == nil {
		return settings
	}
	record, ok, err := s.sessions.GetSession(ctx, source.sessionID)
	if err != nil || !ok {
		return settings
	}
	if held, err := s.heldByV2(ctx, record, source.harness); err != nil || held {
		return settings
	}
	settings.ApprovalMode = cmp.Or(*conversation.ReplacedApprovalMode, ports.PermissionModeAuto)
	return settings
}

// heldByV2 reports whether V2 still sets this session's mode.
func (s *Service) heldByV2(ctx context.Context, record domain.SessionRecord, harness domain.AgentHarness) (bool, error) {
	_, fixed, err := s.fixedPermissionsFor(ctx, record.Kind, harness)
	return fixed, err
}

// restoreReplacedMode puts back the user's mode that V2 replaced, and reports
// whether there was one.
func restoreReplacedMode(conversation *domain.ConversationRecord) bool {
	if conversation.ReplacedApprovalMode == nil {
		return false
	}
	conversation.Settings.ApprovalMode = *conversation.ReplacedApprovalMode
	conversation.ReplacedApprovalMode = nil
	return true
}

// saveStartSettings saves what a new provider conversation starts with. When
// launched is not the mode chosen for it, the chosen one is kept to restore.
func (s *Service) saveStartSettings(ctx context.Context, conversation *domain.ConversationRecord, chosen, launched ports.PermissionMode) error {
	if chosen != launched && conversation.ReplacedApprovalMode != nil {
		chosen = *conversation.ReplacedApprovalMode
	}
	conversation.Settings.ApprovalMode = chosen
	if err := s.store.SetConversationSettings(ctx, conversation.ID, conversation.Settings, s.now()); err != nil {
		return err
	}
	if chosen == launched {
		return nil
	}
	conversation.Settings.ApprovalMode = launched
	return s.store.FixConversationApprovalMode(ctx, conversation.ID, launched, s.now())
}

// orchestratorWritesOnlyArtifacts reports an Orchestrator V2 orchestrator's own
// chat, which may not edit files outside its artifacts folder. Its subagents
// keep the access a V1 orchestrator's subagents have.
func (s *Service) orchestratorWritesOnlyArtifacts(ctx context.Context, cfg StartConfig) (bool, error) {
	if conversationOwner(cfg).Kind != domain.ConversationOwnerSession || s.orchestratorsBypass == nil || cfg.Kind != domain.KindOrchestrator {
		return false, nil
	}
	v2, err := s.orchestratorsBypass(ctx)
	if err != nil {
		return false, errors.Errorf("read orchestrator mode for edit access: %w", err)
	}
	return v2, nil
}

// sessionPermissionsFixed reports whether the controller's session is a V2
// orchestrator whose approval mode cannot be changed. A session that cannot be
// read is an error, not a session whose mode may change.
func (s *Service) sessionPermissionsFixed(ctx context.Context, controller *Controller) (bool, error) {
	if s.orchestratorsBypass == nil || s.sessions == nil {
		return false, nil
	}
	record, ok, err := s.sessions.GetSession(ctx, controller.sessionID)
	if err != nil {
		return false, errors.Errorf("read session %s for its permission mode: %w", controller.sessionID, err)
	}
	if !ok {
		return false, nil
	}
	_, fixed, err := s.fixedPermissionsFor(ctx, record.Kind, controller.harness)
	// An unknown answer keeps the mode: the picker is hidden for this chat.
	return fixed || err != nil, nil
}

func (s *Service) fixedPermissionsFor(ctx context.Context, kind domain.SessionKind, harness domain.AgentHarness) (ports.PermissionMode, bool, error) {
	if kind != domain.KindOrchestrator || s.orchestratorsBypass == nil {
		return "", false, nil
	}
	v2, err := s.orchestratorsBypass(ctx)
	if err != nil {
		return "", false, errors.Errorf("read orchestrator mode: %w", err)
	}
	if !v2 {
		return "", false, nil
	}
	modes, err := s.PermissionModes(ctx, harness)
	if err != nil {
		return "", false, errors.Errorf("permission modes for V2 orchestrator: %w", err)
	}
	if !slices.Contains(modes, ports.PermissionModeBypassPermissions) {
		return "", false, nil
	}
	return ports.PermissionModeBypassPermissions, true, nil
}

// SetTurnSettingsForOwner records choices without changing another owner's settings.
func (s *Service) SetTurnSettingsForOwner(ctx context.Context, owner domain.ConversationOwner, settings domain.ConversationSettings) (domain.ConversationSettings, error) {
	controller, err := s.ControllerForOwner(owner)
	if err != nil {
		return domain.ConversationSettings{}, err
	}
	return s.setTurnSettings(ctx, controller, owner, settings)
}

func (s *Service) setTurnSettings(ctx context.Context, controller *Controller, owner domain.ConversationOwner, settings domain.ConversationSettings) (domain.ConversationSettings, error) {
	if err := controller.settingsGate.lock(ctx); err != nil {
		return domain.ConversationSettings{}, err
	}
	defer controller.settingsGate.unlock()
	return s.setTurnSettingsLocked(ctx, controller, owner, settings, false)
}

// setTurnSettingsLocked runs with the controller's settings gate held. sendHeld
// says the caller also holds sendMu.
func (s *Service) setTurnSettingsLocked(ctx context.Context, controller *Controller, owner domain.ConversationOwner, settings domain.ConversationSettings, sendHeld bool) (domain.ConversationSettings, error) {
	// The turn-settings endpoint does not own provider session mode choices.
	previous := controller.Settings()
	if settings.ApprovalMode == "" {
		settings.ApprovalMode = previous.ApprovalMode
	}
	if owner.Kind == domain.ConversationOwnerReview && settings.ApprovalMode != previous.ApprovalMode {
		return domain.ConversationSettings{}, ErrReviewerPermissionsFixed
	}
	if owner.Kind == domain.ConversationOwnerReview {
		return s.pinReviewerTurnSettings(ctx, owner.ID, previous, settings)
	}
	if owner.Kind == domain.ConversationOwnerSession && settings.ApprovalMode != previous.ApprovalMode {
		fixed, err := s.sessionPermissionsFixed(ctx, controller)
		if err != nil {
			return domain.ConversationSettings{}, err
		}
		if fixed {
			return domain.ConversationSettings{}, ErrOrchestratorPermissionsFixed
		}
	}
	settings.OpenCodeMode = previous.OpenCodeMode
	// A choice the agent cannot take is refused. Only a change is checked, so a
	// value saved before this check existed does not block every later change.
	if settings.AutoCompactWindow != previous.AutoCompactWindow {
		if problem := domain.AutoCompactWindowProblem(controller.harness, settings.AutoCompactWindow); problem != "" {
			return domain.ConversationSettings{}, apierr.Invalid("AUTO_COMPACT_WINDOW_UNSUPPORTED", problem, nil)
		}
	}
	if settings.FastMode && !previous.FastMode && !domain.CanUseFastMode(controller.harness) {
		return domain.ConversationSettings{}, apierr.Invalid("FAST_MODE_UNSUPPORTED", fmt.Sprintf("%s has no Fast mode", controller.harness), nil)
	}
	if validator, ok := controller.conv.(ports.ChatTurnSettingsValidator); ok {
		changed := ports.ChatTurnSettings{Fast: settings.FastMode, Plan: settings.PlanMode}
		if settings.Model != previous.Model {
			changed.Model = settings.Model
		}
		if settings.ReasoningEffort != previous.ReasoningEffort {
			changed.Effort = settings.ReasoningEffort
		}
		if settings.ApprovalMode != previous.ApprovalMode {
			changed.Approval = settings.ApprovalMode
		}
		if err := validator.ValidateTurnSettings(changed); err != nil {
			return domain.ConversationSettings{}, err
		}
	}
	set := controller.SetSettings
	if sendHeld {
		set = controller.setSettingsSendHeld
	}
	if err := set(ctx, settings); err != nil {
		return domain.ConversationSettings{}, err
	}
	// Fast and Plan are not stored, so the settings trigger cannot announce them.
	if settings.FastMode != previous.FastMode || settings.PlanMode != previous.PlanMode {
		_ = controller.NoteConfigOptionsChanged(ctx, s.now())
	}
	if owner.Kind == domain.ConversationOwnerSession && controller.agentSettingsMutator() == nil {
		s.persistPickedSelection(domain.SessionID(owner.ID), previous, settings)
	}
	return controller.projectedLegacySettings(ctx, controller.Settings())
}

func storedSettingsChanged(previous, next domain.ConversationSettings) bool {
	previous.FastMode, previous.PlanMode = next.FastMode, next.PlanMode
	return previous != next
}

// persistPickedSelection keeps session metadata in sync with Chat settings,
// including cleared overrides before a later TUI rebuild.
func (s *Service) persistPickedSelection(id domain.SessionID, previous, next domain.ConversationSettings) {
	model := strings.TrimSpace(next.Model)
	if model != strings.TrimSpace(previous.Model) && s.onModelChanged != nil {
		s.onModelChanged(id, model)
	}
	effort := strings.TrimSpace(next.ReasoningEffort)
	if effort != strings.TrimSpace(previous.ReasoningEffort) && s.onEffortChanged != nil {
		s.onEffortChanged(id, effort)
	}
}

// RelayChatTurn delivers a message AO is carrying for someone else.
//
// Origin is automation, not human: `ao send` and an orchestrator writing to a
// worker are AO acting on the user's instructions, and the timeline attributes
// them so rather than passing them off as something the user typed here. The
// distinction is durable and structural — a reader must not have to infer it
// from a text prefix.
//
// Delivery follows the same rules as any other send: a message arriving mid-turn
// queues instead of racing the running turn.
func (s *Service) RelayChatTurn(ctx context.Context, id domain.SessionID, text string) (string, error) {
	return relayedTurnID(s.relayChatTurn(ctx, id, text, "", ports.MessageDeliveryOptions{}))
}

// RelayChatTurnWithID is RelayChatTurn with a durable caller-supplied
// idempotency key. Interface-transition outbox retries use it so a crash after
// provider acceptance but before the outbox acknowledgement cannot create a
// duplicate Chat turn.
func (s *Service) RelayChatTurnWithID(
	ctx context.Context,
	id domain.SessionID,
	text, clientMessageID string,
) (string, error) {
	return relayedTurnID(s.relayChatTurn(ctx, id, text, clientMessageID, ports.MessageDeliveryOptions{}))
}

// RelayUserAuthoredChatTurn delivers user-written content through AO's relay
// path without changing its automation delivery attribution.
func (s *Service) RelayUserAuthoredChatTurn(ctx context.Context, id domain.SessionID, text string) (string, error) {
	return relayedTurnID(s.relayChatTurn(ctx, id, text, "", ports.MessageDeliveryOptions{AuthoredByUser: true}))
}

func (s *Service) relayChatTurn(
	ctx context.Context,
	id domain.SessionID,
	text, clientMessageID string,
	options ports.MessageDeliveryOptions,
) (domain.ConversationTurn, error) {
	msg := s.resolveSteerSender(ctx, ports.ChatUserMessage{
		Text: text, ClientMessageID: clientMessageID,
		SenderSessionID: options.SenderSessionID, InteractionAt: options.InteractionAt,
		SenderDisplayName: options.SenderName,
		Origin:            domain.MessageOriginAutomation, AuthoredByUser: options.AuthoredByUser,
		Parked: ports.ParkedFromContext(ctx),
	})
	// A relay never wakes a sleeping session inline: it queues and wakes in the
	// background, as a user's send does. Waking here would hold the caller
	// through the provider start, and a caller holding the session's input
	// lease (a lifecycle nudge) deadlocks with the resume, which waits for that
	// lease to drain.
	wakeAfterRelay := false
	defer func() {
		if wakeAfterRelay {
			s.startBackgroundWake(id)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return domain.ConversationTurn{}, err
		}
		record, err := s.requireChatSession(ctx, id)
		if err != nil {
			return domain.ConversationTurn{}, err
		}
		if record.IsTerminated && record.Kind == domain.KindOrchestrator {
			return s.QueueReplacementIntake(ctx, id, msg)
		}
		refreshed, writerErr := s.checkOtherWriter(ctx, record)
		if writerErr != nil {
			if turn, found, err := s.replaySendReceipt(ctx, id, msg); found || err != nil {
				return retriedTurn(turn), err
			}
			return domain.ConversationTurn{}, writerErr
		}
		if refreshed {
			wakeAfterRelay = true
			continue
		}
		if record.HibernatedAt != nil || s.controllerStarting(id) {
			turn, err := s.queueWithoutController(ctx, record, msg, false, false)
			if err == nil {
				if turn.ID == "" {
					return s.retriedSendTurn(ctx, id, msg), nil
				}
				if record.HibernatedAt != nil && !msg.Parked {
					s.startBackgroundWake(id)
				}
				return turn, nil
			}
			if !errors.Is(err, ErrNotProvisioning) {
				return domain.ConversationTurn{}, err
			}
			// The store refused a stale queue append: the session woke after the
			// read, so its controller takes the message.
		}
		controller, release, err := s.admitControllerWork(ctx, id, queueIfAsleep, controllerIntake)
		if errors.Is(err, errAsleep) {
			// Hibernation finished after the read: queue it after all.
			continue
		}
		if err != nil {
			return domain.ConversationTurn{}, err
		}
		turn, err := controller.Send(ctx, msg)
		release()
		if err != nil {
			return domain.ConversationTurn{}, err
		}
		if turn.ID == "" {
			return s.retriedSendTurn(ctx, id, msg), nil
		}
		return turn, nil
	}
}

func (s *Service) retriedSendTurn(ctx context.Context, id domain.SessionID, msg ports.ChatUserMessage) domain.ConversationTurn {
	turn, _, _ := s.replaySendReceipt(ctx, id, msg)
	return retriedTurn(turn)
}

// retriedTurn names the turn already recorded for a duplicate send. It carries
// only the turn id: a retry reports acceptance, not a delivery state.
func retriedTurn(turn domain.ConversationTurn) domain.ConversationTurn {
	return domain.ConversationTurn{ID: turn.ID}
}

// RelaySessionChatTurn preserves cooperative sender identity and automation origin.
func (s *Service) RelaySessionChatTurn(ctx context.Context, id domain.SessionID, text, clientMessageID string, options ports.MessageDeliveryOptions) (string, error) {
	return relayedTurnID(s.relayChatTurn(ctx, id, text, clientMessageID, options))
}

// RelaySessionChatTurnState is RelaySessionChatTurn that also reports the state
// the turn was left in: queued behind a running turn or a sleeping session, or
// running once started, which an asynchronous provider can still refuse. A
// duplicate of an already recorded
// message returns the recorded turn id and no state.
//
// A turn reported queued is read again, because a drain may have claimed it
// since. Only a turn still queued is reported queued. Any other state is left
// empty: a drain marks a turn running before the provider has taken it.
func (s *Service) RelaySessionChatTurnState(ctx context.Context, id domain.SessionID, text, clientMessageID string, options ports.MessageDeliveryOptions) (string, domain.TurnState, error) {
	turn, err := s.relayChatTurn(ctx, id, text, clientMessageID, options)
	if err != nil || turn.ID == "" || turn.State != domain.TurnStateQueued {
		return turn.ID, turn.State, err
	}
	// The message is already accepted, so a failed read only loses the state.
	if current, readErr := s.store.TurnByID(ctx, turn.ID); readErr == nil && current.State == domain.TurnStateQueued {
		return turn.ID, domain.TurnStateQueued, nil
	}
	return turn.ID, "", nil
}

func relayedTurnID(turn domain.ConversationTurn, err error) (string, error) {
	return turn.ID, err
}

// StopChat releases a session's controller.
func (s *Service) StopChat(ctx context.Context, id domain.SessionID) error {
	return s.Stop(ctx, id)
}

// permissionConfigOptions annotates only provider controls whose semantics are
// known. In particular, plan and dontAsk are not AO approval policies.
func permissionConfigOptions(harness domain.AgentHarness, options []ports.ChatConfigOption) []ports.ChatConfigOption {
	if harness == domain.HarnessCopilot {
		options = copilotComposerOptions(options)
	}
	out := append([]ports.ChatConfigOption(nil), options...)
	for i := range out {
		out[i].Choices = append([]ports.ChatConfigOptionChoice(nil), out[i].Choices...)
		if harness == domain.HarnessCommandCode && out[i].ID == "mode" {
			choices := out[i].Choices[:0]
			for _, choice := range out[i].Choices {
				mode, ok := commandCodeApprovalMode(choice.Value)
				if !ok {
					continue
				}
				choice.PermissionMode = mode
				choices = append(choices, choice)
			}
			out[i].Choices = choices
			continue
		}
		for j := range out[i].Choices {
			choice := &out[i].Choices[j]
			choice.PermissionMode = ""
			if out[i].ID != "mode" {
				continue
			}
			switch harness {
			case domain.HarnessClaudeCode:
				switch choice.Value {
				case "manual", "default":
					choice.PermissionMode = domain.PermissionModeDefault
				case "acceptEdits":
					choice.PermissionMode = domain.PermissionModeAcceptEdits
				case "auto":
					choice.PermissionMode = domain.PermissionModeAuto
				case "bypassPermissions":
					choice.PermissionMode = domain.PermissionModeBypassPermissions
				}
			case domain.HarnessOpenCode, domain.HarnessOpenCodeV2:
				// AO's own permission tiers, injected as OpenCode agents. OpenCode
				// reports an agent's key as its display name, so they are relabelled
				// here into the vocabulary the rest of AO uses. Its native build and
				// plan agents are execution modes and stay unannotated.
				if mode, label, ok := openCodeApprovalTier(choice.Value); ok {
					choice.PermissionMode = mode
					choice.Name = label
				}
			case domain.HarnessAgy:
				// Antigravity's modes are approval tiers, relabelled into AO's
				// vocabulary so the composer reads as the usual approval control.
				if mode, label, ok := agyApprovalTier(choice.Value); ok {
					choice.PermissionMode = mode
					choice.Name = label
				}
			}
		}
		if harness == domain.HarnessAgy && out[i].ID == "mode" {
			out[i].Choices = withAgyAutoApprove(out[i].Choices)
		}
	}
	return out
}

// agyAOApprovalChoice stands for AO's auto tiers on agy acp, which has no mode
// that never asks: AO runs them in accept-edits and approves the rest itself.
// Picking it sets AO's approval and is never sent to Antigravity.
const agyAOApprovalChoice = "ao-auto-approve"

func withAgyAutoApprove(choices []ports.ChatConfigOptionChoice) []ports.ChatConfigOptionChoice {
	acceptEdits := false
	for _, choice := range choices {
		if choice.PermissionMode == domain.PermissionModeAuto {
			return choices
		}
		acceptEdits = acceptEdits || choice.Value == "accept-edits"
	}
	if !acceptEdits {
		return choices
	}
	return append(choices, ports.ChatConfigOptionChoice{
		Value: agyAOApprovalChoice, Name: "Auto-approve", PermissionMode: domain.PermissionModeAuto,
	})
}

// copilotComposerOptions removes the Copilot controls that would bypass AO's
// approval state. AO drives "allow_all" from the session's approval mode, and
// Autopilot turns allow-all on inside Copilot without AO knowing, so neither
// is offered as a provider control. Agent and Plan remain execution modes.
func copilotComposerOptions(options []ports.ChatConfigOption) []ports.ChatConfigOption {
	out := make([]ports.ChatConfigOption, 0, len(options))
	for _, option := range options {
		if option.ID == copilotAllowAllOption {
			continue
		}
		if option.ID == "mode" {
			choices := make([]ports.ChatConfigOptionChoice, 0, len(option.Choices))
			for _, choice := range option.Choices {
				if !isCopilotAutopilot(choice.Value) {
					choices = append(choices, choice)
				}
			}
			option.Choices = choices
		}
		out = append(out, option)
	}
	return out
}

func copilotDefaultModeChoice(choices []ports.ChatConfigOptionChoice) string {
	for _, choice := range choices {
		if isCopilotAutopilot(choice.Value) {
			continue
		}
		if strings.EqualFold(choice.Name, "agent") || strings.HasSuffix(choice.Value, "#agent") || choice.Value == "agent" {
			return choice.Value
		}
	}
	for _, choice := range choices {
		if strings.EqualFold(choice.Name, "plan") || strings.HasSuffix(choice.Value, "#plan") || choice.Value == "plan" {
			return choice.Value
		}
	}
	return ""
}

// sanitizeCopilotLoadedMode resets Copilot's mode to Agent if a resumed native
// session was left in Autopilot. Autopilot enables allow-all inside Copilot
// without AO's knowledge, which would let turns bypass default approvals.
func sanitizeCopilotLoadedMode(ctx context.Context, conv ports.ChatConversation) error {
	configurer, ok := conv.(ports.ChatConfigOptionController)
	if !ok {
		return errors.Errorf("read Copilot session mode: config options unavailable for resumed conversation")
	}
	options, err := configurer.ListConfigOptions(ctx)
	if err != nil {
		return errors.Errorf("read Copilot session mode: %w", err)
	}
	modeFound := false
	for _, option := range options {
		if option.ID == "mode" {
			modeFound = true
		}
		if option.ID == "mode" && isCopilotAutopilot(option.Current.Select) {
			target := copilotDefaultModeChoice(option.Choices)
			if target == "" {
				return errors.Errorf("%w: Copilot session is in Autopilot mode and has no safe mode fallback", ports.ErrChatConfigOptionInvalid)
			}
			updated, err := configurer.SetConfigOption(ctx, "mode", ports.ChatConfigOptionValue{Select: target})
			if err != nil {
				return errors.Errorf("reset Copilot Autopilot mode to %q: %w", target, err)
			}
			updatedModeFound := false
			for _, opt := range updated {
				if opt.ID != "mode" {
					continue
				}
				updatedModeFound = true
				if opt.Current.Select != target {
					return errors.Errorf("reset Copilot Autopilot mode: provider reports %q, want %q", opt.Current.Select, target)
				}
			}
			if !updatedModeFound {
				return errors.Errorf("reset Copilot Autopilot mode: provider did not report the resulting mode")
			}
			return nil
		}
	}
	if !modeFound {
		return errors.Errorf("read Copilot session mode: mode option unavailable for resumed conversation")
	}
	return nil
}

// copilotConfigOptionAllowed refuses the Copilot settings AO owns or hides.
func copilotConfigOptionAllowed(configID string, value ports.ChatConfigOptionValue) error {
	if configID == copilotAllowAllOption {
		return errors.Errorf("%w: Copilot's allow_all follows the session's approval mode", ports.ErrChatConfigOptionInvalid)
	}
	if configID == "mode" && isCopilotAutopilot(value.Select) {
		return errors.Errorf("%w: Copilot Autopilot bypasses Orchestrator approvals; choose bypass permissions instead", ports.ErrChatConfigOptionInvalid)
	}
	return nil
}

const copilotAllowAllOption = "allow_all"

// isCopilotAutopilot matches Copilot's Autopilot mode id, which it reports as
// the ACP session-modes URI ending in #autopilot.
func isCopilotAutopilot(value string) bool {
	value = strings.TrimSpace(value)
	return value == "autopilot" || strings.HasSuffix(value, "#autopilot")
}

func commandCodeApprovalMode(value string) (domain.PermissionMode, bool) {
	switch value {
	case "default":
		return domain.PermissionModeDefault, true
	case "auto-accept":
		return domain.PermissionModeAuto, true
	case "bypass":
		return domain.PermissionModeBypassPermissions, true
	default:
		return "", false
	}
}

// agyApprovalTier maps Antigravity's ACP modes onto AO's approval tiers. AO's
// auto and bypass both select yolo, Antigravity's only run-without-asking mode,
// which the menu presents as AO's auto.
func agyApprovalTier(value string) (domain.PermissionMode, string, bool) {
	switch value {
	case "default":
		return domain.PermissionModeDefault, "Use agent permissions", true
	case "accept-edits", "auto_edit":
		return domain.PermissionModeAcceptEdits, "Accept edits", true
	case "yolo", "auto":
		return domain.PermissionModeAuto, "Auto-approve", true
	default:
		return "", "", false
	}
}

func openCodeApprovalTier(value string) (domain.PermissionMode, string, bool) {
	switch value {
	case "ao-default":
		return domain.PermissionModeDefault, "Use agent permissions", true
	case "ao-accept-edits":
		return domain.PermissionModeAcceptEdits, "Accept edits", true
	case "ao-auto":
		return domain.PermissionModeAuto, "Auto-approve", true
	case "ao-bypass":
		return domain.PermissionModeBypassPermissions, "Bypass permissions", true
	default:
		return "", "", false
	}
}

func truncateUTF8Head(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	end := limit
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}
