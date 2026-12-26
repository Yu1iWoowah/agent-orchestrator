package integration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/codexops"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	agentsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/agent"
	prsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/pr"
	sessionsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/session"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type stubRuntime struct {
	created   int
	destroyed int
	// aliveByHandle scripts IsAlive per handle ID. If a handle ID is absent,
	// IsAlive returns true (default: alive), matching the pre-existing behavior
	// that all other tests relied on.
	aliveByHandle    map[string]bool
	destroyedHandles []string
}

func (s *stubRuntime) Create(_ context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	s.created++
	return ports.RuntimeHandle{ID: "h1"}, nil
}
func (s *stubRuntime) Destroy(_ context.Context, h ports.RuntimeHandle) error {
	s.destroyed++
	s.destroyedHandles = append(s.destroyedHandles, h.ID)
	return nil
}
func (s *stubRuntime) IsAlive(_ context.Context, h ports.RuntimeHandle) (bool, error) {
	if s.aliveByHandle != nil {
		if alive, ok := s.aliveByHandle[h.ID]; ok {
			return alive, nil
		}
	}
	return true, nil
}
func (s *stubRuntime) ProbeFencedRuntime(ctx context.Context, ref ports.FencedRuntimeRef) ports.FencedProbeResult {
	alive, err := s.IsAlive(ctx, ref.Handle)
	if err != nil {
		return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonProbeFailed}
	}
	if alive {
		return ports.FencedProbeResult{Liveness: ports.FencedAlive, Reason: ports.FencedReasonExactMatch}
	}
	return ports.FencedProbeResult{Liveness: ports.FencedDead, Reason: ports.FencedReasonExactAbsent}
}
func (s *stubRuntime) GetOutput(_ context.Context, _ ports.RuntimeHandle, _ int) (string, error) {
	return "", nil
}

type stubAgent struct{}

func (stubAgent) GetConfigSpec(context.Context) (ports.ConfigSpec, error) {
	return ports.ConfigSpec{}, nil
}
func (stubAgent) GetLaunchCommand(context.Context, ports.LaunchConfig) ([]string, error) {
	return []string{"launch"}, nil
}
func (stubAgent) GetPromptDeliveryStrategy(context.Context, ports.LaunchConfig) (ports.PromptDeliveryStrategy, error) {
	return ports.PromptDeliveryInCommand, nil
}
func (stubAgent) GetAgentHooks(context.Context, ports.WorkspaceHookConfig) error { return nil }
func (stubAgent) GetRestoreCommand(_ context.Context, cfg ports.RestoreConfig) ([]string, bool, error) {
	if id := cfg.Session.Metadata[ports.MetadataKeyAgentSessionID]; id != "" {
		return []string{"resume", id}, true, nil
	}
	return nil, false, nil
}
func (stubAgent) SessionInfo(context.Context, ports.SessionRef) (ports.SessionInfo, bool, error) {
	return ports.SessionInfo{}, false, nil
}

// stubAgents resolves every harness to the same stubAgent.
type stubAgents struct{}

func (stubAgents) Agent(domain.AgentHarness) (ports.Agent, bool) { return stubAgent{}, true }

type stubWorkspace struct{ destroyed int }

func (s *stubWorkspace) Create(_ context.Context, cfg ports.WorkspaceConfig) (ports.WorkspaceInfo, error) {
	return ports.WorkspaceInfo{Path: "/ws/" + string(cfg.SessionID), Branch: cfg.Branch, SessionID: cfg.SessionID, ProjectID: cfg.ProjectID}, nil
}
func (s *stubWorkspace) Destroy(context.Context, ports.WorkspaceInfo) error {
	s.destroyed++
	return nil
}
func (s *stubWorkspace) Restore(ctx context.Context, cfg ports.WorkspaceConfig) (ports.WorkspaceInfo, error) {
	return s.Create(ctx, cfg)
}
func (s *stubWorkspace) ForceDestroy(context.Context, ports.WorkspaceInfo) error { return nil }
func (s *stubWorkspace) StashUncommitted(_ context.Context, _ ports.WorkspaceInfo) (string, error) {
	return "", nil
}
func (s *stubWorkspace) ApplyPreserved(_ context.Context, _ ports.WorkspaceInfo, _ string) error {
	return nil
}

func (s *stubWorkspace) AddExclude(_ context.Context, _ ports.WorkspaceInfo, _ ...string) error {
	return nil
}

type captureMessenger struct{ msgs []string }

func (c *captureMessenger) Send(_ context.Context, _ domain.SessionID, msg string) error {
	c.msgs = append(c.msgs, msg)
	return nil
}

type retryingCodexAccountFactory struct{ opens atomic.Int32 }

