package chat_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
	sqlite "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

// heldResume holds each resume at the provider, the long part of a start, until
// the test says how that attempt ends.
type heldResume struct {
	entered chan struct{}
	release chan error // nil: the resume succeeds with conv
	conv    *fakeConversation
}

// newHeldService builds a daemon's chat service whose fresh starts use first
// and whose resumes can be held at the provider.
func newHeldService(st *sqlite.Store, first ports.ChatConversation, idPrefix string) (*chatsvc.Service, *heldResume) {
	return newHeldServiceWithStore(st, st, first, idPrefix)
}

func newHeldServiceWithStore(st *sqlite.Store, store chatsvc.Store, first ports.ChatConversation, idPrefix string, configure ...func(*chatsvc.Options)) (*chatsvc.Service, *heldResume) {
	held := &heldResume{entered: make(chan struct{}, 4), release: make(chan error, 1), conv: newFakeConversation()}
	var ids atomic.Int32
	opts := chatsvc.Options{
		Store: store, Sessions: st, Reader: fullSnapshotReader(st),
		Drivers: fakeRegistry{driver: fakeDriver{
			start: func(ports.ChatStartConfig) (ports.ChatConversation, error) { return first, nil },
			resume: func(ports.ChatResumeConfig) (ports.ChatConversation, error) {
				held.entered <- struct{}{}
				if err := <-held.release; err != nil {
					return nil, err
				}
				return held.conv, nil
			},
		}},
		Log:   slog.New(slog.DiscardHandler),
		NewID: func() string { return fmt.Sprintf("%s-%d", idPrefix, ids.Add(1)) },
	}
	for _, apply := range configure {
		apply(&opts)
	}
	return chatsvc.New(opts), held
}

// startedService runs a session's first controller and records its provider
// thread, so a later start resumes it.
func startedService(t *testing.T) (*chatsvc.Service, *sqlite.Store, *heldResume, *fakeConversation, string) {
	t.Helper()
	first := newFakeConversation()
	svc, st, held, workspace := startedServiceWith(t, first)
	return svc, st, held, first, workspace
}

// startedServiceWith runs a session's first controller on first.
func startedServiceWith(t *testing.T, first ports.ChatConversation) (*chatsvc.Service, *sqlite.Store, *heldResume, string) {
	t.Helper()
	st := openStore(t)
	svc, held := newHeldService(st, first, "starting")
	ctx := context.Background()
	workspace := t.TempDir()
	ctrl, err := svc.Start(ctx, chatsvc.StartConfig{SessionID: testSession, ProjectID: testProject, Kind: domain.KindOrchestrator, Harness: domain.HarnessCodex, WorkspacePath: workspace})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	rec, found, err := st.GetSession(ctx, testSession)
	if err != nil || !found {
		t.Fatalf("read session: %v", err)
	}
	rec.Metadata.ProviderConversationID = first.ProviderConversationID()
	rec.Metadata.ControllerGeneration = ctrl.Generation()
	if err := st.UpdateSession(ctx, rec); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Stop(context.Background(), testSession) })
	return svc, st, held, workspace
}

// startingService stops the first controller and returns the service whose
// next resume can be held at the provider.
func startingService(t *testing.T) (*chatsvc.Service, *sqlite.Store, *heldResume, string) {
	t.Helper()
	svc, st, held, _, workspace := startedService(t)
	if err := svc.Stop(context.Background(), testSession); err != nil {
		t.Fatalf("stop: %v", err)
	}
	return svc, st, held, workspace
}

// resume starts the session again in the background and waits until it is
// held at the provider.
func resume(t *testing.T, svc *chatsvc.Service, held *heldResume, workspace string) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := svc.Start(context.Background(), chatsvc.StartConfig{
			SessionID: testSession, ProjectID: testProject, Kind: domain.KindOrchestrator,
			Harness: domain.HarnessCodex, WorkspacePath: workspace, ProviderConversationID: "thread-1",
		})
		done <- err
	}()
	// A failed assertion must not leave the resume holding the gate that the
	// cleanup's Stop waits for.
	t.Cleanup(func() {
		select {
		case held.release <- errors.New("test ended"):
		default:
		}
	})
	select {
	case <-held.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("resume did not reach the provider")
	}
	return done
}

