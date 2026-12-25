package ports

import (
	"context"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/errors"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type providerSwitchAccountContextKey struct{}

// WithProviderSwitchAccountPreservation keeps launch environment preparation
// from implicitly binding accounts during a provider switch or its rollback.
func WithProviderSwitchAccountPreservation(ctx context.Context) context.Context {
	return context.WithValue(ctx, providerSwitchAccountContextKey{}, true)
}

// PreservesProviderSwitchAccounts reports whether launch preparation may
// read account bindings but must leave them unchanged.
func PreservesProviderSwitchAccounts(ctx context.Context) bool {
	preserve, _ := ctx.Value(providerSwitchAccountContextKey{}).(bool)
	return preserve
}

// AgentAccountReviewerInUseError identifies a local execution that must stop
// before cleanup. It carries only opaque references, never provider output.
type AgentAccountReviewerInUseError struct {
	ReviewID    string
	SessionName string
	PRURL       string
	SessionID   domain.SessionID
	Harness     domain.ReviewerHarness
}

func (*AgentAccountReviewerInUseError) Error() string { return ErrAgentAccountInUse.Error() }
func (*AgentAccountReviewerInUseError) Unwrap() error { return ErrAgentAccountInUse }

// ErrAgentAccountImportPinned refuses a move of an imported conversation whose
// agent resumes in the import's own folder, which names the login it runs on.
var ErrAgentAccountImportPinned = errors.New("the imported conversation resumes in its own folder, not the account's")

// Agent account errors the API maps to client responses.
var (
	ErrAgentAccountScopeInvalid               = errors.New("account_project_scope_invalid")
	ErrAgentAccountProjectUnknown             = errors.New("account_project_not_found")
	ErrAgentAccountLegacyIdentityConflict     = errors.New("account_legacy_identity_conflict")
	ErrAgentAccountLocalOnly                  = errors.New("account_local_only")
	ErrAgentAccountUnavailableHomeOccupied    = errors.New("account_unavailable_home_occupied")
	ErrAgentAccountCleanupUnconfirmed         = errors.New("account_cleanup_unconfirmed")
	ErrAgentAccountOperationBusy              = errors.New("account_operation_busy")
	ErrAgentAccountCredentialStoreUnsupported = errors.New("account_credential_store_unsupported")

	ErrAgentAccountStorageUnsafe      = errors.New("account_storage_unsafe")
	ErrAgentAccountStorageUnavailable = errors.New("account_storage_unavailable")
	ErrAgentAccountStorageUnsupported = errors.New("account_storage_unsupported")
	ErrAgentAccountUnknown            = errors.New("agent account not found")
	ErrAgentAccountProviderMismatch   = errors.New("the account belongs to another provider")
	ErrAgentAccountSignedOut          = errors.New("the account's config folder is not signed in")
	ErrAgentAccountLoginRevoked       = errors.New("the saved login was revoked by the provider")
	ErrAgentAccountDuplicate          = errors.New("that login is already an account")
	ErrAgentAccountLoginUnknown       = errors.New("agent account sign-in not found")
	ErrAgentAccountDeviceFixed        = errors.New("the computer's own login cannot be removed here")
	ErrAgentAccountUnchanged          = errors.New("the session already uses this account")
	ErrAgentAccountChanged            = errors.New("the session's account changed since this turn")
	ErrAgentAccountUnshared           = errors.New("the account's folder cannot link to this computer's history")
	ErrAgentAccountInUse              = errors.New("an agent that uses the account could not be stopped")
	ErrAgentAccountDefaultUnusable    = errors.New("the default account is signed out or now holds another login")
	ErrAgentAccountColorInvalid       = errors.New("the account color is not in the palette")
	ErrAgentAccountColorTaken         = errors.New("another account of the provider already uses that color")
)

// API key account errors the API maps to client responses.
var (
	ErrAgentAccountKeyRejected  = errors.New("the provider rejected the key or token")
	ErrAgentAccountKeyUnchecked = errors.New("the provider could not be reached to check the API key")
	ErrAgentAccountKindMismatch = errors.New("the account's kind does not support this")
)

// ErrAgentAccountRenewalPending skips a check of a stored login whose access
// token expired and is renewed by the agent's next run. The login is still
// signed in; asking the CLI would try the renewal itself.
var ErrAgentAccountRenewalPending = errors.New("the saved login token expired")

// AgentAccountUnavailableHomeOccupiedMessage identifies the reserved namespace
// without exposing an absolute account path or suggesting deletion of user data.
const AgentAccountUnavailableHomeOccupiedMessage = "AO's reserved unavailable account directory is occupied or cannot be safely inspected. Stop related child tools, review and move any data out of .unavailable under AO account storage, then retry. AO only removes empty reserved folders automatically."

// AgentAccountProviderCLI reads and prepares one provider's CLI config
// folders. home is empty for the computer's own folder. Implementations ask the
// CLI itself; none of them reads a token.
type AgentAccountProviderCLI interface {
	Provider() domain.AgentAccountProvider
	// Identity reports who home is signed in to.
	Identity(ctx context.Context, home string) (domain.AgentAccountIdentityCheck, error)
	// Limits reports the subscription limits of the account signed in to home.
	Limits(ctx context.Context, home string) (domain.AgentAccountLimits, error)
	// LoginArgv is the command that signs home in, run in a terminal with LaunchEnv(home).
	LoginArgv(ctx context.Context) ([]string, error)
	// Logout signs home out through the CLI.
	Logout(ctx context.Context, home string) error
	// Prepare links new profiles only to AO-owned conversation history.
	// Credentials, settings, caches and IPC remain private to the profile.
	Prepare(home string) error
	// LaunchEnv is the environment that makes the CLI use home.
	LaunchEnv(home string) map[string]string
}

// AgentAccountProbe holds identity and limits returned by one CLI probe.
type AgentAccountProbe struct {
	Identity    domain.AgentAccountIdentityCheck
	IdentityErr error
	Limits      *domain.AgentAccountLimits
	LimitsErr   error
}

// AgentAccountCombinedReader is an optional interface implemented by providers
// whose CLI returns sign-in status and usage limits in a single command (so a
// refresh does not launch the CLI twice).
type AgentAccountCombinedReader interface {
	ReadAccount(ctx context.Context, home string) AgentAccountProbe
}

// AgentAccountCheckedCombinedReader checks identity before reading activity.
type AgentAccountCheckedCombinedReader interface {
	AgentAccountCombinedReader
	ReadAccountChecked(ctx context.Context, home string, acceptIdentity func(domain.AgentAccountIdentityCheck) bool) AgentAccountProbe
}

// AgentAccountStore persists accounts, the default per provider, and which
// account each session uses.
type AgentAccountStore interface {
	ListAgentAccounts(ctx context.Context) ([]domain.AgentAccount, error)
	CreateAgentAccount(ctx context.Context, account domain.AgentAccount) error
	DeleteAgentAccount(ctx context.Context, id string) error
	// UpdateAgentAccountIdentity sets the account's name (its label) and color
	// (empty color clears it); ErrAgentAccountUnknown when no account has the id.
	UpdateAgentAccountIdentity(ctx context.Context, id, name, color string) error
	// UpdateAgentAccountKeyHint saves an API key account's new key hint;
	// ErrAgentAccountUnknown when no account has the id.
	UpdateAgentAccountKeyHint(ctx context.Context, id, hint string) error
	// ListDeviceAgentAccountIdentities returns the saved name and color of each
	// "This computer" account, which has no saved account row, by account id.
	ListDeviceAgentAccountIdentities(ctx context.Context) (map[string]domain.AgentAccountLabel, error)
	// SetDeviceAgentAccountIdentity saves a "This computer" account's name and
	// color (empty color clears it).
	SetDeviceAgentAccountIdentity(ctx context.Context, id, name, color string) error
	GetAgentAccountDefault(ctx context.Context, provider domain.AgentAccountProvider) (string, bool, error)
	SetAgentAccountDefault(ctx context.Context, provider domain.AgentAccountProvider, accountID string) error
	// BindSessionAgentAccount records that the session uses accountID for the
	// provider from now on. Earlier bindings are kept for usage attribution.
	BindSessionAgentAccountWithSource(context.Context, domain.SessionID, domain.ResolvedAgentAccount, time.Time) error
	GetSessionAgentAccountBinding(context.Context, domain.SessionID, domain.AgentAccountProvider) (domain.ResolvedAgentAccount, bool, error)
	BindSessionAgentAccount(ctx context.Context, sessionID domain.SessionID, provider domain.AgentAccountProvider, accountID string, at time.Time) error
	GetSessionAgentAccount(ctx context.Context, sessionID domain.SessionID, provider domain.AgentAccountProvider) (string, bool, error)
	RunningAgentAccounts(ctx context.Context) (map[string]bool, error)
	// AgentAccountUsageSince sums each account's model usage since the time,
	// attributing every usage event to the account its session used then.
	AgentAccountUsageSince(ctx context.Context, since time.Time) ([]domain.AgentAccountUsage, error)
}

// AgentLimitReadingStore keeps the recent history of account limit readings.
type AgentLimitReadingStore interface {
	RecordAgentLimitReadings(ctx context.Context, readings []domain.AgentLimitReading) error
	ListAgentLimitReadings(ctx context.Context, since time.Time) ([]domain.AgentLimitReading, error)
	LimitHistoryEnabled(ctx context.Context) bool
}

// AgentAccountLaunchEnv gives Session Manager the account environment of a
// session's agent launch.
type AgentAccountLaunchEnv interface {
	AgentAccountResolver
	BindResolvedSession(context.Context, domain.SessionID, domain.AgentHarness, domain.ResolvedAgentAccount) error
	// SessionLaunchEnv returns the variables that run each provider's CLI under
	// the session's account, binding the provider's default first when the
	// session has none yet. Validation errors block only harness's provider;
	// other providers retain their pinned environments.
	SessionLaunchEnv(ctx context.Context, sessionID domain.SessionID, harness domain.AgentHarness) (map[string]string, error)
	// SessionLaunchEnvWith is SessionLaunchEnv with accountID in place of the
	// session's account for its provider. It binds nothing.
	SessionLaunchEnvWith(ctx context.Context, sessionID domain.SessionID, accountID string, harness domain.AgentHarness) (map[string]string, error)
	// BindSession pins the session to accountID, or to the provider's default
	// when accountID is empty.
	BindSession(ctx context.Context, sessionID domain.SessionID, harness domain.AgentHarness, accountID string) error
	// CommitSession records that the session now uses accountID, with no
	// sign-in probe: a move calls it once its agent already runs there.
	CommitSession(ctx context.Context, sessionID domain.SessionID, harness domain.AgentHarness, accountID string) error
	// SessionAccountID is the account the session uses for harness's provider,
	// or "" when the harness has no accounts.
	SessionAccountID(ctx context.Context, sessionID domain.SessionID, harness domain.AgentHarness) (string, error)
	// SessionAccountBinding reads only the durable execution choice; it never
	// resolves current defaults when the binding is missing.
	SessionAccountBinding(context.Context, domain.SessionID, domain.AgentHarness) (domain.ResolvedAgentAccount, error)
	// ValidateAccount checks that accountID can run harness now: it is of the
	// harness's provider and signed in as the login it was added with.
	ValidateAccount(ctx context.Context, harness domain.AgentHarness, accountID string) error
}

// AgentAccountJournal persists lifecycle intent before any provider/PTY effect.
// CommitAgentAccountLogin atomically records a disabled account and accepted
// operation; completing it enables the account only after PTY death is proven.
type AgentAccountJournal interface {
	CreateAgentAccountOperation(context.Context, domain.AgentAccountOperation) error
	UpdateAgentAccountOperation(context.Context, domain.AgentAccountOperation) error
	GetAgentAccountOperation(context.Context, string) (domain.AgentAccountOperation, bool, error)
	ListAgentAccountOperations(context.Context) ([]domain.AgentAccountOperation, error)
	CommitAgentAccountLogin(context.Context, domain.AgentAccountOperation, domain.AgentAccount) error
}

// AgentAccountResolutionRequest carries a daemon-owned project snapshot. Only
// AccountID is a caller override; callers cannot supply a resolved identity.
type AgentAccountResolutionRequest struct {
	Harness       domain.AgentHarness
	Role          domain.AgentAccountRole
	ProjectConfig domain.ProjectConfig
	AccountID     string
}

// AgentAccountResolver is shared by session, automation and reviewer execution.
// Resolution validates the exact selected account and never binds or falls back.
type AgentAccountResolver interface {
	ResolveAccount(context.Context, AgentAccountResolutionRequest) (domain.ResolvedAgentAccount, error)
}

// AgentAccountUseGuard fences profile mutation across native preflight, launch
// and durable ownership recording. Release must run after ownership is saved or
// conclusively stopped. Callers still validate the exact execution identity.
type AgentAccountUseGuard interface {
	AcquireAccountUses(context.Context, ...string) (func(), error)
}

// AgentAccountUsageStore lists current and historical local account owners.
type AgentAccountUsageStore interface {
	ListAgentAccountUsageOwners(context.Context, string) ([]domain.AgentAccountUsageOwner, error)
}

// ReviewerExecutionStore creates a fresh immutable owner only from the exact
// latest archived reviewer, without moving its previous bindings or runs.
type ReviewerExecutionStore interface {
	GetReviewByID(context.Context, string) (domain.Review, bool, error)
	GetReviewBySessionAndHarness(context.Context, domain.SessionID, domain.ReviewerHarness) (domain.Review, bool, error)
	CreateReviewerAccountExecution(context.Context, string, string, domain.ResolvedAgentAccount, time.Time) (domain.Review, bool, error)
}

// ReviewerExecutionReplacer archives an idle current reviewer and installs its
// fresh owner and binding in one transaction.
type ReviewerExecutionReplacer interface {
	ReplaceReviewerAccountExecution(context.Context, string, string, domain.ResolvedAgentAccount, time.Time) (domain.Review, bool, error)
}

// ReviewerAccountRebinder names the account a new pass moves to when the
// reviewer's bound account can no longer be used.
type ReviewerAccountRebinder interface {
	ReviewerRebindTarget(context.Context, string, AgentAccountResolutionRequest) (domain.ResolvedAgentAccount, bool, error)
}

// WorkerRoleAccountMismatchError carries only public launch selection identifiers.
type WorkerRoleAccountMismatchError struct {
	AccountID string
	Harness   domain.AgentHarness
	Provider  domain.AgentAccountProvider
}

func (e *WorkerRoleAccountMismatchError) Error() string {
	return fmt.Sprintf("Worker role account %s belongs to %s and cannot run %s. Choose a matching harness, choose an account for this run, or update the worker account in Project Settings.", e.AccountID, e.Provider, e.Harness)
}

func (*WorkerRoleAccountMismatchError) Unwrap() error { return ErrAgentAccountProviderMismatch }

// AgentAccountInUseError describes a refused mutation. No operation has been
// scheduled and no account was disabled; callers can show the affected owners.
type AgentAccountInUseError struct {
	Owners     []domain.AgentAccountUsageOwner
	AccountID  string
	Contention string
}

func (*AgentAccountInUseError) Error() string { return ErrAgentAccountInUse.Error() }
func (*AgentAccountInUseError) Unwrap() error { return ErrAgentAccountInUse }

// ReviewerAgentAccountStore keeps reviewer identities separate from worker
// session bindings. First write wins for each provider/execution pair.
type ReviewerAgentAccountStore interface {
	BindReviewerAgentAccount(context.Context, string, domain.ResolvedAgentAccount, time.Time) error
	GetReviewerAgentAccount(context.Context, string, domain.AgentAccountProvider) (domain.ResolvedAgentAccount, bool, error)
}

// ReviewerAccountBindings pins each reviewer execution separately from its
// worker; changing defaults never changes a pass or restored conversation.
type ReviewerAccountBindings interface {
	AgentAccountExecution
	ResolveReviewerAccount(context.Context, string, AgentAccountResolutionRequest) (domain.ResolvedAgentAccount, error)
	ReviewerLaunchEnv(context.Context, string, domain.AgentHarness) (map[string]string, error)
}

// AgentAccountHandoffValidator prevents implicit imports of device/external
// history and refreshes managed target identity before the source is stopped.
type AgentAccountHandoffValidator interface {
	ValidateAccountHandoff(context.Context, domain.AgentHarness, string, string, string) error
}
