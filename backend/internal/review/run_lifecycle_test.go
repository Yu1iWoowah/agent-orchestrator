package review

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/observe/reaper"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/agentaccounts"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

// lifecycleEngine is an engine over a real SQLite store with a movable clock,
// driven by a real runtime reaper, so every test exercises the store's
// guarded transitions and the reaper's observe -> update path.
type lifecycleEngine struct {
	*Engine
	store  *sqlite.Store
	worker domain.SessionRecord
	now    *time.Time
	reaper *reaper.Reaper
	// ids continues across restarts, as real ids never repeat.
	ids *int
}

func newLifecycleEngine(t *testing.T, launcher *fakeLauncher) lifecycleEngine {
	t.Helper()
	return newLifecycleEngineWith(t, launcher, RunLifecycleConfig{})
}

func newLifecycleEngineWith(t *testing.T, launcher *fakeLauncher, cfg RunLifecycleConfig) lifecycleEngine {
	t.Helper()
	st := newSQLiteReviewStore(t)
	worker := liveWorker()
	seedReviewWorker(t, st, worker)
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	s := lifecycleEngine{store: st, worker: worker, now: &now, ids: new(int)}
	s.Engine = s.restart(t, launcher, cfg)
	return s
}

// restart builds a new engine and reaper over the same store, as a daemon
// restart does, and runs the reaper's boot pass.
func (s *lifecycleEngine) restart(t *testing.T, launcher *fakeLauncher, cfg RunLifecycleConfig) *Engine {
	t.Helper()
	eng := s.restartBeforeBoot(t, launcher, cfg)
	s.pass(t)
	return eng
}

// restartBeforeBoot is restart without the reaper's boot pass, as the daemon
// is between Chat reviewer recovery and ReconcileRuntime. Like the daemon,
// the engine reserves a previous daemon's runs for that pass.
func (s *lifecycleEngine) restartBeforeBoot(t *testing.T, launcher *fakeLauncher, cfg RunLifecycleConfig) *Engine {
	t.Helper()
	ids := s.ids
	now := s.now
	eng := New(Deps{
		Store: s.store, Sessions: s.store, PRs: prAt("sha1"), Launcher: launcher, RunLifecycle: cfg,
		AwaitBootPass: true,
		Clock:         func() time.Time { return *now },
		NewID:         func() string { *ids++; return fmt.Sprintf("id-%d", *ids) },
	})
	s.Engine = eng
	s.reaper = reaper.New(noWorkers{}, noWorkers{}, noWorkers{}, reaper.Config{Clock: func() time.Time { return *now }})
	s.reaper.BindReviewers(eng)
	return eng
}

// noWorkers stands in for the worker side of the reaper: no sessions.
type noWorkers struct{}

func (noWorkers) ListLiveSessions(context.Context) ([]domain.SessionRecord, error) { return nil, nil }
func (noWorkers) ApplyRuntimeObservation(context.Context, domain.SessionID, ports.RuntimeFacts) error {
	return nil
}
func (noWorkers) IsAlive(context.Context, ports.RuntimeHandle) (bool, error) { return true, nil }

// pass runs one reaper cycle.
func (s lifecycleEngine) pass(t *testing.T) {
	t.Helper()
	if err := s.reaper.Tick(context.Background()); err != nil {
		t.Fatalf("reaper Tick: %v", err)
	}
}

// wait lets d pass the way the daemon does: a reaper cycle every 5 s.
func (s lifecycleEngine) wait(t *testing.T, d time.Duration) {
	t.Helper()
	for d > 0 {
		step := min(d, reaper.DefaultTickInterval)
		s.advance(step)
		d -= step
		s.pass(t)
	}
}

func (s lifecycleEngine) advance(d time.Duration) { *s.now = s.now.Add(d) }

func (s lifecycleEngine) trigger(t *testing.T) domain.ReviewRun {
	t.Helper()
	res, err := s.TriggerWithOptions(context.Background(), s.worker.ID, TriggerOptions{})
	if err != nil {
		t.Fatalf("TriggerWithOptions: %v", err)
	}
	if !res.Created || len(res.CreatedRuns) != 1 {
		t.Fatalf("trigger result = %+v", res)
	}
	return res.CreatedRuns[0]
}

func (s lifecycleEngine) run(t *testing.T, id string) domain.ReviewRun {
	t.Helper()
	run, ok, err := s.store.GetReviewRun(context.Background(), id)
	if err != nil || !ok {
		t.Fatalf("get run %s: ok=%v err=%v", id, ok, err)
	}
	return run
}

