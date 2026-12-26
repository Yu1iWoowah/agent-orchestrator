package store

import (
	"context"
	"database/sql"
	"fmt"
	"iter"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

var _ ports.AgentAccountStore = (*Store)(nil)

// ListAgentAccounts returns the saved accounts; the device accounts are implicit.
func (s *Store) ListAgentAccounts(ctx context.Context) ([]domain.AgentAccount, error) {
	rows, err := s.qr.ListAgentAccounts(ctx)
	if err != nil {
		return nil, errors.Errorf("list agent accounts: %w", err)
	}
	out := make([]domain.AgentAccount, 0, len(rows))
	for _, row := range rows {
		out = append(out, domain.AgentAccount{
			ID: row.ID, Provider: domain.AgentAccountProvider(row.Provider), Home: row.Home,
			Email: row.Email, Plan: row.Plan, CreatedAt: row.CreatedAt, Kind: domain.AgentAccountKind(row.Kind), KeyHint: row.KeyHint, ProfileKind: domain.AgentAccountProfileKind(row.ProfileKind),
			Label: row.Label, Color: row.Color.String, LifecycleOperationID: row.LifecycleOperationID, DisabledAt: nullTimeToTimePtr(row.DisabledAt), RetiredAt: nullTimeToTimePtr(row.RetiredAt),
		})
	}
	return out, nil
}

// CreateAgentAccount saves a signed-in account folder.
func (s *Store) CreateAgentAccount(ctx context.Context, a domain.AgentAccount) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if a.ProfileKind == "" {
		a.ProfileKind = domain.AgentAccountProfileExternal
	}
	if err := s.qw.CreateAgentAccount(ctx, gen.CreateAgentAccountParams{
		ID: a.ID, Provider: string(a.Provider), Home: a.Home, Email: a.Email, Plan: a.Plan, CreatedAt: a.CreatedAt.UTC(), ProfileKind: string(a.ProfileKind), Label: a.Label, DisabledAt: timePtrToNullTime(a.DisabledAt), RetiredAt: timePtrToNullTime(a.RetiredAt),
	}); err != nil {
		return errors.Errorf("create agent account %s: %w", a.ID, err)
	}
	return nil
}

func nullColor(color string) sql.NullString {
	return sql.NullString{String: color, Valid: color != ""}
}

// UpdateAgentAccountIdentity sets an account's name (its label) and color; an
// empty color stores NULL.
func (s *Store) UpdateAgentAccountIdentity(ctx context.Context, id, name, color string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.UpdateAgentAccountIdentity(ctx, gen.UpdateAgentAccountIdentityParams{Label: name, Color: nullColor(color), ID: id})
	if err != nil {
		return errors.Errorf("update agent account %s identity: %w", id, err)
	}
	if n == 0 {
		return ports.ErrAgentAccountUnknown
	}
	return nil
}

// UpdateAgentAccountKeyHint saves an API key account's new key hint.
func (s *Store) UpdateAgentAccountKeyHint(ctx context.Context, id, hint string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	n, err := s.qw.UpdateAgentAccountKeyHint(ctx, gen.UpdateAgentAccountKeyHintParams{KeyHint: hint, ID: id})
	if err != nil {
		return fmt.Errorf("update agent account %s key hint: %w", id, err)
	}
	if n == 0 {
		return ports.ErrAgentAccountUnknown
	}
	return nil
}

// ListDeviceAgentAccountIdentities returns the saved name and color of each
// "This computer" account, by account id.
func (s *Store) ListDeviceAgentAccountIdentities(ctx context.Context) (map[string]domain.AgentAccountLabel, error) {
	rows, err := s.qr.ListDeviceAgentAccountIdentities(ctx)
	if err != nil {
		return nil, errors.Errorf("list device agent account identities: %w", err)
	}
	out := make(map[string]domain.AgentAccountLabel, len(rows))
	for _, row := range rows {
		out[row.AccountID] = domain.AgentAccountLabel{Name: row.Name, Color: row.Color.String}
	}
	return out, nil
}

