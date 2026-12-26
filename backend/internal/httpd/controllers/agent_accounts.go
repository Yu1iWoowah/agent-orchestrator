package controllers

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/errors"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/agentaccounts"
)

// AgentAccountService is the HTTP boundary of the Claude Code and Codex
// subscription accounts AO launches agents with.
type AgentAccountService interface {
	List(context.Context, bool) ([]agentaccounts.AccountView, error)
	ListDisplay(context.Context, bool) ([]agentaccounts.AccountView, error)
	StartLogin(context.Context, domain.AgentAccountProvider) (agentaccounts.LoginStart, error)
	StartSignInAgain(context.Context, string) (agentaccounts.LoginStart, error)
	VerifyLogin(context.Context, string) (agentaccounts.LoginStatus, *agentaccounts.AccountView, error)
	CancelLogin(context.Context, string) error
	Logout(context.Context, string) error
	Operation(context.Context, string) (domain.AgentAccountOperation, error)
	AddAPIKeyAccount(context.Context, domain.AgentAccountProvider, string, string, string) (agentaccounts.AccountView, error)
	UpdateIdentity(context.Context, string, *string, *string) (agentaccounts.AccountView, error)
	ReplaceAPIKey(context.Context, string, string) (agentaccounts.AccountView, error)
	SetDefault(context.Context, string) error
	Remove(context.Context, string) error
	UsageOwners(context.Context, string) ([]domain.AgentAccountUsageOwner, error)
	RebuildReviewer(context.Context, string, string) (domain.Review, error)
	ConsumeResetCredit(context.Context, string, string) (domain.CodexResetCreditOutcome, error)
	Usage(context.Context, int) ([]agentaccounts.AccountUsage, error)
	SessionAccounts(context.Context, domain.SessionID) (map[domain.AgentAccountProvider]string, error)
}

// AgentAccountSessionMover moves a session's agent to another account.
type AgentAccountSessionMover interface {
	StartAccountTransition(context.Context, domain.SessionID, string, bool) (domain.SessionInterfaceTransition, error)
}

// AgentAccountsController exposes accounts, sign-in, limits, usage, and the
// account of each session.
type AgentAccountsController struct {
	Svc      AgentAccountService
	Sessions AgentAccountSessionMover
}

// Register adds the account routes.
func (c *AgentAccountsController) Register(r chi.Router) { //nolint:dupl // route tables share one shape by design; each line is a distinct route
	r.Get("/agents/accounts", c.list)
	r.Put("/agents/accounts/{accountId}/projects/{projectId}", c.setProjectAccount)
	r.Get("/agents/accounts/usage", c.usage)
	r.Get("/agents/accounts/{accountId}/usage-owners", c.usageOwners)
	r.Post("/agents/accounts/reviewers/{reviewId}/rebuild", c.rebuildReviewer)
	r.Get("/agents/accounts/operations/{operationId}", c.operation)
	r.Post("/agents/accounts/{accountId}/logout", c.logout)
	r.Post("/agents/accounts/login", c.startLogin)
	r.Post("/agents/accounts/login/{operationId}/verify", c.verifyLogin)
	r.Post("/agents/accounts/login/{operationId}/cancel", c.cancelLogin)
	r.Post("/agents/accounts/api-keys", c.addAPIKey)
	r.Put("/agents/accounts/{accountId}/api-key", c.replaceAPIKey)
	r.Get("/agents/accounts/sessions/{sessionId}", c.sessionAccounts)
	r.Put("/agents/accounts/sessions/{sessionId}", c.switchSession)
	r.Post("/agents/accounts/{accountId}/login", c.signInAgain)
	r.Post("/agents/accounts/{accountId}/default", c.setDefault)
	r.Post("/agents/accounts/{accountId}/reset-credit", c.consumeResetCredit)
	r.Patch("/agents/accounts/{accountId}", c.updateIdentity)
	r.Delete("/agents/accounts/{accountId}", c.remove)
}

