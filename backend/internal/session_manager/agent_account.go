package sessionmanager

import (
	"context"
	"strings"
	"sync"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/agy"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/persistenthost"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func (m *Manager) beginAccountUses(ctx context.Context, ids ...string) (func(), error) {
	if guard, ok := m.agentAccounts.(ports.AgentAccountUseGuard); ok {
		return guard.AcquireAccountUses(ctx, ids...)
	}
	return func() {}, nil
}

func (m *Manager) beginAccountLaunchUses(ctx context.Context, ids ...string) (func(), error) {
	if guard, ok := m.agentAccounts.(interface {
		AcquireAccountLaunchUses(context.Context, ...string) (func(), error)
	}); ok {
		return guard.AcquireAccountLaunchUses(ctx, ids...)
	}
	return m.beginAccountUses(ctx, ids...)
}

// Share ownership transfer with the existing harness guard, including async
// Chat launches whose request returns before native startup has completed.
func (m *Manager) beginHarnessAndAccountUse(ctx context.Context, harness domain.AgentHarness, accountID string) (func(), error) {
	releaseHarness, err := m.beginHarnessUse(harness)
	if err != nil {
		return nil, err
	}
	releaseAccount, err := m.beginAccountLaunchUses(ctx, accountID)
	if err != nil {
		releaseHarness()
		return nil, err
	}
	return func() { releaseAccount(); releaseHarness() }, nil
}

func (m *Manager) boundAccountForUse(ctx context.Context, rec domain.SessionRecord) (string, error) {
	id := m.accountOverride(rec.ID)
	if id == "" {
		if selected, ok := ports.AgentAccountFromContext(ctx); ok {
			if p, supported := domain.AgentAccountProviderFor(rec.Harness); supported && selected.Provider == p {
				id = selected.AccountID
			}
		}
	}
	if id == "" && m.agentAccounts != nil {
		return m.agentAccounts.SessionAccountID(ctx, rec.ID, rec.Harness)
	}
	return id, nil
}
func (m *Manager) beginBoundHarnessUse(ctx context.Context, rec domain.SessionRecord) (func(), error) {
	id, err := m.boundAccountForUse(ctx, rec)
	if err != nil {
		return nil, err
	}
	return m.beginHarnessAndAccountUse(ctx, rec.Harness, id)
}

// PrepareProviderSwitchLaunch resolves the target independently of the source.
// An existing target binding is authoritative. A missing binding is resolved
// using the same role-aware policy as an ordinary spawn. The caller publishes
// a missing binding with the switch, while it still holds the launch lease.
func (m *Manager) PrepareProviderSwitchLaunch(ctx context.Context, source domain.SessionRecord, target domain.AgentHarness) (context.Context, map[string]string, *domain.ResolvedAgentAccount, func(), error) {
	project, err := m.loadProject(ctx, source.ProjectID)
	if err != nil {
		return ctx, nil, nil, nil, err
	}
	var selected domain.ResolvedAgentAccount
	var missing bool
	if m.agentAccounts != nil {
		selected, err = m.agentAccounts.SessionAccountBinding(ctx, source.ID, target)
		missing = errors.Is(err, ports.ErrAgentAccountUnknown)
		provider, supported := domain.AgentAccountProviderFor(target)
		if missing || !supported {
			selected, err = m.agentAccounts.ResolveAccount(ctx, ports.AgentAccountResolutionRequest{
				Harness: target, Role: domain.AgentAccountRole(source.Kind), ProjectConfig: project.Config,
			})
		}
		if err != nil {
			return ctx, nil, nil, nil, err
		}
		if selected.AccountID != "" && (!supported || selected.Provider != provider) {
			return ctx, nil, nil, nil, ports.ErrAgentAccountProviderMismatch
		}
		if ports.IsRemoteAccountRequest(ctx) && selected.Managed() {
			return ctx, nil, nil, nil, ports.ErrAgentAccountLocalOnly
		}
	}
	release, err := m.beginHarnessAndAccountUse(ctx, target, selected.AccountID)
	if err != nil {
		return ctx, nil, nil, nil, err
	}
	if missing && selected.Managed() {
		if err := m.agentAccounts.ValidateAccount(ctx, target, selected.AccountID); err != nil {
			release()
			return ctx, nil, nil, nil, err
		}
	}
	env, err := m.runtimeEnvWithBindingPolicy(source.ID, source.ProjectID, source.IssueID, project.Config.Env, selected.AccountID, target, true)
	if err != nil {
		release()
		return ctx, nil, nil, nil, err
	}
	var binding *domain.ResolvedAgentAccount
	if missing {
		binding = &selected
	}
	if agent, ok := m.agents.Agent(target); ok {
		m.augmentAgentRuntimeEnv(agent, env)
	}
	if selected.AccountID != "" {
		ctx = ports.WithAgentAccount(ctx, selected)
	}
	ctx = ports.WithAuthEnvironment(ctx, env)
	return ctx, env, binding, release, nil
}

// ReconcileAccountReviewers records which reviewers holding account id have no
// process left, worker by worker, so owner checks count only reviewers that
// still run. A failed reconcile keeps the account in use.
func (m *Manager) ReconcileAccountReviewers(ctx context.Context, id string) error {
	store, ok := m.store.(ports.AgentAccountUsageStore)
	if !ok {
		return ports.ErrAgentAccountStorageUnavailable
	}
	owners, err := store.ListAgentAccountUsageOwners(ctx, id)
	if err != nil {
		return ports.ErrAgentAccountStorageUnavailable
	}
	m.reviewersMu.Lock()
	reviewer := m.reviewers
	m.reviewersMu.Unlock()
	if reviewer == nil {
		return nil
	}
	seen := map[domain.SessionID]bool{}
	for _, owner := range owners {
		if owner.Kind != "reviewer" || !owner.Blocking || seen[owner.SessionID] {
			continue
		}
		seen[owner.SessionID] = true
		if err := reviewer.ReconcileReviewers(ctx, owner.SessionID); err != nil {
			return ports.ErrAgentAccountStorageUnavailable
		}
	}
	return nil
}

// AccountUsageOwners augments durable bindings with launches whose execution
// has not yet reported activity. A failed probe is never evidence of no owner.
func (m *Manager) AccountUsageOwners(ctx context.Context, id string) ([]domain.AgentAccountUsageOwner, error) {
	store, ok := m.store.(ports.AgentAccountUsageStore)
	if !ok {
		return nil, ports.ErrAgentAccountStorageUnavailable
	}
	if err := m.ReconcileAccountReviewers(ctx, id); err != nil {
		return nil, err
	}
	owners, err := store.ListAgentAccountUsageOwners(ctx, id)
	if err != nil {
		return nil, ports.ErrAgentAccountStorageUnavailable
	}
	for i := range owners {
		if owners[i].Kind == "session" && m.launchInFlight(owners[i].SessionID) {
			owners[i].Blocking = true
		}
	}
	return owners, nil
}

// AccountLoginUsageOwners applies positive runtime evidence to the existing
// owner snapshot while the account mutation lease excludes in-flight launches.
func (m *Manager) AccountLoginUsageOwners(ctx context.Context, id string) ([]domain.AgentAccountUsageOwner, error) {
	owners, err := m.AccountUsageOwners(ctx, id)
	if err != nil {
		return nil, err
	}
	for i := range owners {
		owner := &owners[i]
		if owner.Kind != "session" {
			continue
		}
		if m.launchInFlight(owner.SessionID) {
			owner.Blocking = true
			continue
		}
		rec, found, err := m.store.GetSession(ctx, owner.SessionID)
		if err != nil || !found || rec.ProvisionState.IsProvisioning() {
			owner.Blocking = true
			continue
		}
		mode := domain.NormalizeSessionMode(rec.Mode)
		if rec.Metadata.RuntimeHandleID != "" {
			ref := ports.FencedRuntimeRef{Handle: runtimeHandle(rec.Metadata), SessionID: rec.ID, Generation: rec.Metadata.RuntimeLaunchID, NativeIdentity: rec.Metadata.AgentSessionID}
			if ref.Generation != "" && m.runtime != nil {
				switch m.runtime.ProbeFencedRuntime(ctx, ref).Liveness {
				case ports.FencedDead:
					if mode == domain.SessionModeTUI {
						owner.Blocking = false
					}
				case ports.FencedAlive:
					owner.Blocking = true
					continue
				default:
					owner.Blocking = true
					continue
				}
			} else {
				owner.Blocking = true
				continue
			}
		}
		if mode != domain.SessionModeChat || m.chat == nil {
			continue
		}
		if m.chat.HasLiveChatController(rec.ID) {
			owner.Blocking = true
		} else if m.dataDir != "" {
			switch persistenthost.ProbeProviderOwnership(m.dataDir, string(rec.ID)) {
			case persistenthost.ProviderOwnershipUncertain:
				owner.Blocking = true
			case persistenthost.ProviderOwnershipUnrecorded:
				// A previous controller can leave a provider behind after host
				// records are removed. Only a binding with no controller facts
				// or an explicit exit for the recorded generation can clear it.
				// A pending import can start before its controller facts commit.
				bindingOnly := rec.Metadata.ControllerGeneration == "" && rec.Metadata.ProviderConversationID == ""
				if !rec.NeedsImportResume() && (bindingOnly || rec.ChatExplicitlyExited()) {
					owner.Blocking = false
				}
			case persistenthost.ProviderOwnershipPreviousBoot:
				if rec.Harness == domain.HarnessCodex || rec.Harness == domain.HarnessClaudeCode {
					owner.Blocking = false
				}
			}
		}
	}
	return owners, nil
}

// StartAccountTransition moves the session's agent to accountID through the
// same durable handoff as an interface switch, so a move either completes or
// leaves the session on its old account:
//
//  1. While the current agent keeps running, everything that can fail without
//     touching the conversation is checked: the account's login, launch auth
//     in its environment, and that its folder can see the conversation.
//  2. The current turn drains (or, with the interrupt policy, is cancelled) and
//     the agent stops; a provider allows one live writer per conversation.
//  3. The same conversation resumes under the new account.
//  4. Only then does the session's binding change. A failure before that stops
//     whatever started and restarts the agent on the old account.
//
// The caller gets the transition at once; the handoff runs in the background.
func (m *Manager) StartAccountTransition(
	ctx context.Context,
	id domain.SessionID,
	accountID string,
	policy domain.SessionInterfaceTransitionPolicy,
) (domain.SessionInterfaceTransition, error) {
	ctx, releaseReplacement, err := m.beginReplacementSessionAction(ctx, id)
	if err != nil {
		return domain.SessionInterfaceTransition{}, err
	}
	defer releaseReplacement()
	if !policy.Valid() {
		return domain.SessionInterfaceTransition{}, errors.Errorf("transition policy %q is invalid", policy)
	}
	if m.agentAccounts == nil {
		return domain.SessionInterfaceTransition{}, ports.ErrAgentAccountUnknown
	}
	store, ok := m.store.(interfaceTransitionStore)
	if !ok {
		return domain.SessionInterfaceTransition{}, ErrInterfaceHandoffUnsupported
	}
	rec, found, err := m.store.GetSession(ctx, id)
	if err != nil {
		return domain.SessionInterfaceTransition{}, err
	}
	if !found {
		return domain.SessionInterfaceTransition{}, ErrNotFound
	}
	if m.isBotSession(rec) {
		return domain.SessionInterfaceTransition{}, errBotSession("switch account", id)
	}
	if rec.IsTerminated {
		return domain.SessionInterfaceTransition{}, ErrTerminated
	}
	if interfaceWorkspaceUnavailable(rec) {
		return domain.SessionInterfaceTransition{}, errors.Errorf("%w: session %s", ErrInterfaceWorkspaceUnavailable, id)
	}
	current, err := m.agentAccounts.SessionAccountID(ctx, id, rec.Harness)
	if err != nil {
		return domain.SessionInterfaceTransition{}, err
	}
	if current == "" {
		return domain.SessionInterfaceTransition{}, ports.ErrAgentAccountProviderMismatch
	}
	if current == accountID {
		return domain.SessionInterfaceTransition{}, ports.ErrAgentAccountUnchanged
	}
	// Refuse an unusable account before claiming the session, so a wrong pick
	// never interrupts the running agent.
	if err := m.agentAccounts.ValidateAccount(ctx, rec.Harness, accountID); err != nil {
		return domain.SessionInterfaceTransition{}, err
	}
	if err := m.refuseImportPinnedMove(ctx, rec, accountID); err != nil {
		return domain.SessionInterfaceTransition{}, err
	}
	nativeID, err := m.handoffNativeConversationID(ctx, rec)
	if err != nil {
		return domain.SessionInterfaceTransition{}, err
	}
	mode := domain.NormalizeSessionMode(rec.Mode)
	now := m.clock()
	transition, created, err := store.CreateSessionInterfaceTransition(ctx, domain.SessionInterfaceTransition{
		ID: m.newLaunchID(), SessionID: id, SourceMode: mode, TargetMode: mode,
		Policy: policy, HistoryPolicy: domain.SessionInterfaceTransitionHistoryStrict,
		Phase: domain.SessionInterfaceTransitionRequested, NativeConversationID: nativeID,
		SourceAccountID: current, TargetAccountID: accountID, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		return domain.SessionInterfaceTransition{}, err
	}
	if !created {
		return transition, ErrInterfaceTransitionInProgress
	}
	if err := m.launchInterfaceTransition(ctx, transition); err != nil {
		return domain.SessionInterfaceTransition{}, err
	}
	return transition, nil
}

// preflightAccountTarget checks, while the source still runs, that the target
// account can resume this conversation.
func (m *Manager) preflightAccountTarget(
	ctx context.Context,
	rec domain.SessionRecord,
	transition domain.SessionInterfaceTransition,
) error {
	if domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeTUI {
		if _, ok := m.store.(accountTransitionRuntimeStore); !ok {
			return ErrInterfaceHandoffUnsupported
		}
	}
	if validator, ok := m.agentAccounts.(ports.AgentAccountHandoffValidator); ok {
		if err := validator.ValidateAccountHandoff(ctx, rec.Harness, transition.SourceAccountID, transition.TargetAccountID, transition.NativeConversationID); err != nil {
			return err
		}
	}
	if err := m.agentAccounts.ValidateAccount(ctx, rec.Harness, transition.TargetAccountID); err != nil {
		return err
	}
	selected, err := m.agentAccounts.ResolveAccount(ctx, ports.AgentAccountResolutionRequest{Harness: rec.Harness, AccountID: transition.TargetAccountID})
	if err != nil {
		return err
	}
	ctx = ports.WithAgentAccount(ctx, selected)
	if err := m.refuseImportPinnedMove(ctx, rec, transition.TargetAccountID); err != nil {
		return err
	}
	agent, ok := m.agents.Agent(rec.Harness)
	if !ok {
		return ErrUnknownHarness
	}
	project, err := m.loadProject(ctx, rec.ProjectID)
	if err != nil {
		return err
	}
	env, err := m.runtimeEnvOnAccount(rec, project.Config.Env, transition.TargetAccountID)
	if err != nil {
		return err
	}
	config := restoredAgentConfig(rec, project.Config)
	if err := m.preflightAccountModels(ctx, rec, config); err != nil {
		return err
	}
	pinRuntimePermissionEnv(env, config.Permissions)
	m.augmentAgentRuntimeEnv(agent, env)
	if err := m.preflightLaunchAuth(ctx, agent, rec, env); err != nil {
		return err
	}
	// Managed profiles share only AO-owned history. A device/external thread is
	// not implicitly imported; require positive visibility before stopping it.
	if transition.NativeConversationID != "" {
		probe, ok := agent.(ports.AgentInterfaceHandoffHistoryProbe)
		if !ok {
			return ErrNativeConversationUnverified
		}
		{
			exists, probeErr := probe.NativeConversationExists(ctx, ports.SessionRef{
				ID: string(rec.ID), WorkspacePath: rec.Metadata.WorkspacePath,
				Metadata: map[string]string{ports.MetadataKeyAgentSessionID: transition.NativeConversationID},
			}, transition.NativeConversationID, env)
			if probeErr != nil {
				return ErrNativeConversationUnverified
			}
			if !exists {
				return errors.Errorf("%w: the account's folder cannot see this conversation", ErrNativeConversationMissing)
			}
		}
	}
	if domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat {
		if m.chat == nil {
			return ports.ErrChatUnsupported
		}
		return m.chat.PreflightChat(ctx, rec.Harness, config.Permissions)
	}
	return m.preflightTerminalLaunch(ctx, agent, rec, project, transition.NativeConversationID, env)
}

func (m *Manager) preflightAccountModels(ctx context.Context, rec domain.SessionRecord, config ports.AgentConfig) error {
	// With no explicit settings the provider chooses its defaults, just as at spawn.
	if config.Model == "" && config.Effort == "" && config.FastMode != domain.AgentFastOn {
		return nil
	}
	covers := func(catalog ports.AgentModelCatalog) bool {
		if savedCatalogCovers(rec.Harness, catalog, config.Model, config.Effort) {
			return true
		}
		// Direct-entry models have no advertised capabilities. Accept the name,
		// but never infer support for an explicit effort or fast requirement.
		return catalog.AllowCustom && config.Model != "" && config.Effort == "" && config.FastMode != domain.AgentFastOn &&
			!catalog.Stale && (catalog.RefreshState == "" || catalog.RefreshState == "idle")
	}
	if m.modelCatalog == nil {
		return ports.ErrModelCapabilitiesUnavailable
	}
	catalog, err := m.modelCatalog.Models(ctx, string(rec.Harness), string(rec.ProjectID), false)
	if err != nil || !covers(catalog) {
		catalog, err = m.modelCatalog.Models(ctx, string(rec.Harness), string(rec.ProjectID), true)
	}
	if err != nil || !covers(catalog) {
		return ports.ErrModelCapabilitiesUnavailable
	}
	if config.FastMode == domain.AgentFastOn {
		for _, model := range catalog.Models {
			if model.ID == config.Model || config.Model == "" && model.IsDefault {
				if !model.SupportsFast {
					return ports.ErrAgentSettingsUnsupported
				}
				break
			}
		}
	}
	return nil
}

// refuseImportPinnedMove refuses moving an imported agy session to a saved
// account whose folder is not the import's own: agy resumes an import with the
// import's folder as its --gemini_dir, whatever the account, so the session
// would record an account its agent never signs in as. A move to the
// computer's own login is allowed; that login is the one agy uses there. Once
// the session runs another conversation than the imported one, its launches
// use the account's folder again, as applyImportedConfigEnv decides.
func (m *Manager) refuseImportPinnedMove(ctx context.Context, rec domain.SessionRecord, accountID string) error {
	if rec.Harness != domain.HarnessAgy || rec.Metadata.ImportSource == nil ||
		rec.Metadata.ProviderConversationID != importedNativeRef(rec.Metadata.ImportSource).NativeSessionID {
		return nil
	}
	env, err := m.agentAccounts.SessionLaunchEnvWith(ctx, rec.ID, accountID, rec.Harness)
	if err != nil {
		return err
	}
	home := strings.TrimSpace(env[agy.GeminiHomeEnv])
	if home == "" || sameDirectory(home, importedNativeRef(rec.Metadata.ImportSource).ConfigDir) {
		return nil
	}
	return ports.ErrAgentAccountImportPinned
}

// beginImportedComputerLogin starts an imported agy session's launch on the
// computer's own login when the import's folder replaces its account's: that
// folder holds no account's file sign-in, so agy signs in there with the
// computer's login. Only an agent launch calls it, before it builds the
// launch's environment, which reads the account override this sets; nothing is
// recorded yet. The launch defers release and calls commit once its agent is
// live, so a launch that fails first leaves the session on its account. Checks
// made while the session's agent still runs change nothing, and inside an
// account move, which owns the override and commits its own target, both are
// no-ops.
func (m *Manager) beginImportedComputerLogin(ctx context.Context, rec domain.SessionRecord) (commit func(context.Context), release func()) {
	commit, release = func(context.Context) {}, func() {}
	if m.agentAccounts == nil || rec.ID == "" || rec.Harness != domain.HarnessAgy || rec.Metadata.ImportSource == nil || m.accountOverride(rec.ID) != "" {
		return commit, release
	}
	device := domain.DeviceAgentAccountID(domain.AgentAccountProviderAgy)
	current, err := m.agentAccounts.SessionAccountID(ctx, rec.ID, rec.Harness)
	if err != nil {
		m.logger.Warn("imported agy session kept on its account: its account could not be read", "session", rec.ID, "error", err)
		return commit, release
	}
	// Only an account whose folder the import's replaces: refuseImportPinnedMove
	// is exactly that test.
	if current == "" || current == device || !errors.Is(m.refuseImportPinnedMove(ctx, rec, current), ports.ErrAgentAccountImportPinned) {
		return commit, release
	}
	m.setAccountOverride(rec.ID, device)
	released := false
	release = func() {
		if released {
			return
		}
		released = true
		m.accountOverrideMu.Lock()
		defer m.accountOverrideMu.Unlock()
		if m.accountOverrides[rec.ID] == device {
			delete(m.accountOverrides, rec.ID)
		}
	}
	commit = func(ctx context.Context) {
		if err := m.agentAccounts.CommitSession(ctx, rec.ID, rec.Harness, device); err != nil {
			m.logger.Warn("imported agy session runs on the computer's login but still names its account: the login could not be recorded", "session", rec.ID, "error", err)
		}
		release()
	}
	return commit, release
}

// dropImportedAccountSignIn drops the account's file-storage switch from an
// imported agy launch that runs in the import's own folder on the computer's
// login: the account override a launch or move sets, or else the session's
// record. While neither names that login, the switch stays: agy asks for the
// account's sign-in rather than run on the computer's login unannounced. It
// only reads.
func (m *Manager) dropImportedAccountSignIn(ctx context.Context, rec domain.SessionRecord, env map[string]string) {
	if m.agentAccounts != nil && rec.ID != "" {
		current := m.accountOverride(rec.ID)
		if current == "" {
			var err error
			if current, err = m.agentAccounts.SessionAccountID(ctx, rec.ID, rec.Harness); err != nil {
				return
			}
		}
		if current != "" && current != domain.DeviceAgentAccountID(domain.AgentAccountProviderAgy) {
			return
		}
	}
	deleteProtectedEnv(env, agy.FileTokenEnv, envKeysCaseInsensitive)
}

// markAccountSwitch tells the conversation that a move which stopped the turn
// in progress is why that turn ended, so the chat shows the switch instead of
// a failure. Best-effort: the move has already committed.
func (m *Manager) markAccountSwitch(ctx context.Context, rec domain.SessionRecord, transition domain.SessionInterfaceTransition) {
	if transition.Policy != domain.SessionInterfaceTransitionInterrupt || domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeChat {
		return
	}
	marker, ok := m.chat.(interface {
		MarkAccountSwitch(context.Context, domain.SessionID, string) error
	})
	if !ok {
		return
	}
	if err := marker.MarkAccountSwitch(ctx, rec.ID, transition.TargetAccountID); err != nil {
		m.logger.Warn("account transition: stopped turn not marked as switched", "sessionID", rec.ID, "transition", transition.ID, "error", err)
	}
}

func (m *Manager) deliverQueuedAfterAccountMove(transition domain.SessionInterfaceTransition) {
	if !transition.AccountMove() || transition.SourceMode != domain.SessionModeChat || m.chat == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), interfaceTransitionStepLimit)
	defer cancel()
	if err := m.chat.DrainChatQueue(ctx, transition.SessionID); err != nil {
		m.logger.Warn("account transition: messages sent during the move not delivered",
			"sessionID", transition.SessionID, "transition", transition.ID, "error", err)
	}
}