func (s lifecycleEngine) review(t *testing.T) domain.Review {
	t.Helper()
	review, ok, err := s.store.GetReviewBySessionAndHarness(context.Background(), s.worker.ID, domain.ReviewerClaudeCode)
	if err != nil || !ok {
		t.Fatalf("get review: ok=%v err=%v", ok, err)
	}
	return review
}

// observe feeds a reviewer hook signal through the same path the daemon's
// activity endpoint uses.
func (s lifecycleEngine) observe(t *testing.T, launchID string, state domain.ActivityState, event string) {
	t.Helper()
	review := s.review(t)
	if _, err := s.store.UpdateReviewActivity(context.Background(), review.ID, state, "", launchID); err != nil {
		t.Fatalf("UpdateReviewActivity: %v", err)
	}
	review.ReviewerActivityState = state
	if err := s.ObserveReviewActivity(context.Background(), review, launchID, state, event); err != nil {
		t.Fatalf("ObserveReviewActivity: %v", err)
	}
}

func wantRun(t *testing.T, run domain.ReviewRun, status domain.ReviewRunStatus, reason domain.ReviewFailureReason) {
	t.Helper()
	if run.Status != status || run.FailureReason != reason {
		t.Fatalf("run = %s (%q), want %s (%q): %+v", run.Status, run.FailureReason, status, reason, run)
	}
	if status.IsFinal() && run.EndedAt == nil {
		t.Fatalf("final run has no ended_at: %+v", run)
	}
}

// insertLaunchingRun records a run left launching at the current clock, as a
// trigger call that died mid-launch leaves it.
func (s lifecycleEngine) insertLaunchingRun(t *testing.T, review domain.Review) domain.ReviewRun {
	t.Helper()
	ctx := context.Background()
	run := domain.ReviewRun{ID: "run-launching", ReviewID: review.ID, SessionID: s.worker.ID, Harness: review.Harness, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunQueued, CreatedAt: *s.now}
	if err := s.store.InsertReviewRun(ctx, run); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	at := *s.now
	if ok, err := s.store.TransitionReviewRun(ctx, run.ID, []domain.ReviewRunStatus{domain.ReviewRunQueued}, domain.ReviewRunLaunching, domain.ReviewRunPatch{LaunchID: review.ReviewerLaunchID, LaunchingAt: &at}); err != nil || !ok {
		t.Fatalf("mark launching: ok=%v err=%v", ok, err)
	}
	return s.run(t, run.ID)
}

// A failed or unavailable probe is unknown, not dead: only max_duration
// bounds such a run.
func TestRunLifecycleNeverFailsARunOnAProbeError(t *testing.T) {
	launcher := &fakeLauncher{handle: "review-mer-1"}
	s := newLifecycleEngine(t, launcher)
	run := s.trigger(t)
	launcher.spawned = false
	launcher.aliveErr = errors.New("runtime probe unavailable")
	s.wait(t, DefaultRunLifecycleConfig().MaxDuration-time.Second)
	wantRun(t, s.run(t, run.ID), domain.ReviewRunRunning, "")
	s.wait(t, time.Second)
	wantRun(t, s.run(t, run.ID), domain.ReviewRunFailed, domain.ReviewFailureTimedOut)
}

// §8.3 (#5948): the reaper's boot pass keeps a reviewer whose exact launch is
// still alive; every other active run fails and its orphaned reviewer is
// destroyed. A run that never reached a reviewer always fails.
func TestReaperBootPassKeepsReadoptableReviewersAndReapsTheRest(t *testing.T) {
	t.Run("live reviewer kept", func(t *testing.T) {
		launcher := &fakeLauncher{handle: "review-mer-1"}
		s := newLifecycleEngine(t, launcher)
		run := s.trigger(t)
		s.restart(t, launcher, RunLifecycleConfig{})
		wantRun(t, s.run(t, run.ID), domain.ReviewRunRunning, "")
		if launcher.destroyed {
			t.Fatal("a re-adoptable reviewer was destroyed")
		}
	})
	t.Run("launch interrupted by the restart", func(t *testing.T) {
		launcher := &fakeLauncher{handle: "review-mer-1", alive: true, killOnDestroy: true}
		s := newLifecycleEngine(t, launcher)
		review, err := s.upsertReview(context.Background(), s.worker, domain.ReviewerClaudeCode, "review-mer-1", "", "launch-1", "", domain.ActivityActive, *s.now)
		if err != nil {
			t.Fatal(err)
		}
		run := s.insertLaunchingRun(t, review)
		s.restart(t, launcher, RunLifecycleConfig{})
		wantRun(t, s.run(t, run.ID), domain.ReviewRunFailed, domain.ReviewFailureDaemonRestarted)
	})
}