func (c *AgentAccountsController) rebuildReviewer(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/agents/accounts/reviewers/{reviewId}/rebuild")
		return
	}
	var in RebuildReviewerAccountRequest
	if err := decodeJSONStrict(r, &in); err != nil || strings.TrimSpace(in.AccountID) == "" {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "ACCOUNT_ID_REQUIRED", "Choose an account for the new reviewer execution.", nil)
		return
	}
	id := strings.TrimSpace(in.AccountID)
	review, err := c.Svc.RebuildReviewer(r.Context(), strings.TrimSpace(chi.URLParam(r, "reviewId")), id)
	if err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusCreated, RebuildReviewerAccountResponse{ReviewID: review.ID, SessionID: review.SessionID, AccountID: id})
}

func (c *AgentAccountsController) usageOwners(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/agents/accounts/{accountId}/usage-owners")
		return
	}
	owners, err := c.Svc.UsageOwners(r.Context(), chi.URLParam(r, "accountId"))
	if err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	if owners == nil {
		owners = []domain.AgentAccountUsageOwner{}
	}
	envelope.WriteJSON(w, http.StatusOK, AgentAccountUsageOwnersResponse{Owners: owners})
}

func (c *AgentAccountsController) list(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/agents/accounts")
		return
	}
	refresh := r.URL.Query().Get("refresh") == "true" || r.URL.Query().Get("refresh") == "1"
	if r.URL.Query().Get("cached") == "true" || r.URL.Query().Get("cached") == "1" {
		views, err := c.Svc.ListDisplay(r.Context(), refresh)
		c.writeAccountViews(w, r, views, err)
		return
	}
	c.writeAccounts(w, r, refresh)
}

func (c *AgentAccountsController) writeAccounts(w http.ResponseWriter, r *http.Request, refresh bool) {
	views, err := c.Svc.List(r.Context(), refresh)
	c.writeAccountViews(w, r, views, err)
}

func (c *AgentAccountsController) writeAccountViews(w http.ResponseWriter, r *http.Request, views []agentaccounts.AccountView, err error) {
	if err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	out := AgentAccountsResponse{Accounts: make([]AgentAccountResponse, 0, len(views))}
	for _, view := range views {
		out.Accounts = append(out.Accounts, agentAccountResponse(view))
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func agentAccountResponse(view agentaccounts.AccountView) AgentAccountResponse {
	kind := view.Account.Kind
	if kind == "" {
		kind = domain.AgentAccountKindSubscription
	}
	out := AgentAccountResponse{
		ID: view.Account.ID, Provider: view.Account.Provider, Device: view.Account.Device(), Kind: kind, Name: view.Account.Label, KeyHint: view.Account.KeyHint, Color: view.Account.Color,
		Email: view.Account.Email, Plan: view.Account.Plan, Default: view.Default, SignedIn: view.SignedIn, LoggedIn: view.LoggedIn,
		Problem: view.IdentityErr, ProblemKind: view.IdentityProblem, Limits: view.Limits, SameLoginAs: view.SameLoginAs, OrgID: view.OrgID, OrgName: view.OrgName,
		IdentityCheckedAt: view.IdentityCheckedAt,
	}
	out.Harness, _ = domain.AgentHarnessFor(view.Account.Provider)
	if out.Problem == "" && view.SignedIn {
		out.Problem, out.ProblemKind = view.LimitsErr, view.LimitsProblem
	}
	if !view.Account.CreatedAt.IsZero() {
		created := view.Account.CreatedAt
		out.CreatedAt = &created
	}
	return out
}

func (c *AgentAccountsController) startLogin(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/agents/accounts/login")
		return
	}
	var in StartAgentAccountLoginRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	start, err := c.Svc.StartLogin(r.Context(), in.Provider)
	if err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	writeAgentAccountLoginStart(w, start)
}

func (c *AgentAccountsController) signInAgain(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/agents/accounts/{accountId}/login")
		return
	}
	start, err := c.Svc.StartSignInAgain(r.Context(), strings.TrimSpace(chi.URLParam(r, "accountId")))
	if err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	writeAgentAccountLoginStart(w, start)
}

func writeAgentAccountLoginStart(w http.ResponseWriter, start agentaccounts.LoginStart) {
	envelope.WriteJSON(w, http.StatusAccepted, StartAgentAccountLoginResponse{
		OperationID: start.OperationID, Provider: start.Provider,
		ShellTerminal: CodexAccountLoginTerminalResponse{HandleID: start.Terminal.HandleID, Title: start.Terminal.Title, CreatedAt: start.Terminal.CreatedAt},
	})
}