// runtimeEnvOnAccount is runtimeEnv as the session's agent would get it on
// accountID, for checks made before the move. It leaves the account override
// alone: the source agent still runs, and a restart of it must keep its own
// account. An account env that cannot be resolved fails the check: the env
// would name another login, and every probe below would pass against it.
func (m *Manager) runtimeEnvOnAccount(rec domain.SessionRecord, projectEnv map[string]string, accountID string) (map[string]string, error) {
	return m.runtimeEnvChecked(rec.ID, rec.ProjectID, rec.IssueID, projectEnv, accountID, rec.Harness)
}

// ExitAgentsOnAccount stops every running agent that uses accountID, before the
// account is removed. Each session stays, its agent exited; opening it resumes
// it only after an explicit account choice; its historical binding remains.
func (m *Manager) ExitAgentsOnAccount(ctx context.Context, accountID string) error {
	if m.agentAccounts == nil {
		return nil
	}
	if store, ok := m.store.(interfaceTransitionStore); ok {
		active, err := store.ListActiveSessionInterfaceTransitions(ctx)
		if err != nil {
			return ports.ErrAgentAccountStorageUnavailable
		}
		for _, transition := range active {
			// Before commit the target has no session binding. Its durable
			// intent is nevertheless an owner, including uncertain shutdown.
			if transition.AccountMove() && (transition.SourceAccountID == accountID || transition.TargetAccountID == accountID) {
				return ports.ErrAgentAccountInUse
			}
		}
	}
	recs, err := m.store.ListAllSessions(ctx)
	if err != nil {
		return err
	}
	var (
		errs  []error
		errMu sync.Mutex
		wg    sync.WaitGroup
	)
	fail := func(err error) {
		errMu.Lock()
		defer errMu.Unlock()
		errs = append(errs, err)
	}
	for _, rec := range recs {
		if rec.IsTerminated {
			continue
		}
		bound, err := m.agentAccounts.SessionAccountID(ctx, rec.ID, rec.Harness)
		if err != nil {
			fail(err)
			continue
		}
		if bound != accountID {
			continue
		}
		// A launch already underway (a resume, a spawn, a move) may have read the
		// account's folder before the removal began; the session still reads as
		// exited until its agent reports. Refuse rather than delete the folder
		// under it: a retry after it settles stops it like any running agent.
		if m.launchInFlight(rec.ID) {
			fail(errors.Errorf("session %s is starting its agent on the account", rec.ID))
			continue
		}
		if rec.Activity.State == domain.ActivityExited {
			continue
		}
		wg.Go(func() {
			if _, err := m.exitAgent(ctx, rec.ID, false); err != nil && !errors.Is(err, ErrAgentExited) {
				fail(err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// launchInFlight reports an agent operation, a transition or an asynchronous
// chat spawn that may still be starting an agent for the session.
func (m *Manager) launchInFlight(id domain.SessionID) bool {
	if m.SessionMutationInProgress(id) {
		return true
	}
	m.asyncChatSpawnsMu.Lock()
	defer m.asyncChatSpawnsMu.Unlock()
	_, starting := m.asyncChatSpawns[id]
	return starting
}

// The account override makes the session's launches use accountID instead of
// its binding while an account transition starts the agent there, before the
// binding commits. Transitions own the session, so only their launch reads it.
func (m *Manager) setAccountOverride(id domain.SessionID, accountID string) {
	m.accountOverrideMu.Lock()
	defer m.accountOverrideMu.Unlock()
	if m.accountOverrides == nil {
		m.accountOverrides = map[domain.SessionID]string{}
	}
	m.accountOverrides[id] = accountID
}

func (m *Manager) clearAccountOverride(id domain.SessionID) {
	m.accountOverrideMu.Lock()
	defer m.accountOverrideMu.Unlock()
	delete(m.accountOverrides, id)
}

func (m *Manager) accountOverride(id domain.SessionID) string {
	m.accountOverrideMu.Lock()
	defer m.accountOverrideMu.Unlock()
	return m.accountOverrides[id]
}