// SetDeviceAgentAccountIdentity saves a "This computer" account's name and
// color; an empty color stores NULL.
func (s *Store) SetDeviceAgentAccountIdentity(ctx context.Context, id, name, color string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.SetDeviceAgentAccountIdentity(ctx, gen.SetDeviceAgentAccountIdentityParams{AccountID: id, Name: name, Color: nullColor(color)}); err != nil {
		return errors.Errorf("set device agent account %s identity: %w", id, err)
	}
	return nil
}

// DeleteAgentAccount retains a tombstone and clears its default. Session
// bindings and account metadata remain available for historical attribution.
func (s *Store) DeleteAgentAccount(ctx context.Context, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.inTx(ctx, "delete agent account", func(q *gen.Queries) error {
		if err := q.DeleteAgentAccountDefaultFor(ctx, id); err != nil {
			return err
		}
		return q.DeleteAgentAccount(ctx, id)
	})
}

// GetAgentAccountDefault returns the account new sessions of the provider use.
func (s *Store) GetAgentAccountDefault(ctx context.Context, p domain.AgentAccountProvider) (string, bool, error) {
	id, err := s.qr.GetAgentAccountDefault(ctx, string(p))
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, errors.Errorf("read %s account default: %w", p, err)
	}
	return id, true, nil
}

// SetAgentAccountDefault makes accountID the provider's account for new sessions.
func (s *Store) SetAgentAccountDefault(ctx context.Context, p domain.AgentAccountProvider, accountID string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := s.qw.SetAgentAccountDefault(ctx, gen.SetAgentAccountDefaultParams{Provider: string(p), AccountID: accountID}); err != nil {
		return errors.Errorf("set %s account default: %w", p, err)
	}
	return nil
}

// BindSessionAgentAccount records the account a session uses from at on.
func (s *Store) BindSessionAgentAccount(ctx context.Context, id domain.SessionID, p domain.AgentAccountProvider, accountID string, at time.Time) error {
	return s.bindSessionAgentAccount(ctx, id, domain.ResolvedAgentAccount{AccountID: accountID, Provider: p, Source: domain.AgentAccountSourceExplicit}, at, false)
}

// BindSessionAgentAccountWithSource preserves the initial resolution source and
// makes repeated execution bindings idempotent. Changed choices are strictly
// ordered even when the wall clock is frozen or moves backwards.
func (s *Store) BindSessionAgentAccountWithSource(ctx context.Context, id domain.SessionID, selected domain.ResolvedAgentAccount, at time.Time) error {
	return s.bindSessionAgentAccount(ctx, id, selected, at, true)
}