func (c *AgentAccountsController) verifyLogin(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/agents/accounts/login/{operationId}/verify")
		return
	}
	status, view, err := c.Svc.VerifyLogin(r.Context(), strings.TrimSpace(chi.URLParam(r, "operationId")))
	if err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	out := VerifyAgentAccountLoginResponse{Status: status}
	if view != nil {
		account := agentAccountResponse(*view)
		out.Account = &account
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func (c *AgentAccountsController) cancelLogin(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/agents/accounts/login/{operationId}/cancel")
		return
	}
	if err := c.Svc.CancelLogin(r.Context(), strings.TrimSpace(chi.URLParam(r, "operationId"))); err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *AgentAccountsController) setDefault(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/agents/accounts/{accountId}/default")
		return
	}
	if err := c.Svc.SetDefault(r.Context(), strings.TrimSpace(chi.URLParam(r, "accountId"))); err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	c.writeAccounts(w, r, false)
}

func (c *AgentAccountsController) updateIdentity(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "PATCH", "/api/v1/agents/accounts/{accountId}")
		return
	}
	var in UpdateAgentAccountRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	view, err := c.Svc.UpdateIdentity(r.Context(), strings.TrimSpace(chi.URLParam(r, "accountId")), in.Name, in.Color)
	if err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, agentAccountResponse(view))
}

func (c *AgentAccountsController) remove(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "DELETE", "/api/v1/agents/accounts/{accountId}")
		return
	}
	if err := c.Svc.Remove(r.Context(), strings.TrimSpace(chi.URLParam(r, "accountId"))); err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	c.writeAccounts(w, r, false)
}

func (c *AgentAccountsController) addAPIKey(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/agents/accounts/api-keys")
		return
	}
	var in AddAgentAccountAPIKeyRequest
	if err := decodeJSONStrict(r, &in); err != nil || strings.TrimSpace(in.APIKey) == "" {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "API_KEY_REQUIRED", "An API key is required", nil)
		return
	}
	if _, err := c.Svc.AddAPIKeyAccount(r.Context(), in.Provider, in.Name, in.APIKey, in.Color); err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	c.writeAccounts(w, r, false)
}

func (c *AgentAccountsController) replaceAPIKey(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "PUT", "/api/v1/agents/accounts/{accountId}/api-key")
		return
	}
	var in ReplaceAgentAccountAPIKeyRequest
	if err := decodeJSONStrict(r, &in); err != nil || strings.TrimSpace(in.APIKey) == "" {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "API_KEY_REQUIRED", "An API key is required", nil)
		return
	}
	if _, err := c.Svc.ReplaceAPIKey(r.Context(), strings.TrimSpace(chi.URLParam(r, "accountId")), in.APIKey); err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	c.writeAccounts(w, r, false)
}

func (c *AgentAccountsController) consumeResetCredit(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/agents/accounts/{accountId}/reset-credit")
		return
	}
	var in ConsumeAgentAccountResetCreditRequest
	if err := decodeJSONStrict(r, &in); err != nil || strings.TrimSpace(in.IdempotencyKey) == "" {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "IDEMPOTENCY_KEY_REQUIRED", "Idempotency key is required", nil)
		return
	}
	outcome, err := c.Svc.ConsumeResetCredit(r.Context(), strings.TrimSpace(chi.URLParam(r, "accountId")), in.IdempotencyKey)
	if err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, ConsumeAgentAccountResetCreditResponse{Outcome: outcome})
}

func (c *AgentAccountsController) usage(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/agents/accounts/usage")
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 90 {
		days = 30
	}
	rows, err := c.Svc.Usage(r.Context(), days)
	if err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	out := AgentAccountUsageResponse{Days: days, Usage: make([]AgentAccountUsageRow, 0, len(rows))}
	for _, row := range rows {
		item := AgentAccountUsageRow{AccountID: row.AccountID, InputTokens: row.InputTokens, OutputTokens: row.OutputTokens, CostNanos: row.CostNanos,
			Daily: make([]AgentAccountUsageDay, 0, len(row.Days)), Models: make([]AgentAccountUsageByModel, 0, len(row.Models))}
		for _, d := range row.Days {
			item.Daily = append(item.Daily, AgentAccountUsageDay{Day: d.Day, Tokens: d.Tokens, CostNanos: d.CostNanos})
		}
		for _, m := range row.Models {
			item.Models = append(item.Models, AgentAccountUsageByModel{Model: m.Model, Tokens: m.Tokens, CostNanos: m.CostNanos})
		}
		out.Usage = append(out.Usage, item)
	}
	envelope.WriteJSON(w, http.StatusOK, out)
}