func (f *retryingCodexAccountFactory) Open(context.Context, ports.CodexAccountContext) (ports.CodexAccountClient, error) {
	if f.opens.Add(1) == 1 {
		return nil, errors.New("secret credential /private/path")
	}
	return stubCodexAccountClient{}, nil
}

func (*retryingCodexAccountFactory) Capabilities(context.Context) domain.CodexAccountCapabilities {
	return domain.CodexAccountCapabilities{}
}

type stubCodexAccountClient struct{}

func (stubCodexAccountClient) Read(context.Context, bool) (ports.CodexAccountObservation, error) {
	return ports.CodexAccountObservation{Authentication: domain.AgentAuthenticationUnauthorized}, nil
}
func (stubCodexAccountClient) Logout(context.Context) error { return nil }
func (stubCodexAccountClient) ReadCapacity(context.Context) (ports.CodexCapacityObservation, error) {
	return ports.CodexCapacityObservation{}, nil
}
func (stubCodexAccountClient) ReadUsage(context.Context) (ports.CodexUsageObservation, error) {
	return ports.CodexUsageObservation{}, nil
}
func (stubCodexAccountClient) ConsumeResetCredit(context.Context, string) (domain.CodexResetCreditOutcome, error) {
	return "", nil
}
func (stubCodexAccountClient) Events() <-chan ports.CodexAccountEvent {
	events := make(chan ports.CodexAccountEvent)
	close(events)
	return events
}
func (stubCodexAccountClient) Close() error { return nil }

type stack struct {
	store *sqlite.Store
	sm    *sessionsvc.Service
	mgr   *sessionmanager.Manager
	lcm   *lifecycle.Manager
	prm   *prsvc.Manager
	rt    *stubRuntime
	ws    *stubWorkspace
	msg   *captureMessenger
}

func newStack(t *testing.T) *stack {
	t.Helper()
	ctx := context.Background()
	store, err := sqlitetest.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID:           "mer",
		Path:         "/repo/mer",
		RegisteredAt: time.Now(),
		Config: domain.ProjectConfig{
			Worker:       domain.RoleOverride{Harness: domain.HarnessClaudeCode},
			Orchestrator: domain.RoleOverride{Harness: domain.HarnessClaudeCode},
		},
	}); err != nil {
		t.Fatal(err)
	}
	msg := &captureMessenger{}
	lcm := lifecycle.New(store, msg)
	prm := prsvc.New(prsvc.Deps{Writer: store, Lifecycle: lcm})
	rt := &stubRuntime{}
	ws := &stubWorkspace{}
	mgr := sessionmanager.New(sessionmanager.Deps{Runtime: rt, Agents: stubAgents{}, Workspace: ws, Store: store, Messenger: msg, Lifecycle: lcm, LookPath: func(string) (string, error) { return "/usr/bin/true", nil }})
	lcm.SetCompletionTerminator(mgr)
	sm := sessionsvc.New(mgr, store)
	return &stack{store: store, sm: sm, mgr: mgr, lcm: lcm, prm: prm, rt: rt, ws: ws, msg: msg}
}