// The reaper probes a reviewer only while it serves an in-progress run: once
// the run ends, a pass lists nothing and probes nothing.
func TestReaperObservesReviewersOnlyDuringAReview(t *testing.T) {
	launcher := &fakeLauncher{handle: "review-mer-1"}
	s := newLifecycleEngine(t, launcher)
	run := s.trigger(t)

	launcher.aliveChecked = false
	s.pass(t)
	if !launcher.aliveChecked {
		t.Fatal("reaper did not probe the reviewer of an in-progress run")
	}
	if ok, err := s.store.TransitionReviewRun(context.Background(), run.ID, []domain.ReviewRunStatus{domain.ReviewRunRunning}, domain.ReviewRunCompleted, domain.ReviewRunPatch{Verdict: domain.VerdictApproved}); err != nil || !ok {
		t.Fatalf("submit: ok=%v err=%v", ok, err)
	}
	targets, err := s.ListObservableReviewers(context.Background())
	if err != nil || len(targets) != 0 {
		t.Fatalf("observable reviewers after the review ended = %+v err=%v", targets, err)
	}
	launcher.aliveChecked = false
	s.pass(t)
	if launcher.aliveChecked {
		t.Fatal("reaper probed a reviewer with no review in progress")
	}
}

// Time the daemon did not observe (the machine slept) never counts against a
// run's limits; time it did observe does.
func TestSleepGapIsNotCountedAgainstARun(t *testing.T) {
	cfg := RunLifecycleConfig{MaxDuration: 2 * time.Minute, SuspendGap: 30 * time.Second}
	launcher := &fakeLauncher{handle: "review-mer-1"}
	s := newLifecycleEngineWith(t, launcher, cfg)
	run := s.trigger(t)

	s.wait(t, time.Minute)
	s.advance(3 * time.Hour) // the laptop sleeps
	s.pass(t)
	wantRun(t, s.run(t, run.ID), domain.ReviewRunRunning, "")
	s.wait(t, time.Minute-reaper.DefaultTickInterval)
	wantRun(t, s.run(t, run.ID), domain.ReviewRunRunning, "")
	s.wait(t, reaper.DefaultTickInterval)
	wantRun(t, s.run(t, run.ID), domain.ReviewRunFailed, domain.ReviewFailureTimedOut)
}

// Repro tests for the row-1 issues: each drives the scenario that used to
// leave a run "running" forever (or "cancelled" while the reviewer kept
// working) and checks the run now reaches a final state on its own.
func TestRowOneReviewRunsAlwaysReachAFinalState(t *testing.T) {
	cfg := DefaultRunLifecycleConfig()
	for _, tc := range []struct {
		issue, name, want string
		run               func(t *testing.T) string
	}{
		{"#7718", "reviewer never starts working", "failed (never_started)", func(t *testing.T) string {
			launcher := &fakeLauncher{handle: "review-mer-1", reportsActivity: true}
			s := newLifecycleEngine(t, launcher)
			run := s.trigger(t)
			s.wait(t, cfg.FirstActivityWindow)
			return describeRun(s.run(t, run.ID))
		}},
		{"#6642", "reviewer exits right after launch (no List poll)", "failed (process_exited)", func(t *testing.T) string {
			launcher := &fakeLauncher{handle: "review-mer-1"}
			s := newLifecycleEngine(t, launcher)
			run := s.trigger(t)
			launcher.spawned = false
			s.pass(t)
			return describeRun(s.run(t, run.ID))
		}},
		{"#7739", "reviewer turn ends idle without submit (List polled)", "failed (turn_ended_without_submit)", func(t *testing.T) string {
			launcher := &fakeLauncher{handle: "review-mer-1", reportsActivity: true}
			s := newLifecycleEngine(t, launcher)
			run := s.trigger(t)
			launchID := s.run(t, run.ID).LaunchID
			s.observe(t, launchID, domain.ActivityActive, "")
			s.observe(t, launchID, domain.ActivityIdle, "")
			s.advance(cfg.IdleGrace)
			if _, err := s.List(context.Background(), s.worker.ID); err != nil {
				t.Fatal(err)
			}
			return describeRun(s.run(t, run.ID))
		}},
		{"#5948", "daemon restarts while an orphaned reviewer is alive", "failed (daemon_restarted) (orphan destroyed=true)", func(t *testing.T) string {
			s := newLifecycleEngine(t, &fakeLauncher{handle: "review-mer-1"})
			run := s.trigger(t)
			after := &fakeLauncher{handle: "review-mer-1"}
			s.restart(t, after, RunLifecycleConfig{})
			return fmt.Sprintf("%s (orphan destroyed=%v)", describeRun(s.run(t, run.ID)), after.destroyed)
		}},
		{"#4850", "cancel while the reviewer ignores the interrupt", "cancelling -> cancelled (reviewer process still alive=false, force killed=true)", func(t *testing.T) string {
			launcher := &fakeLauncher{handle: "review-mer-1", killOnDestroy: true}
			s := newLifecycleEngine(t, launcher)
			run := s.trigger(t)
			if _, err := s.Cancel(context.Background(), s.worker.ID); err != nil {
				t.Fatal(err)
			}
			afterCancel := s.run(t, run.ID).Status
			s.wait(t, cfg.CancelTimeout)
			alive, _ := launcher.Alive(context.Background(), "review-mer-1", "")
			return fmt.Sprintf("%s -> %s (reviewer process still alive=%v, force killed=%v)", afterCancel, describeRun(s.run(t, run.ID)), alive, launcher.destroyed)
		}},
	} {
		t.Run(tc.issue, func(t *testing.T) {
			got := tc.run(t)
			t.Logf("AFTER %s %-55s -> %s", tc.issue, tc.name, got)
			if got != tc.want {
				t.Fatalf("%s: got %q, want %q", tc.issue, got, tc.want)
			}
		})
	}
}