func (c *AgentAccountsController) sessionAccounts(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/agents/accounts/sessions/{sessionId}")
		return
	}
	accounts, err := c.Svc.SessionAccounts(r.Context(), domain.SessionID(strings.TrimSpace(chi.URLParam(r, "sessionId"))))
	if err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	var bindings map[domain.AgentAccountProvider]domain.AgentAccountBindingView
	if reader, ok := c.Svc.(interface {
		SessionAccountBindings(context.Context, domain.SessionID) (map[domain.AgentAccountProvider]domain.AgentAccountBindingView, error)
	}); ok {
		bindings, err = reader.SessionAccountBindings(r.Context(), domain.SessionID(strings.TrimSpace(chi.URLParam(r, "sessionId"))))
		if err != nil {
			writeAgentAccountError(w, r, err)
			return
		}
	}
	envelope.WriteJSON(w, http.StatusOK, SessionAgentAccountsResponse{
		Claude: accounts[domain.AgentAccountProviderClaude], Codex: accounts[domain.AgentAccountProviderCodex], Agy: accounts[domain.AgentAccountProviderAgy], Bindings: bindings,
	})
}

func (c *AgentAccountsController) switchSession(w http.ResponseWriter, r *http.Request) {
	if c.Sessions == nil {
		apispec.NotImplemented(w, r, "PUT", "/api/v1/agents/accounts/sessions/{sessionId}")
		return
	}
	var in SwitchSessionAgentAccountRequest
	if err := decodeJSONStrict(r, &in); err != nil || strings.TrimSpace(in.AccountID) == "" {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "accountId is required", nil)
		return
	}
	transition, err := c.Sessions.StartAccountTransition(r.Context(), domain.SessionID(strings.TrimSpace(chi.URLParam(r, "sessionId"))), strings.TrimSpace(in.AccountID), in.StopTurn)
	if err != nil {
		envelope.WriteError(w, r, err)
		return
	}
	envelope.WriteJSON(w, http.StatusAccepted, StartSessionInterfaceTransitionResponse{
		OK: true, SessionID: transition.SessionID, Transition: sessionInterfaceTransitionView(r.Context(), transition),
	})
}

// agentAccountUnsharedMessage is shown when an account folder cannot link to
// this computer's history; Windows allows the links only in Developer Mode.
const agentAccountUnsharedMessage = "Orchestrator cannot link this account's folder to this computer's history. On Windows, turn on Developer Mode."