// promptly fails the test when a request takes the daemon a second or more.
func promptly[T any](t *testing.T, name string, call func() (T, error)) (T, error) {
	t.Helper()
	started := time.Now()
	value, err := call()
	if took := time.Since(started); took >= time.Second {
		t.Fatalf("%s took %v while the controller was starting", name, took)
	}
	return value, err
}

func finishProviderTurn(conv *fakeConversation, providerTurn string) {
	conv.emit(
		ports.ChatEvent{Kind: ports.ChatEventTurnStarted, ProviderTurnID: providerTurn, ProviderConversationID: conv.ProviderConversationID()},
		ports.ChatEvent{Kind: ports.ChatEventTurnCompleted, ProviderTurnID: providerTurn, TurnState: domain.TurnStateCompleted, ProviderConversationID: conv.ProviderConversationID()},
	)
}

func awaitSent(t *testing.T, conv *fakeConversation, want []string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Equal(conv.sentTexts(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("sent = %q, want %q", conv.sentTexts(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStartingControllerAnswersAtOnceAndDeliversQueuedInputInOrder(t *testing.T) {
	svc, _, held, workspace := startingService(t)
	ctx := context.Background()
	done := resume(t, svc, held, workspace)

	if _, err := promptly(t, "chat-view", func() (struct{}, error) {
		return struct{}{}, svc.SetChatView(ctx, testSession, "view-1", true)
	}); err != nil {
		t.Fatalf("chat-view = %v", err)
	}
	if _, err := promptly(t, "config-options", func() ([]ports.ChatConfigOption, error) {
		return svc.ConfigOptions(ctx, testSession)
	}); !errors.Is(err, chatsvc.ErrNoController) {
		t.Fatalf("config-options = %v, want ErrNoController", err)
	}
	if _, err := promptly(t, "models", func() ([]ports.ChatModel, error) {
		models, _, err := svc.Models(ctx, testSession)
		return models, err
	}); !errors.Is(err, chatsvc.ErrNoController) {
		t.Fatalf("models = %v, want ErrNoController", err)
	}
	snapshot, err := promptly(t, "snapshot", func() (chatsvc.Snapshot, error) { return svc.Snapshot(ctx, testSession) })
	if err != nil || snapshot.Controller != ports.ChatControllerConnecting {
		t.Fatalf("snapshot while starting = %q, %v; want connecting", snapshot.Controller, err)
	}

	first, err := promptly(t, "messages", func() (domain.ConversationTurn, error) {
		return svc.Send(ctx, testSession, ports.ChatUserMessage{Text: "first", ClientMessageID: "msg-a", Origin: domain.MessageOriginHuman})
	})
	if err != nil || first.ID == "" || first.State != domain.TurnStateQueued {
		t.Fatalf("send while starting = %+v, %v; want a queued turn", first, err)
	}
	duplicate, err := promptly(t, "messages retry", func() (domain.ConversationTurn, error) {
		return svc.Send(ctx, testSession, ports.ChatUserMessage{Text: "first", ClientMessageID: "msg-a", Origin: domain.MessageOriginHuman})
	})
	if err != nil || duplicate.ID != "" {
		t.Fatalf("retried send = %+v, %v; want the existing message", duplicate, err)
	}
	steered, err := promptly(t, "steer-or-send", func() (chatsvc.SteerOrSendResult, error) {
		return svc.SteerOrSend(ctx, testSession, ports.ChatUserMessage{Text: "second", ClientMessageID: "msg-b", Origin: domain.MessageOriginHuman}, false)
	})
	if err != nil || steered.Steered || steered.Turn.State != domain.TurnStateQueued {
		t.Fatalf("steer-or-send while starting = %+v, %v; want a queued turn", steered, err)
	}
	if _, err := promptly(t, "session send", func() (string, error) {
		return svc.RelaySessionChatTurn(ctx, testSession, "third", "msg-c", ports.MessageDeliveryOptions{})
	}); err != nil {
		t.Fatalf("session send while starting = %v", err)
	}
	if sent := held.conv.sentTexts(); len(sent) != 0 {
		t.Fatalf("sent before the controller started: %q", sent)
	}

	held.release <- nil
	if err := <-done; err != nil {
		t.Fatalf("resume: %v", err)
	}
	awaitSent(t, held.conv, []string{"first"})
	// Input waiting behind the first turn goes together, in enqueue order (#11075).
	finishProviderTurn(held.conv, "provider-turn-1")
	deadline := time.Now().Add(5 * time.Second)
	for len(held.conv.sentTexts()) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	sent := held.conv.sentTexts()
	if len(sent) != 2 {
		t.Fatalf("sent = %q, want first then one batch", sent)
	}
	items := parseDeliveredBatch(t, sent[1])
	if len(items) != 2 || items[0].Text != "second" || items[1].Text != "third" {
		t.Fatalf("batched input = %+v, want second then third", items)
	}
}

func TestFailedStartKeepsQueuedInputForTheNextStart(t *testing.T) {
	svc, st, held, workspace := startingService(t)
	ctx := context.Background()

	done := resume(t, svc, held, workspace)
	queued, err := svc.Send(ctx, testSession, ports.ChatUserMessage{Text: "kept", ClientMessageID: "msg-kept", Origin: domain.MessageOriginHuman})
	if err != nil || queued.ID == "" {
		t.Fatalf("send while starting = %+v, %v", queued, err)
	}
	held.release <- errors.New("provider unavailable")
	if err := <-done; err == nil {
		t.Fatal("held resume unexpectedly succeeded")
	}
	turn, err := st.TurnByID(ctx, queued.ID)
	if err != nil || turn.State != domain.TurnStateQueued {
		t.Fatalf("queued input after a failed start = %q, %v; want queued", turn.State, err)
	}
	if snapshot, err := svc.Snapshot(ctx, testSession); err != nil || snapshot.Controller != ports.ChatControllerStopped {
		t.Fatalf("snapshot after a failed start = %q, %v; want stopped", snapshot.Controller, err)
	}

	done = resume(t, svc, held, workspace)
	held.release <- nil
	if err := <-done; err != nil {
		t.Fatalf("second resume: %v", err)
	}
	awaitSent(t, held.conv, []string{"kept"})
}

func TestStartingIntakeSnapshotDoesNotBlockAnotherSessionOrEnterLaterStart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type waitForSnapshot struct{}
	reading, release := make(chan struct{}), make(chan struct{})
	st := openStore(t)
	const other = domain.SessionID("p1-2")
	rec, _, err := st.GetSession(ctx, testSession)
	if err != nil {
		t.Fatal(err)
	}
	rec.ID, rec.Kind = other, domain.KindWorker
	if _, err := st.CreateSession(ctx, rec); err != nil {
		t.Fatal(err)
	}
	svc, held := newHeldServiceWithStore(st, st, newFakeConversation(), "intake", func(opts *chatsvc.Options) {
		opts.Reader = chatsvc.SnapshotReaderFunc(func(ctx context.Context, id string) (chatsvc.ConversationRows, error) {
			if ctx.Value(waitForSnapshot{}) != true {
				return fullSnapshotReader(st).LoadConversationSnapshot(ctx, id)
			}
			close(reading)
			select {
			case <-release:
			case <-ctx.Done():
				return chatsvc.ConversationRows{}, ctx.Err()
			}
			return chatsvc.ConversationRows{
				Turns:    []domain.ConversationTurn{{ID: "interrupted", ProviderTurnID: "native", State: domain.TurnStateInterrupted}},
				Messages: []domain.ConversationMessage{{ID: "original", TurnID: "interrupted", Role: domain.MessageRoleUser, Text: "original", Sequence: 1}},
			}, nil
		})
	})
	workspace := t.TempDir()
	first := resume(t, svc, held, workspace)
	stale := make(chan error, 1)
	go func() {
		_, err := svc.QueueUserMessage(context.WithValue(ctx, waitForSnapshot{}, true), testSession, ports.ChatUserMessage{
			Text: "Continue", ClientMessageID: "stale-input", Continuation: true,
		})
		stale <- err
	}()
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("intake did not reach the full snapshot")
	}
	otherDone := make(chan error, 1)
	go func() {
		_, err := svc.Start(ctx, chatsvc.StartConfig{SessionID: other, ProjectID: testProject, Kind: domain.KindWorker, Harness: domain.HarnessCodex, WorkspacePath: workspace})
		otherDone <- err
	}()
	select {
	case err := <-otherDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("another session's Start waited for the held snapshot")
	}
	second := make(chan error, 1)
	go func() {
		_, err := svc.Start(ctx, chatsvc.StartConfig{SessionID: testSession, ProjectID: testProject, Kind: domain.KindOrchestrator, Harness: domain.HarnessCodex, WorkspacePath: workspace, ProviderConversationID: "thread-1"})
		second <- err
	}()
	// Hold Start-2 at the provider after Start-1 ends. Intake prepared under
	// Start-1 must never be written as Start-2's first queued message.
	held.release <- errors.New("first resume failed")
	if err := <-first; err == nil {
		t.Fatal("first resume unexpectedly succeeded")
	}
	select {
	case <-held.entered:
	case <-ctx.Done():
		t.Fatal("second start did not enter")
	}
	close(release)
	if err := <-stale; !errors.Is(err, chatsvc.ErrNotProvisioning) {
		t.Fatalf("stale snapshot result = %v, want ErrNotProvisioning", err)
	}
	conversation, err := st.ConversationForSession(ctx, testSession)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := st.ConversationMessageByClientID(ctx, conversation.ID, "stale-input"); err != nil || found {
		t.Fatalf("old start wrote a stale message: found=%t, err=%v", found, err)
	}
	held.release <- errors.New("test concluded")
	<-second
	_ = svc.Stop(ctx, other)
}

func awaitTurnState(t *testing.T, st *sqlite.Store, turnID string, want domain.TurnState) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		turn, err := st.TurnByID(context.Background(), turnID)
		if err == nil && turn.State == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("turn %s = %q, %v; want %q", turnID, turn.State, err, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStartAfterCrashDeliversInputQueuedWhileStarting(t *testing.T) {
	crashed, st, _, first, workspace := startedService(t)
	ctx := context.Background()
	// The daemon dies with one turn running and one queued behind it.
	running, err := crashed.Send(ctx, testSession, ports.ChatUserMessage{Text: "running at the crash", ClientMessageID: "msg-running", Origin: domain.MessageOriginHuman})
	if err != nil {
		t.Fatal(err)
	}
	first.emit(ports.ChatEvent{Kind: ports.ChatEventTurnStarted, ProviderTurnID: "provider-turn-1", ProviderConversationID: first.ProviderConversationID()})
	awaitTurnState(t, st, running.ID, domain.TurnStateRunning)
	queuedBefore, err := crashed.Send(ctx, testSession, ports.ChatUserMessage{Text: "queued before the crash", ClientMessageID: "msg-before", Origin: domain.MessageOriginHuman})
	if err != nil || queuedBefore.State != domain.TurnStateQueued {
		t.Fatalf("queue behind the running turn = %+v, %v", queuedBefore, err)
	}

	// The next daemon resumes the session while the user types.
	svc, held := newHeldService(st, first, "restarted")
	held.conv.turnSeq = 1
	t.Cleanup(func() { _ = svc.Stop(context.Background(), testSession) })
	done := resume(t, svc, held, workspace)
	intake, err := svc.Send(ctx, testSession, ports.ChatUserMessage{Text: "typed while starting", ClientMessageID: "msg-intake", Origin: domain.MessageOriginHuman})
	if err != nil || intake.State != domain.TurnStateQueued {
		t.Fatalf("send while starting = %+v, %v", intake, err)
	}
	held.release <- nil
	if err := <-done; err != nil {
		t.Fatalf("resume: %v", err)
	}
	awaitSent(t, held.conv, []string{"queued before the crash"})
	awaitTurnState(t, st, running.ID, domain.TurnStateFailed)
	finishProviderTurn(held.conv, "provider-turn-2")
	awaitSent(t, held.conv, []string{"queued before the crash", "typed while starting"})
}

func TestInputQueuedAsAStartSettlesIsDelivered(t *testing.T) {
	svc, st, held, workspace := startingService(t)
	ctx := context.Background()
	// A send arrives while the start is settling orphaned work.
	var typed domain.ConversationTurn
	var typedErr error
	sent := make(chan struct{})
	svc.SetBeforeOrphanSettlementForTest(func() {
		svc.SetBeforeOrphanSettlementForTest(nil)
		go func() {
			defer close(sent)
			typed, typedErr = svc.Send(ctx, testSession, ports.ChatUserMessage{Text: "typed as it settles", ClientMessageID: "msg-settle", Origin: domain.MessageOriginHuman})
		}()
		// Give the send time to land before the settlement, if it can.
		select {
		case <-sent:
		case <-time.After(200 * time.Millisecond):
		}
	})
	done := resume(t, svc, held, workspace)
	held.release <- nil
	if err := <-done; err != nil {
		t.Fatalf("resume: %v", err)
	}
	<-sent
	if typedErr != nil || typed.State != domain.TurnStateQueued {
		t.Fatalf("send as the start settles = %+v, %v; want a queued turn", typed, typedErr)
	}
	awaitSent(t, held.conv, []string{"typed as it settles"})
	if turn, err := st.TurnByID(ctx, typed.ID); err != nil || turn.State == domain.TurnStateFailed {
		t.Fatalf("turn queued as the start settled = %q, %v; want it kept", turn.State, err)
	}
}

func TestSteerRetriedWhileStartingReplaysItsReceipt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		steer   error
		wantErr error
	}{
		{name: "accepted"},
		{name: "uncertain", steer: errors.New("transport outcome unknown"), wantErr: chatsvc.ErrSteerDeliveryUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := newSteerRecorder()
			svc, _, held, workspace := startedServiceWith(t, provider)
			ctx := context.Background()
			if _, err := svc.Send(ctx, testSession, ports.ChatUserMessage{Text: "long", ClientMessageID: "msg-long", Origin: domain.MessageOriginHuman}); err != nil {
				t.Fatal(err)
			}
			provider.emit(ports.ChatEvent{Kind: ports.ChatEventTurnStarted, ProviderTurnID: "provider-turn-1"})
			provider.failWith(tc.steer)
			steer := ports.ChatUserMessage{Text: "guidance", ClientMessageID: "msg-steer", Origin: domain.MessageOriginHuman}
			// The previous controller took the steer, but its answer was lost.
			if _, err := svc.SteerOrSend(ctx, testSession, steer, false); !errors.Is(err, tc.wantErr) {
				t.Fatalf("steer = %v, want %v", err, tc.wantErr)
			}
			if err := svc.Stop(ctx, testSession); err != nil {
				t.Fatalf("stop: %v", err)
			}

			done := resume(t, svc, held, workspace)
			if tc.wantErr == nil {
				recovered, err := promptly(t, "recover-only while starting", func() (chatsvc.SteerOrSendResult, error) {
					return svc.SteerOrSend(ctx, testSession, ports.ChatUserMessage{ClientMessageID: steer.ClientMessageID}, true)
				})
				if err != nil || !recovered.Duplicate || !recovered.Steered {
					t.Fatalf("recover-only while starting = %+v, %v", recovered, err)
				}
			}
			retried, err := promptly(t, "steer-or-send retry", func() (chatsvc.SteerOrSendResult, error) {
				return svc.SteerOrSend(ctx, testSession, steer, false)
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("retry = %+v, %v; want %v", retried, err, tc.wantErr)
				}
			} else if err != nil || !retried.Steered || !retried.Duplicate || retried.Turn.ID != "" {
				t.Fatalf("retry = %+v, %v; want the stored steer", retried, err)
			}
			held.release <- nil
			if err := <-done; err != nil {
				t.Fatalf("resume: %v", err)
			}
			if sent := held.conv.sentTexts(); len(sent) != 0 {
				t.Fatalf("resumed controller was sent %q; the steer must not go again", sent)
			}
		})
	}
}

func TestRecoverSteerOrSendFindsSendReceiptWhileStarting(t *testing.T) {
	svc, _, held, _, workspace := startedService(t)
	ctx := t.Context()
	result, err := svc.SteerOrSend(ctx, testSession, ports.ChatUserMessage{Text: "normal send", ClientMessageID: "sent-once"}, false)
	if err != nil || result.Turn.ID == "" {
		t.Fatalf("send fallback = %+v, %v", result, err)
	}
	if err := svc.Stop(ctx, testSession); err != nil {
		t.Fatal(err)
	}
	done := resume(t, svc, held, workspace)
	recovered, err := promptly(t, "recover-only send receipt", func() (chatsvc.SteerOrSendResult, error) {
		return svc.SteerOrSend(ctx, testSession, ports.ChatUserMessage{ClientMessageID: "sent-once"}, true)
	})
	held.release <- nil
	if resumeErr := <-done; resumeErr != nil {
		t.Fatal(resumeErr)
	}
	if err != nil || !recovered.Duplicate || recovered.Turn.ID != result.Turn.ID {
		t.Fatalf("recover-only = %+v, %v", recovered, err)
	}
	if len(held.conv.sentTexts()) != 0 {
		t.Fatal("recover-only dispatched the earlier input")
	}
}

// heldCleanupStore holds a stopped controller's exit cleanup until released.
type heldCleanupStore struct {
	*sqlite.Store
	entered chan struct{}
	release chan struct{}
}

func (s *heldCleanupStore) CleanupOwnedControllerWork(ctx context.Context, session domain.SessionID, conversationID, generation string, now time.Time) (bool, error) {
	s.entered <- struct{}{}
	<-s.release
	return s.Store.CleanupOwnedControllerWork(ctx, session, conversationID, generation, now)
}

func TestInputQueuedWhileTheOldControllerCleansUpIsDelivered(t *testing.T) {
	synctest.Test(t, checkInputQueuedDuringCleanup)
}

func checkInputQueuedDuringCleanup(t *testing.T) {
	st := openStore(t)
	store := &heldCleanupStore{Store: st, entered: make(chan struct{}, 1), release: make(chan struct{})}
	first := newFakeConversation()
	svc, held := newHeldServiceWithStore(st, store, first, "exit")
	ctx := context.Background()
	workspace := t.TempDir()
	ctrl, err := svc.Start(ctx, chatsvc.StartConfig{SessionID: testSession, ProjectID: testProject, Kind: domain.KindOrchestrator, Harness: domain.HarnessCodex, WorkspacePath: workspace})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	rec, found, err := st.GetSession(ctx, testSession)
	if err != nil || !found {
		t.Fatalf("read session: %v", err)
	}
	rec.Metadata.ProviderConversationID = first.ProviderConversationID()
	rec.Metadata.ControllerGeneration = ctrl.Generation()
	if err := st.UpdateSession(ctx, rec); err != nil {
		t.Fatal(err)
	}
	releaseCleanup := sync.OnceFunc(func() { close(store.release) })
	t.Cleanup(func() {
		releaseCleanup()
		select {
		case held.release <- errors.New("test ended"):
		default:
		}
		_ = svc.Stop(context.Background(), testSession)
	})

	// The provider exits on its own; the old controller is stopped but still
	// settling what its generation owns.
	_ = first.Close()
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("stopped controller did not start its cleanup")
	}
	done := make(chan error, 1)
	go func() {
		_, err := svc.Start(context.Background(), chatsvc.StartConfig{
			SessionID: testSession, ProjectID: testProject, Kind: domain.KindOrchestrator,
			Harness: domain.HarnessCodex, WorkspacePath: workspace, ProviderConversationID: "thread-1",
		})
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		snapshot, err := svc.Snapshot(ctx, testSession)
		if err == nil && snapshot.Controller == ports.ChatControllerConnecting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("resume never read as starting: %q, %v", snapshot.Controller, err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Hold the new provider until Send returns its durable queue receipt.
	sendCtx, cancelSend := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSend()
	var typed domain.ConversationTurn
	var typedErr error
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		typed, typedErr = svc.Send(sendCtx, testSession, ports.ChatUserMessage{Text: "typed during cleanup", ClientMessageID: "msg-cleanup", Origin: domain.MessageOriginHuman})
	}()
	// Let Send reach the cleanup wait while the old controller is still held.
	synctest.Wait()
	select {
	case <-sent:
		t.Fatalf("send returned before the old controller finished cleanup: %+v, %v", typed, typedErr)
	default:
	}
	releaseCleanup()
	<-sent
	if typedErr != nil || typed.State != domain.TurnStateQueued {
		t.Fatalf("send during the old controller's cleanup = %+v, %v; want a queued turn", typed, typedErr)
	}
	select {
	case <-held.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("resume did not reach the provider")
	}
	held.release <- nil
	if err := <-done; err != nil {
		t.Fatalf("resume: %v", err)
	}
	awaitSent(t, held.conv, []string{"typed during cleanup"})
	awaitTurnState(t, st, typed.ID, domain.TurnStateRunning)
}