func TestReaperFailsRunningReviewAfterSupervisorExitDuringLaunch(t *testing.T) {
	launcher := &fakeLauncher{handle: "review-mer-1"}
	s := newLifecycleEngine(t, launcher)
	launcher.onSpawn = func(spec LaunchSpec) {
		s.observe(t, spec.LaunchID, domain.ActivityExited, "process-exited")
		s.advance(time.Second)
	}

	run := s.trigger(t)
	wantRun(t, s.run(t, run.ID), domain.ReviewRunRunning, "")
	if state := s.review(t).ReviewerActivityState; state != domain.ActivityExited {
		t.Fatalf("reviewer activity = %q, want exited", state)
	}

	launcher.aliveErr = errors.New("runtime probe unavailable")
	s.pass(t)
	wantRun(t, s.run(t, run.ID), domain.ReviewRunFailed, domain.ReviewFailureProcessExited)
}

func describeRun(run domain.ReviewRun) string {
	if !run.Status.IsFinal() {
		return string(run.Status) + " (NOT FINAL)"
	}
	if run.FailureReason != "" {
		return fmt.Sprintf("%s (%s)", run.Status, run.FailureReason)
	}
	return string(run.Status)
}

// --- review feedback on PR #8353 ---

// The boot pass settles only what a previous daemon left. A run a trigger in
// this daemon created before the boot pass reached its worker is left to the
// normal rules, even when the boot rules would reject it: its reviewer is not
// reaped and the run is never recorded as daemon_restarted.
func TestBootPassLeavesARunATriggerRacedInAlone(t *testing.T) {
	launcher := &fakeLauncher{handle: "review-mer-1"}
	s := newLifecycleEngine(t, launcher)
	s.restartBeforeBoot(t, launcher, RunLifecycleConfig{})
	s.advance(time.Second)
	run := s.trigger(t)      // the trigger wins the worker lock before the boot pass
	launcher.spawned = false // its reviewer looks gone when the boot pass probes
	launcher.destroyed = false
	s.pass(t) // boot pass
	wantRun(t, s.run(t, run.ID), domain.ReviewRunRunning, "")
	if launcher.destroyed {
		t.Fatalf("the boot pass reaped a reviewer this daemon launched: %+v", launcher)
	}
	s.pass(t) // the normal rules settle it
	wantRun(t, s.run(t, run.ID), domain.ReviewRunFailed, domain.ReviewFailureProcessExited)
}

// --- second round of review feedback on PR #8353 ---