func writeAgentAccountError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ports.ErrAgentAccountScopeInvalid):
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "AGENT_ACCOUNT_SCOPE_INVALID", "Choose a configured role and a stable reviewer harness.", nil)
	case errors.Is(err, ports.ErrAgentAccountProjectUnknown):
		envelope.WriteAPIError(w, r, http.StatusNotFound, "not_found", "PROJECT_NOT_FOUND", "Unknown project", nil)
	case errors.Is(err, ports.ErrAgentAccountLegacyIdentityConflict):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_LEGACY_IDENTITY_CONFLICT", "This identity is already saved in the legacy device account catalog. Choose which login to keep in Settings; AO has not changed the old login.", accountOperationErrorDetails(err, "account_legacy_identity_conflict"))
	case errors.Is(err, ports.ErrAgentAccountChanged):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_CHANGED", "The execution changed or is still in use. Refresh, stop and archive its reviewer, then retry.", map[string]any{"reasonCode": "account_changed", "retryable": true})
	case errors.Is(err, ports.ErrAgentAccountCleanupUnconfirmed):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_CLEANUP_UNCONFIRMED", "Account cleanup is not confirmed. Retry the operation.", accountOperationErrorDetails(err, "account_cleanup_unconfirmed"))
	case errors.Is(err, ports.ErrAgentAccountOperationBusy):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_OPERATION_BUSY", "Another account operation must finish first.", accountOperationErrorDetails(err, "account_operation_busy"))
	case errors.Is(err, ports.ErrAgentAccountSignedOut):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_SIGNED_OUT", "Sign in to this account again.", nil)
	case errors.Is(err, ports.ErrAgentAccountCredentialStoreUnsupported):
		envelope.WriteAPIError(w, r, http.StatusNotImplemented, "not_implemented", "AGENT_ACCOUNT_CREDENTIAL_STORE_UNSUPPORTED", "Codex did not provide a private file-backed login for this account.", map[string]any{"reasonCode": "account_credential_store_unsupported", "retryable": false})
	case errors.Is(err, ports.ErrAgentAccountUnavailableHomeOccupied):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_UNAVAILABLE_HOME_OCCUPIED", ports.AgentAccountUnavailableHomeOccupiedMessage, map[string]any{"reasonCode": "account_unavailable_home_occupied", "retryable": true})
	case errors.Is(err, ports.ErrAgentAccountLocalOnly):
		envelope.WriteAPIError(w, r, http.StatusForbidden, "forbidden", "AGENT_ACCOUNT_LOCAL_ONLY", "Local accounts can only be selected from this computer.", map[string]any{"reasonCode": "account_local_only", "retryable": false})
	case errors.Is(err, ports.ErrAgentAccountStorageUnsafe):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_STORAGE_UNSAFE", "Account storage is unsafe. Fix its permissions, then retry.", map[string]any{"reasonCode": "account_storage_unsafe", "retryable": false})
	case errors.Is(err, ports.ErrAgentAccountStorageUnavailable):
		envelope.WriteAPIError(w, r, http.StatusServiceUnavailable, "unavailable", "AGENT_ACCOUNT_STORAGE_UNAVAILABLE", "Account storage is temporarily unavailable. Retry later.", map[string]any{"reasonCode": "account_storage_unavailable", "retryable": true})
	case errors.Is(err, ports.ErrAgentAccountStorageUnsupported):
		envelope.WriteAPIError(w, r, http.StatusNotImplemented, "not_implemented", "AGENT_ACCOUNT_STORAGE_UNSUPPORTED", "Private account profiles are currently supported on Linux only.", map[string]any{"reasonCode": "account_storage_unsupported", "retryable": false})
	case errors.Is(err, ports.ErrAgentAccountUnknown):
		envelope.WriteAPIError(w, r, http.StatusNotFound, "not_found", "AGENT_ACCOUNT_NOT_FOUND", "Unknown agent account", nil)
	case errors.Is(err, ports.ErrAgentAccountLoginUnknown):
		envelope.WriteAPIError(w, r, http.StatusNotFound, "not_found", "AGENT_ACCOUNT_LOGIN_NOT_FOUND", "Unknown or finished sign-in", nil)
	case errors.Is(err, ports.ErrAgentAccountProviderMismatch):
		message := "Accounts are available for Claude Code and Codex only"
		var mismatch *ports.WorkerRoleAccountMismatchError
		if errors.As(err, &mismatch) {
			message = mismatch.Error()
		}
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "validation", "AGENT_ACCOUNT_PROVIDER_INVALID", message, nil)
	case errors.Is(err, ports.ErrAgentAccountColorInvalid):
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "validation", "AGENT_ACCOUNT_COLOR_INVALID", "The color is not one of the account palette ids", nil)
	case errors.Is(err, ports.ErrAgentAccountColorTaken):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_COLOR_TAKEN", "Another account already uses this color", nil)
	case errors.Is(err, ports.ErrAgentAccountKeyRejected):
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "validation", "AGENT_ACCOUNT_KEY_REJECTED", "The provider did not accept this key or token. Check it and try again.", nil)
	case errors.Is(err, ports.ErrAgentAccountKeyUnchecked):
		envelope.WriteAPIError(w, r, http.StatusServiceUnavailable, "unavailable", "AGENT_ACCOUNT_KEY_UNCHECKED", "Orchestrator could not reach the provider to check this API key. Try again in a moment.", nil)
	case errors.Is(err, ports.ErrAgentAccountKindMismatch):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_KIND_MISMATCH", "This account does not support that action", nil)
	case errors.Is(err, ports.ErrAgentAccountUnshared):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_UNSHARED", agentAccountUnsharedMessage, nil)
	case errors.Is(err, ports.ErrAgentAccountInUse):
		details := accountOperationErrorDetails(err, "account_in_use")
		message := "This account is in use. Stop or hand off the listed sessions and reviewers, then retry. The account has not been changed."
		switch details["contention"] {
		case "launch_in_progress":
			message = "An agent is starting on this account. Wait for startup to finish, then retry."
		case "profile_operation":
			message = "Another operation is using this account. Try signing in again in a moment."
		}
		var op *agentaccounts.OperationError
		if errors.As(err, &op) && op.OperationID != "" {
			message = "This account is disabled and cleanup is scheduled. AO will retry after its agents stop. Stop them and retry to finish sooner."
			details["scheduled"] = true
		}
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_IN_USE", message, details)
	case errors.Is(err, ports.ErrSessionNotFound):
		envelope.WriteAPIError(w, r, http.StatusNotFound, "not_found", "SESSION_NOT_FOUND", "session not found", nil)
	case errors.Is(err, ports.ErrAgentAccountDeviceFixed):
		envelope.WriteAPIError(w, r, http.StatusConflict, "conflict", "AGENT_ACCOUNT_DEVICE_FIXED", "This computer's own login is managed by its CLI, not Orchestrator", nil)
	default:
		envelope.WriteError(w, r, err)
	}
}