func TestDelegateEndpointDoesNotDependOnCodexDeviceReconciliation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := sqlitetest.Open(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/repo/mer", RegisteredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	var now atomic.Int64
	now.Store(100)
	factory := &retryingCodexAccountFactory{}
	gate := codexops.NewGate()
	globalHome := filepath.Join(root, "global")
	if err := os.MkdirAll(globalHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalHome, "auth.json"), []byte(`{"tokens":{"access_token":"test-only"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	agents := agentsvc.NewWithDeps(agentsvc.Deps{
		Context:                ctx,
		Logger:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		CodexAccountRoot:       filepath.Join(root, "accounts"),
		CodexPendingRoot:       filepath.Join(root, "pending"),
		CodexSwitchStagingRoot: filepath.Join(root, "staging"),
		CodexGlobalHome:        globalHome,
		CodexAccounts:          factory,
		CodexOperationGate:     gate,
		Clock:                  func() time.Time { return time.Unix(now.Load(), 0) },
	})
	runtime := &stubRuntime{}
	workspace := &stubWorkspace{}
	lcm := lifecycle.New(store, &captureMessenger{})
	manager := sessionmanager.New(sessionmanager.Deps{
		Runtime: runtime, Agents: stubAgents{}, Workspace: workspace, Store: store,
		Lifecycle: lcm, LookPath: func(string) (string, error) { return "/usr/bin/true", nil },
		CodexOperationGate: gate,
	})
	manager.SetAgentReadiness(agents)
	lcm.SetCompletionTerminator(manager)
	sessions := sessionsvc.New(manager, store)
	router := httpd.NewRouterWithControl(config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, httpd.APIDeps{Sessions: sessions}, httpd.ControlDeps{})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	delegate := func() (int, []byte) {
		t.Helper()
		request, requestErr := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/api/v1/orchestrators/delegate", bytes.NewBufferString(`{"projectId":"mer","brief":"Fix it","agent":"codex","mode":"tui"}`))
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		request.Header.Set("Content-Type", "application/json")
		response, requestErr := server.Client().Do(request)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		defer response.Body.Close()
		body, readErr := io.ReadAll(response.Body)
		if readErr != nil {
			t.Fatal(readErr)
		}
		return response.StatusCode, body
	}

	status, body := delegate()
	if status != http.StatusAccepted {
		t.Fatalf("delegate = %d, want 202 while device reconciliation is unavailable; body=%s", status, body)
	}
	if runtime.created != 1 {
		t.Fatalf("runtime Create calls = %d, want 1", runtime.created)
	}
	if factory.opens.Load() != 0 {
		t.Fatalf("ordinary launch opened account-management client %d times", factory.opens.Load())
	}

	if err := agents.EnsureCodexDeviceAccountReconciled(ctx); err != nil {
		t.Fatalf("local device reconciliation: %v", err)
	}
	if factory.opens.Load() != 0 {
		t.Fatalf("local reconciliation opened account-management client %d times", factory.opens.Load())
	}
	accounts, err := agents.CachedCodexAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if accounts.ActiveAccountID == "" || !accounts.DeviceReconciliation.ActiveAccountVerified {
		t.Fatalf("locally imported device account was not active: %#v", accounts)
	}
	if runtime.created != 1 {
		t.Fatalf("reconciliation restarted sessions: runtime Create calls=%d", runtime.created)
	}
}

func TestSpawnPRKillRoundTrip(t *testing.T) {
	ctx := context.Background()
	st := newStack(t)
	sess, _, _, err := st.sm.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Branch: "b", Prompt: "do it"})
	if err != nil {
		t.Fatal(err)
	}
	if sess.ID != "mer-1" || sess.Status != domain.StatusIdle {
		t.Fatalf("spawn got %+v", sess)
	}
	rec, ok, _ := st.store.GetSession(ctx, sess.ID)
	if !ok || rec.Metadata.RuntimeHandleID != "h1" || rec.IsTerminated {
		t.Fatalf("post-spawn row wrong: %+v", rec)
	}
	if err := st.prm.ApplyObservation(ctx, sess.ID, ports.PRObservation{Fetched: true, URL: "pr1", Number: 1, CI: domain.CIFailing, Checks: []ports.PRCheckObservation{{Name: "build", CommitHash: "c1", Status: domain.PRCheckFailed, LogTail: "boom"}}}); err != nil {
		t.Fatal(err)
	}
	got, err := st.sm.Get(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != domain.StatusCIFailed {
		t.Fatalf("want ci_failed, got %q", got.Status)
	}
	freed, err := st.sm.Kill(ctx, sess.ID)
	if err != nil || !freed {
		t.Fatalf("kill freed=%v err=%v", freed, err)
	}
	rec, _, _ = st.store.GetSession(ctx, sess.ID)
	if !rec.IsTerminated {
		t.Fatalf("post-kill row should be terminated: %+v", rec)
	}
}

func TestRestoreRoundTripPreservesMetadata(t *testing.T) {
	ctx := context.Background()
	st := newStack(t)
	sess, _, _, err := st.sm.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Branch: "b", Prompt: "prompt"})
	if err != nil {
		t.Fatal(err)
	}
	rec, _, _ := st.store.GetSession(ctx, sess.ID)
	rec.Metadata.AgentSessionID = "agent-x"
	if err := st.store.UpdateSession(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if _, err := st.sm.Kill(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	restored, err := st.sm.Restore(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Session.IsTerminated || restored.Session.Metadata.AgentSessionID != "agent-x" {
		t.Fatalf("restored wrong: %+v", restored)
	}
}

func TestCDCPollerReceivesSessionAndPREvents(t *testing.T) {
	ctx := context.Background()
	st := newStack(t)
	b := cdc.NewBroadcaster()
	var got []cdc.Event
	b.Subscribe(func(e cdc.Event) { got = append(got, e) })
	poller := cdc.NewPoller(st.store, b, cdc.PollerConfig{})
	sess, _, _, err := st.sm.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.prm.ApplyObservation(ctx, sess.ID, ports.PRObservation{Fetched: true, URL: "pr1", Number: 1, Review: domain.ReviewApproved}); err != nil {
		t.Fatal(err)
	}
	if err := poller.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if len(got) < 2 {
		t.Fatalf("want CDC events, got %d", len(got))
	}
}