func insertFirstSwitchAccount(ctx context.Context, q *gen.Queries, rec domain.SessionRecord, selected domain.ResolvedAgentAccount, at time.Time) error {
	provider, supported := domain.AgentAccountProviderFor(rec.Harness)
	if !supported || provider != selected.Provider || selected.AccountID == "" {
		return ports.ErrAgentAccountProviderMismatch
	}
	_, err := q.GetSessionAgentAccountBinding(ctx, gen.GetSessionAgentAccountBindingParams{SessionID: string(rec.ID), Provider: string(provider)})
	if err == nil {
		return ports.ErrAgentAccountChanged
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return q.BindSessionAgentAccount(ctx, gen.BindSessionAgentAccountParams{
		SessionID: string(rec.ID), Provider: string(provider), AccountID: selected.AccountID,
		BoundAt: at.UTC(), ResolutionSource: string(selected.Source),
	})
}

// Historical receipts retain their source timestamps; live execution choices
// must become the latest binding before any native probe or launch can run.
func (s *Store) bindSessionAgentAccount(ctx context.Context, id domain.SessionID, selected domain.ResolvedAgentAccount, at time.Time, live bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.inTx(ctx, "bind session account", func(q *gen.Queries) error {
		previous, previousErr := q.GetSessionAgentAccountBinding(ctx, gen.GetSessionAgentAccountBindingParams{SessionID: string(id), Provider: string(selected.Provider)})
		if previousErr != nil && !errors.Is(previousErr, sql.ErrNoRows) {
			return previousErr
		}
		if previousErr == nil {
			if previous.AccountID == selected.AccountID {
				return nil
			}
			if at.Equal(previous.BoundAt) || live && at.Before(previous.BoundAt) {
				at = previous.BoundAt.Add(time.Nanosecond)
			}
		}
		if err := q.BindSessionAgentAccount(ctx, gen.BindSessionAgentAccountParams{SessionID: string(id), Provider: string(selected.Provider), AccountID: selected.AccountID, BoundAt: at.UTC(), ResolutionSource: string(selected.Source)}); err != nil {
			return err
		}
		if errors.Is(previousErr, sql.ErrNoRows) {
			return nil
		}
		current, err := q.GetSessionAgentAccount(ctx, gen.GetSessionAgentAccountParams{SessionID: string(id), Provider: string(selected.Provider)})
		if err != nil {
			return err
		}
		if current == previous.AccountID {
			return nil
		}
		return q.CancelSessionTurnAutoResume(ctx, gen.CancelSessionTurnAutoResumeParams{SessionID: id, Provider: string(selected.Provider)})
	})
}

// GetSessionAgentAccountBinding returns the exact stored selection, not a new
// interpretation of the installation's current defaults.
func (s *Store) GetSessionAgentAccountBinding(ctx context.Context, id domain.SessionID, p domain.AgentAccountProvider) (domain.ResolvedAgentAccount, bool, error) {
	row, err := s.qr.GetSessionAgentAccountBinding(ctx, gen.GetSessionAgentAccountBindingParams{SessionID: string(id), Provider: string(p)})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ResolvedAgentAccount{}, false, nil
	}
	if err != nil {
		return domain.ResolvedAgentAccount{}, false, err
	}
	return domain.ResolvedAgentAccount{AccountID: row.AccountID, Provider: domain.AgentAccountProvider(row.Provider), Source: domain.AgentAccountResolutionSource(row.ResolutionSource)}, true, nil
}

// BindReviewerAgentAccount is immutable for the lifetime of this execution.
// Independent review passes and restored processes all use the first binding.
func (s *Store) BindReviewerAgentAccount(ctx context.Context, id string, selected domain.ResolvedAgentAccount, at time.Time) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.qw.BindReviewerAgentAccount(ctx, gen.BindReviewerAgentAccountParams{ReviewID: id, Provider: string(selected.Provider), AccountID: selected.AccountID, ResolutionSource: string(selected.Source), BoundAt: at.UTC()})
}

// GetReviewerAgentAccount reads an execution's immutable provider choice.
func (s *Store) GetReviewerAgentAccount(ctx context.Context, id string, p domain.AgentAccountProvider) (domain.ResolvedAgentAccount, bool, error) {
	row, err := s.qr.GetReviewerAgentAccount(ctx, gen.GetReviewerAgentAccountParams{ReviewID: id, Provider: string(p)})
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ResolvedAgentAccount{}, false, nil
	}
	if err != nil {
		return domain.ResolvedAgentAccount{}, false, err
	}
	return domain.ResolvedAgentAccount{AccountID: row.AccountID, Provider: domain.AgentAccountProvider(row.Provider), Source: domain.AgentAccountResolutionSource(row.ResolutionSource)}, true, nil
}

// GetSessionAgentAccount returns the account the session uses now for the provider.
func (s *Store) GetSessionAgentAccount(ctx context.Context, id domain.SessionID, p domain.AgentAccountProvider) (string, bool, error) {
	accountID, err := s.qr.GetSessionAgentAccount(ctx, gen.GetSessionAgentAccountParams{SessionID: string(id), Provider: string(p)})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, errors.Errorf("read session %s %s account: %w", id, p, err)
	}
	return accountID, true, nil
}