// The boot pass never waits on a worker lock: a trigger hung in Spawn must not
// stall startup reconciliation, the reaper loop, or anyone's launch timeout.
// The hung worker's previous-daemon runs stay reserved and are settled by a
// later pass once the lock frees.
func TestBootPassDoesNotBlockBehindAHungTrigger(t *testing.T) {
	launcher := &fakeLauncher{handle: "review-mer-1", alive: true}
	s := newLifecycleEngine(t, launcher)
	review, err := s.upsertReview(context.Background(), s.worker, domain.ReviewerClaudeCode, "review-mer-1", "", "launch-1", "", domain.ActivityActive, *s.now)
	if err != nil {
		t.Fatal(err)
	}
	leftover := s.insertLaunchingRun(t, review)
	s.advance(10 * time.Minute)
	after := &fakeLauncher{handle: "review-mer-1", alive: true, killOnDestroy: true}
	s.restartBeforeBoot(t, after, RunLifecycleConfig{})
	s.advance(time.Second)

	started, unblock := make(chan struct{}), make(chan struct{})
	var startOnce sync.Once
	after.unblockSpawn = unblock
	after.onSpawn = func(LaunchSpec) { startOnce.Do(func() { close(started) }) }
	done := make(chan TriggerResult, 1)
	go func() {
		res, err := s.TriggerWithOptions(context.Background(), s.worker.ID, TriggerOptions{Harness: domain.ReviewerCodex})
		if err != nil || !res.Created {
			t.Errorf("trigger did not launch: %+v err=%v", res, err)
			startOnce.Do(func() { close(started) })
		}
		done <- res
	}()
	<-started
	if t.Failed() {
		t.FailNow()
	}

	booted := make(chan error, 1)
	go func() { booted <- s.reaper.Tick(context.Background()) }()
	select {
	case err := <-booted:
		if err != nil {
			t.Fatalf("boot pass: %v", err)
		}
	case <-time.After(5 * time.Second):
		close(unblock)
		t.Fatal("the boot pass blocked behind the hung trigger")
	}
	wantRun(t, s.run(t, leftover.ID), domain.ReviewRunLaunching, "")

	// The hung launch is this daemon's and still times out.
	runs, err := s.store.ListActiveReviewRunsBySession(context.Background(), s.worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	var hung domain.ReviewRun
	for _, run := range runs {
		if run.ID != leftover.ID {
			hung = run
		}
	}
	s.wait(t, DefaultRunLifecycleConfig().LaunchTimeout)
	wantRun(t, s.run(t, hung.ID), domain.ReviewRunFailed, domain.ReviewFailureNeverStarted)
	wantRun(t, s.run(t, leftover.ID), domain.ReviewRunLaunching, "")

	close(unblock)
	<-done
	s.pass(t)
	wantRun(t, s.run(t, leftover.ID), domain.ReviewRunFailed, domain.ReviewFailureDaemonRestarted)
}

// A reviewer whose current launch serves a run this daemon created is not an
// orphan, even when an older run on its previous launch is failed at boot.
func TestBootPassKeepsAReviewerServingThisDaemonsRun(t *testing.T) {
	launcher := &fakeLauncher{handle: "review-mer-1", alive: true}
	s := newLifecycleEngine(t, launcher)
	ctx := context.Background()
	review, err := s.upsertReview(ctx, s.worker, domain.ReviewerClaudeCode, "review-mer-1", "", "launch-1", "", domain.ActivityActive, *s.now)
	if err != nil {
		t.Fatal(err)
	}
	old := domain.ReviewRun{ID: "run-old", ReviewID: review.ID, SessionID: s.worker.ID, Harness: review.Harness, PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", Status: domain.ReviewRunRunning, CreatedAt: *s.now}
	if err := s.store.InsertReviewRun(ctx, old); err != nil {
		t.Fatal(err)
	}
	after := &fakeLauncher{handle: "review-mer-1", alive: true, killOnDestroy: true}
	s.restartBeforeBoot(t, after, RunLifecycleConfig{})
	s.advance(time.Second)
	// This daemon replaces the reviewer (launch-2) for another PR.
	if _, err := s.upsertReview(ctx, s.worker, domain.ReviewerClaudeCode, "review-mer-1", "", "launch-2", "", domain.ActivityActive, *s.now); err != nil {
		t.Fatal(err)
	}
	current := domain.ReviewRun{ID: "run-current", ReviewID: review.ID, SessionID: s.worker.ID, Harness: review.Harness, PRURL: "https://github.com/o/r/pull/2", TargetSHA: "sha2", Status: domain.ReviewRunRunning, CreatedAt: *s.now}
	if err := s.store.InsertReviewRun(ctx, current); err != nil {
		t.Fatal(err)
	}
	s.pass(t) // boot pass
	wantRun(t, s.run(t, old.ID), domain.ReviewRunFailed, domain.ReviewFailureDaemonRestarted)
	wantRun(t, s.run(t, current.ID), domain.ReviewRunRunning, "")
	if after.destroyed {
		t.Fatal("the boot pass destroyed the reviewer serving this daemon's run")
	}
}

// failingForceStopLauncher's force-stop is unconfirmed until survive is false,
// like a captured agent that cannot be killed yet.
type failingForceStopLauncher struct {
	*fakeLauncher
	survive bool
	calls   int
}

type accountTestReviewer struct{ *Engine }

type accountTestProvider struct{ ports.AgentAccountProviderCLI }

func (accountTestProvider) Provider() domain.AgentAccountProvider {
	return domain.AgentAccountProviderClaude
}

func (r accountTestReviewer) TerminateReviewer(ctx context.Context, id domain.SessionID, reason string) error {
	_, err := r.Engine.TerminateReviewer(ctx, id, reason)
	return err
}

func (r accountTestReviewer) RestoreReviewer(ctx context.Context, id domain.SessionID) error {
	_, err := r.Engine.RestoreReviewer(ctx, id)
	return err
}

func (f *failingForceStopLauncher) ForceStop(context.Context, string) (bool, error) {
	f.calls++
	// The runtime was torn down even if one of its captured children survived.
	f.alive, f.spawned, f.restored = false, false, false
	if f.survive {
		return false, errors.New("reviewer processes still alive after force-stop: [44493]")
	}
	return true, nil
}

// An unconfirmed force-kill after a cancel ends the run cancel_unconfirmed,
// but the reviewer is still retried on later passes until its death is
// confirmed; only then is its handle released.
func TestUnconfirmedCancelKillIsRetriedUntilConfirmed(t *testing.T) {
	launcher := &failingForceStopLauncher{fakeLauncher: &fakeLauncher{handle: "review-mer-1"}, survive: true}
	s := newLifecycleEngine(t, launcher.fakeLauncher)
	s.restart(t, launcher.fakeLauncher, RunLifecycleConfig{})
	s.launcher = launcher
	run := s.trigger(t)
	ctx := t.Context()
	root := t.TempDir()
	account := domain.AgentAccount{ID: "reviewer-profile", Provider: domain.AgentAccountProviderClaude, Home: root, CreatedAt: *s.now}
	if err := s.store.CreateAgentAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	review := s.review(t)
	if err := s.store.BindReviewerAgentAccount(ctx, review.ID, domain.ResolvedAgentAccount{
		AccountID: account.ID, Provider: account.Provider, Source: domain.AgentAccountSourceRole,
	}, *s.now); err != nil {
		t.Fatal(err)
	}
	manager := sessionmanager.New(sessionmanager.Deps{Store: s.store})
	manager.SetReviewerTerminator(accountTestReviewer{s.Engine})
	accounts := agentaccounts.New(s.store, []ports.AgentAccountProviderCLI{accountTestProvider{}}, root, nil, nil)
	accounts.SetUsageOwners(manager.AccountUsageOwners)
	if _, err := s.Cancel(ctx, s.worker.ID); err != nil {
		t.Fatal(err)
	}
	// A failed force-stop is reported as a reaper error, so step the passes
	// by hand rather than through wait, which treats any error as fatal.
	tick := func() { _ = s.reaper.Tick(context.Background()) }
	for elapsed := time.Duration(0); elapsed < DefaultRunLifecycleConfig().CancelTimeout; elapsed += reaper.DefaultTickInterval {
		s.advance(reaper.DefaultTickInterval)
		tick()
	}
	wantRun(t, s.run(t, run.ID), domain.ReviewRunFailed, domain.ReviewFailureCancelUnconfirmed)
	if s.review(t).ReviewerHandleID == "" {
		t.Fatal("handle released while the reviewer may still be alive")
	}
	owners, err := accounts.UsageOwners(ctx, account.ID)
	if err != nil || len(owners) != 1 || owners[0].ReviewID != review.ID || !owners[0].Blocking {
		t.Fatalf("account owner before stop confirmation = %+v, err = %v", owners, err)
	}
	if runtime.GOOS == "linux" {
		if err := accounts.Remove(ctx, account.ID); !errors.Is(err, ports.ErrAgentAccountInUse) {
			t.Fatalf("remove during unconfirmed stop = %v, want account in use", err)
		}
	}
	if open, err := s.store.GetOpenReviewerAccountUse(ctx, account.ID); err != nil || open == nil || open.ReviewID != review.ID {
		t.Fatalf("open reviewer account use = %+v, err = %v", open, err)
	}
	before := launcher.calls
	tick()
	if launcher.calls <= before {
		t.Fatal("the unconfirmed kill was not retried")
	}
	launcher.survive = false
	s.pass(t)
	if s.review(t).ReviewerHandleID != "" || len(s.pendingStops()) != 0 {
		t.Fatalf("confirmed retry did not release the reviewer: handle=%q stops=%+v", s.review(t).ReviewerHandleID, s.pendingStops())
	}
	if owners, err := accounts.UsageOwners(ctx, account.ID); err != nil || len(owners) != 1 || owners[0].Blocking {
		t.Fatalf("account owner after stop confirmation = %+v, err = %v", owners, err)
	}
	if open, err := s.store.GetOpenReviewerAccountUse(ctx, account.ID); err != nil || open != nil {
		t.Fatalf("open reviewer account use after stop confirmation = %+v, err = %v", open, err)
	}
}

type launchCASBarrier struct {
	*sqlite.Store
	reached chan struct{}
	resume  chan struct{}
}

func (s launchCASBarrier) TransitionReviewRun(ctx context.Context, id string, from []domain.ReviewRunStatus, to domain.ReviewRunStatus, patch domain.ReviewRunPatch) (bool, error) {
	if len(from) == 1 && from[0] == domain.ReviewRunQueued && to == domain.ReviewRunLaunching {
		close(s.reached)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	return s.Store.TransitionReviewRun(ctx, id, from, to, patch)
}

func TestCancelBeforeLaunchCASDoesNotDispatch(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse=%v", reuse), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			launcher := &fakeLauncher{handle: "review-mer-1", agentSessionID: "native-1"}
			s := newLifecycleEngine(t, launcher)
			if reuse {
				first := s.trigger(t)
				if moved, err := s.store.TransitionReviewRun(ctx, first.ID, []domain.ReviewRunStatus{domain.ReviewRunRunning}, domain.ReviewRunCompleted, domain.ReviewRunPatch{Verdict: domain.VerdictApproved}); err != nil || !moved {
					t.Fatalf("finish first run: moved=%v, err=%v", moved, err)
				}
				s.prs = prAt("sha2")
			}
			spawns := launcher.spawnCount
			barrier := launchCASBarrier{Store: s.store, reached: make(chan struct{}), resume: make(chan struct{})}
			s.Engine.store = barrier
			type outcome struct {
				result TriggerResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				result, err := s.TriggerWithOptions(ctx, s.worker.ID, TriggerOptions{})
				done <- outcome{result, err}
			}()
			select {
			case <-barrier.reached:
			case early := <-done:
				t.Fatalf("trigger returned before queued→launching CAS: %+v", early)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			cancelled, err := s.Cancel(ctx, s.worker.ID)
			close(barrier.resume)
			if err != nil || len(cancelled.CancelledRuns) != 1 || cancelled.CancelledRuns[0].Status != domain.ReviewRunCancelled {
				t.Fatalf("cancel before dispatch = %+v, err = %v", cancelled, err)
			}
			select {
			case got := <-done:
				if got.err != nil || got.result.Created || len(got.result.CreatedRuns) != 0 {
					t.Fatalf("trigger after cancellation = %+v, err = %v", got.result, got.err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if launcher.spawnCount != spawns || launcher.notified {
				t.Fatalf("a cancelled queued run dispatched: spawns=%d (was %d), notify=%v", launcher.spawnCount, spawns, launcher.notified)
			}
			wantRun(t, s.run(t, cancelled.CancelledRuns[0].ID), domain.ReviewRunCancelled, "")
		})
	}
}

type preflightBarrierLauncher struct {
	*fakeLauncher
	reached chan struct{}
	resume  chan struct{}
}

func (l preflightBarrierLauncher) Preflight(ctx context.Context, _ domain.ReviewerHarness, _ string, _ ...domain.ReviewerInterfaceMode) error {
	close(l.reached)
	select {
	case <-l.resume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestCancelDuringPreflightDoesNotDispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	l := preflightBarrierLauncher{fakeLauncher: &fakeLauncher{handle: "review-mer-1"}, reached: make(chan struct{}), resume: make(chan struct{})}
	s := newLifecycleEngine(t, l.fakeLauncher)
	s.launcher = l
	type outcome struct {
		result TriggerResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := s.TriggerWithOptions(ctx, s.worker.ID, TriggerOptions{})
		done <- outcome{result, err}
	}()
	select {
	case <-l.reached:
	case early := <-done:
		t.Fatalf("trigger returned before preflight: %+v", early)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	active, err := s.store.ListActiveReviewRunsBySession(ctx, s.worker.ID)
	if err != nil || len(active) != 1 || active[0].Status != domain.ReviewRunLaunching || s.review(t).ReviewerHandleID != "" {
		t.Fatalf("at preflight, active=%+v err=%v", active, err)
	}
	request, err := s.Cancel(ctx, s.worker.ID)
	if err != nil || len(request.CancelledRuns) != 1 || request.CancelledRuns[0].Status != domain.ReviewRunCancelling {
		t.Errorf("cancel during preflight = %+v, err = %v, want cancelling", request, err)
	}
	close(l.resume)
	select {
	case got := <-done:
		if got.err != nil || got.result.Created || len(got.result.CreatedRuns) != 0 {
			t.Errorf("trigger after cancellation = %+v, err = %v", got.result, got.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if l.spawnCount != 0 || l.notified {
		t.Errorf("cancelled launch dispatched: spawns=%d, notify=%v", l.spawnCount, l.notified)
	}
	wantRun(t, s.run(t, active[0].ID), domain.ReviewRunCancelled, "")
}

func TestCancelDuringSpawnWaitsForStopConfirmation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	started, resume := make(chan struct{}), make(chan struct{})
	l := &fakeLauncher{handle: "review-mer-1", spawnStarted: started, unblockSpawn: resume}
	s := newLifecycleEngine(t, l)
	done := make(chan error, 1)
	go func() {
		_, err := s.TriggerWithOptions(ctx, s.worker.ID, TriggerOptions{})
		done <- err
	}()
	select {
	case <-started:
	case early := <-done:
		t.Fatalf("trigger returned before spawn: %v", early)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	request, err := s.Cancel(ctx, s.worker.ID)
	close(resume)
	if err != nil || len(request.CancelledRuns) != 1 || request.CancelledRuns[0].Status != domain.ReviewRunCancelling {
		t.Fatalf("cancel during spawn = %+v, err = %v, want cancelling", request, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("trigger: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !l.cancelled || l.cancelledHandle != l.handle {
		t.Fatalf("late reviewer was not interrupted: handle = %q", l.cancelledHandle)
	}
	id := request.CancelledRuns[0].ID
	s.pass(t)
	wantRun(t, s.run(t, id), domain.ReviewRunCancelling, "")
	l.spawned = false
	s.pass(t)
	wantRun(t, s.run(t, id), domain.ReviewRunCancelled, "")
}

type dispatchReadBarrier struct {
	*sqlite.Store
	reads   atomic.Int32
	pauseAt int32
	reached chan struct{}
	resume  chan struct{}
}

func (s *dispatchReadBarrier) GetReviewRun(ctx context.Context, id string) (domain.ReviewRun, bool, error) {
	run, found, err := s.Store.GetReviewRun(ctx, id)
	if err == nil && found && run.Status == domain.ReviewRunLaunching && s.reads.Add(1) == s.pauseAt {
		close(s.reached)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return run, false, ctx.Err()
		}
	}
	return run, found, err
}

func TestCancelAfterLastDispatchReadPreventsSpawnAndNotify(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse=%v", reuse), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			launcher := &fakeLauncher{handle: "review-mer-1", agentSessionID: "native-1"}
			s := newLifecycleEngine(t, launcher)
			var read int32 = 2 // A fresh launch also checks its passes after Preflight.
			if reuse {
				first := s.trigger(t)
				if moved, err := s.store.TransitionReviewRun(ctx, first.ID, []domain.ReviewRunStatus{domain.ReviewRunRunning}, domain.ReviewRunCompleted, domain.ReviewRunPatch{Verdict: domain.VerdictApproved}); err != nil || !moved {
					t.Fatalf("finish first run: moved=%v err=%v", moved, err)
				}
				s.prs = prAt("sha2")
				read = 1
			}
			spawns := launcher.spawnCount
			barrier := &dispatchReadBarrier{Store: s.store, pauseAt: read, reached: make(chan struct{}), resume: make(chan struct{})}
			s.Engine.store = barrier
			type outcome struct {
				result TriggerResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				result, err := s.TriggerWithOptions(ctx, s.worker.ID, TriggerOptions{})
				done <- outcome{result, err}
			}()
			select {
			case <-barrier.reached:
			case early := <-done:
				t.Fatalf("trigger returned before the last launching read: %+v", early)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			request, err := s.Cancel(ctx, s.worker.ID)
			close(barrier.resume)
			if err != nil || len(request.CancelledRuns) != 1 {
				t.Fatalf("cancel while the dispatch read is paused: %+v (%v)", request, err)
			}
			select {
			case got := <-done:
				if got.err != nil || got.result.Created {
					t.Fatalf("trigger dispatched after cancellation: %+v (%v)", got.result, got.err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if launcher.spawnCount != spawns || launcher.notified {
				t.Fatalf("cancelled work reached the launcher: spawns=%d (prior %d) notify=%v", launcher.spawnCount, spawns, launcher.notified)
			}
			wantRun(t, s.run(t, request.CancelledRuns[0].ID), domain.ReviewRunCancelled, "")
		})
	}
}