func (c *AgentAccountsController) operation(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "GET", "/api/v1/agents/accounts/operations/{operationId}")
		return
	}
	o, e := c.Svc.Operation(r.Context(), strings.TrimSpace(chi.URLParam(r, "operationId")))
	if e != nil {
		writeAgentAccountError(w, r, e)
		return
	}
	terminalID := ""
	if (o.Action == "login" || o.Action == "login-again") && o.Phase == "pending" {
		terminalID = o.TerminalID
	}
	outcome := ""
	if o.Phase == "complete" {
		outcome = o.Outcome
	}
	envelope.WriteJSON(w, http.StatusOK, AgentAccountOperationResponse{TerminalHandleID: terminalID, OperationID: o.ID, AccountID: o.AccountID, Provider: o.Provider, Action: o.Action, Phase: o.Phase, Outcome: outcome, ReasonCode: o.ReasonCode, ResultAccountID: o.ResultAccountID, CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt})
}
func (c *AgentAccountsController) logout(w http.ResponseWriter, r *http.Request) {
	if c.Svc == nil {
		apispec.NotImplemented(w, r, "POST", "/api/v1/agents/accounts/{accountId}/logout")
		return
	}
	if e := c.Svc.Logout(r.Context(), strings.TrimSpace(chi.URLParam(r, "accountId"))); e != nil {
		writeAgentAccountError(w, r, e)
		return
	}
	c.writeAccounts(w, r, true)
}

func accountOperationErrorDetails(err error, reason string) map[string]any {
	details := map[string]any{"reasonCode": reason, "retryable": true}
	var use *ports.AgentAccountInUseError
	if errors.As(err, &use) {
		details["usageOwners"] = use.Owners
		details["scheduled"] = false
		if use.AccountID != "" {
			details["accountId"] = use.AccountID
		}
		if use.Contention != "" {
			details["contention"] = use.Contention
		}
	}
	var op *agentaccounts.OperationError
	if errors.As(err, &op) {
		details["operationId"] = op.OperationID
		if op.Reviewer != nil {
			details["reviewId"] = op.Reviewer.ReviewID
			details["reviewerSessionId"] = op.Reviewer.SessionID
			details["reviewerHarness"] = op.Reviewer.Harness
			details["reviewerSessionName"] = op.Reviewer.SessionName
			details["reviewerPRUrl"] = op.Reviewer.PRURL
		}
	}
	return details
}

func (c *AgentAccountsController) setProjectAccount(w http.ResponseWriter, r *http.Request) {
	svc, ok := c.Svc.(interface {
		SetProjectAccount(context.Context, string, string, string, string) error
	})
	if !ok {
		apispec.NotImplemented(w, r, "PUT", "/api/v1/agents/accounts/{accountId}/projects/{projectId}")
		return
	}
	var in SetProjectAgentAccountRequest
	if err := decodeJSONStrict(r, &in); err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	if err := svc.SetProjectAccount(r.Context(), chi.URLParam(r, "projectId"), chi.URLParam(r, "accountId"), in.Role, in.Reviewer); err != nil {
		writeAgentAccountError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