// AgentAccountUsageSince sums model usage per account, UTC day and model,
// including the spend of sessions deleted since. Callers pass the start of a
// UTC day, so the deleted sessions' day totals line up with the live events.
// An account, day and model may appear twice (live and deleted); callers sum.
func (s *Store) AgentAccountUsageSince(ctx context.Context, since time.Time) ([]domain.AgentAccountUsage, error) {
	since = since.UTC()
	rows, err := s.qr.AgentAccountUsageSince(ctx, gen.AgentAccountUsageSinceParams{Since: sql.NullTime{Time: since, Valid: true}})
	if err != nil {
		return nil, fmt.Errorf("read agent account usage: %w", err)
	}
	deleted, err := s.qr.DeletedSessionAccountUsageSince(ctx, since.Format(time.DateOnly))
	if err != nil {
		return nil, errors.Errorf("read deleted sessions' agent account usage: %w", err)
	}
	out := make([]domain.AgentAccountUsage, 0, len(rows)+len(deleted))
	for _, row := range rows {
		out = append(out, domain.AgentAccountUsage{
			AccountID: row.AccountID, Day: row.Day, Model: row.ModelID,
			InputTokens: row.InputTokens, CachedInputTokens: row.CachedInputTokens, OutputTokens: row.OutputTokens,
			CostNanos: row.EstimatedCostNanos,
		})
	}
	for _, row := range deleted {
		out = append(out, domain.AgentAccountUsage{
			AccountID: row.AccountID, Day: row.Day, Model: row.ModelID,
			InputTokens: row.InputTokens, CachedInputTokens: row.CachedInputTokens, OutputTokens: row.OutputTokens,
			CostNanos: row.EstimatedCostNanos,
		})
	}
	return out, nil
}

// GetOpenReviewerAccountUse includes pending launches whose binding exists but
// whose terminal handle is not committed yet. Never delete their native home.
func (s *Store) GetOpenReviewerAccountUse(ctx context.Context, id string) (*ports.AgentAccountReviewerInUseError, error) {
	row, err := s.qr.GetOpenReviewerAccountUse(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ports.AgentAccountReviewerInUseError{ReviewID: row.ReviewID, SessionID: row.SessionID, Harness: row.Harness}, nil
}

// foldDeletedSessionAccountUsage adds a session's usage, attributed to its
// accounts exactly as AgentAccountUsageSince does, to the deleted-session
// totals. It runs inside the delete's transaction, before the session row (and
// with it the usage events and account bindings) cascades away.
func foldDeletedSessionAccountUsage(ctx context.Context, q *gen.Queries, id domain.SessionID) error {
	rows, err := q.AgentAccountUsageSince(ctx, gen.AgentAccountUsageSinceParams{
		Since: sql.NullTime{Time: time.Time{}, Valid: true}, SessionID: string(id),
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := q.AddDeletedSessionAccountUsage(ctx, gen.AddDeletedSessionAccountUsageParams(row)); err != nil {
			return err
		}
	}
	return nil
}

// RunningAgentAccounts returns the accounts that sessions with a live agent run on.
func (s *Store) RunningAgentAccounts(ctx context.Context) (map[string]bool, error) {
	running := make(map[string]bool)
	for p, harness := range accountProviderHarnesses() {
		ids, err := s.qr.RunningAgentAccounts(ctx, gen.RunningAgentAccountsParams{
			Provider: string(p), Harness: harness, DeviceID: domain.DeviceAgentAccountID(p),
		})
		if err != nil {
			return nil, errors.Errorf("read running %s accounts: %w", p, err)
		}
		for _, id := range ids {
			running[id] = true
		}
	}
	return running, nil
}

// accountProviderHarnesses yields each account provider with the harness it
// signs in. The account queries take the pair as arguments, so this mapping
// is the only one.
func accountProviderHarnesses() iter.Seq2[domain.AgentAccountProvider, domain.AgentHarness] {
	return func(yield func(domain.AgentAccountProvider, domain.AgentHarness) bool) {
		for _, p := range domain.AgentAccountProviders {
			if harness, ok := domain.AgentHarnessFor(p); ok && !yield(p, harness) {
				return
			}
		}
	}
}
