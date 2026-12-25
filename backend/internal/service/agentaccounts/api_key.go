package agentaccounts

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	"github.com/aoagents/agent-orchestrator/backend/internal/errors"

	"github.com/google/uuid"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// An API key account is a contained account profile whose CLI runs on a saved
// API key, billed per token, instead of a subscription sign-in. It is added
// through the same journaled operation as a sign-in, so an interrupted add is
// cleaned up by recovery like any unfinished login. It has no usage limits, so
// none is read and no session moves to or from it at a limit.

// apiKeyFile holds an API key account's key inside its own profile, readable by
// the user only. The key is never stored in the database or sent to the app.
const apiKeyFile = ".ao-api-key" //nolint:gosec // a file name, not a credential

// apiKeyEnv is the variable each provider's CLI reads an API key from. A
// provider without one has no API key accounts.
var apiKeyEnv = map[domain.AgentAccountProvider]string{domain.AgentAccountProviderClaude: "ANTHROPIC_API_KEY"}

// apiKeyApprover records in an account profile that the user accepted a key,
// so the CLI does not stop to ask about it in a session.
type apiKeyApprover interface {
	ApproveAPIKey(home, key string) error
}

// KeyCheck asks the provider whether it accepts key. It returns
// ports.ErrAgentAccountKeyRejected for a key the provider refused, and any other
// error when the provider could not answer.
type KeyCheck func(ctx context.Context, p domain.AgentAccountProvider, key string) error

// SetKeyCheck late-binds the check an API key passes before it is saved. Without
// one, keys are saved unchecked.
func (s *Service) SetKeyCheck(check KeyCheck) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keyCheck = check
}

func (s *Service) checkKey(ctx context.Context, p domain.AgentAccountProvider, key string) error {
	s.mu.Lock()
	check := s.keyCheck
	s.mu.Unlock()
	if check == nil {
		return nil
	}
	err := check(ctx, p, key)
	switch {
	case err == nil, errors.Is(err, ports.ErrAgentAccountKeyRejected):
		return err
	default:
		return errors.Errorf("%w: %w", ports.ErrAgentAccountKeyUnchecked, err)
	}
}

// AddAPIKeyAccount saves key as a new contained account of p, named name and
// tinted color, once the provider accepts it. An empty color takes the first
// free one; a color another account of p uses is ErrAgentAccountColorTaken.
func (s *Service) AddAPIKeyAccount(ctx context.Context, p domain.AgentAccountProvider, name, key, color string) (AccountView, error) {
	if runtime.GOOS != "linux" {
		return AccountView{}, ports.ErrAgentAccountStorageUnsupported
	}
	if color != "" && !domain.ValidAgentAccountColor(color) {
		return AccountView{}, ports.ErrAgentAccountColorInvalid
	}
	provider := s.providers[p]
	approver, ok := provider.(apiKeyApprover)
	if provider == nil || !ok || apiKeyEnv[p] == "" {
		return AccountView{}, ports.ErrAgentAccountProviderMismatch
	}
	key, err := cleanAPIKey(key)
	if err != nil {
		return AccountView{}, err
	}
	if err := s.checkKey(ctx, p, key); err != nil {
		return AccountView{}, err
	}
	id, err := s.addAPIKeyAccount(ctx, p, provider, approver, name, key, color)
	if err != nil {
		return AccountView{}, err
	}
	return s.view(ctx, id)
}

// addAPIKeyAccount journals the add before creating the profile, as a sign-in
// does, and commits the account with the operation. A failure cancels the
// operation, whose cleanup removes the new profile.
func (s *Service) addAPIKeyAccount(ctx context.Context, p domain.AgentAccountProvider, provider ports.AgentAccountProviderCLI, approver apiKeyApprover, name, key, color string) (string, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	j, err := s.journal()
	if err != nil {
		return "", err
	}
	id := uuid.NewString()
	home := filepath.Join(s.root, string(p), id)
	o := domain.AgentAccountOperation{ID: id, AccountID: id, Provider: p, Action: "login", Phase: "pending", CreatedAt: s.now(), UpdatedAt: s.now()}
	// Persist before even creating the pending directory. No key is journaled.
	if err := j.CreateAgentAccountOperation(ctx, o); err != nil {
		return "", ports.ErrAgentAccountStorageUnavailable
	}
	fail := func(cause error) (string, error) {
		o.Outcome = "cancelled"
		o.Phase = "closing"
		if s.saveOperation(context.WithoutCancel(ctx), &o) == nil {
			_ = s.resumeOperation(context.WithoutCancel(ctx), &o)
		}
		return "", cause
	}
	if err := ensureAccountProfile(s.root, home); err != nil {
		return fail(err)
	}
	if err := s.prepare(provider, home, domain.AgentAccountProfileContained); err != nil {
		return fail(err)
	}
	if err := s.writeAPIKey(home, key); err != nil {
		return fail(err)
	}
	if err := approver.ApproveAPIKey(home, key); err != nil {
		return fail(fmt.Errorf("approve api key: %w", err))
	}
	account := domain.AgentAccount{
		ID: id, Provider: p, Home: home, Kind: domain.AgentAccountKindAPIKey, KeyHint: apiKeyHint(key),
		Label: cleanAccountName(name), CreatedAt: o.CreatedAt, ProfileKind: domain.AgentAccountProfileContained,
	}
	o.Outcome = "complete"
	o.ResultAccountID = id
	o.Phase = "accepted"
	o.UpdatedAt = s.now()
	if err := s.commitColored(ctx, j, o, &account, color); err != nil {
		o.Outcome, o.ResultAccountID = "", ""
		return fail(err)
	}
	if err := s.resumeOperation(ctx, &o); err != nil {
		return "", err
	}
	return id, nil
}

// commitColored accepts the account with color, or the first free one when
// color is empty, under identityMu so no other account takes it meanwhile.
func (s *Service) commitColored(ctx context.Context, j ports.AgentAccountJournal, o domain.AgentAccountOperation, account *domain.AgentAccount, color string) error {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	accounts, err := s.accounts(ctx)
	if err != nil {
		return err
	}
	if account.Color, err = pickColor(accounts, account.Provider, account.ID, color); err != nil {
		return err
	}
	if err := j.CommitAgentAccountLogin(ctx, o, *account); err != nil {
		return ports.ErrAgentAccountStorageUnavailable
	}
	return nil
}

// ReplaceAPIKey saves key in place of an API key account's key, once the
// provider accepts it. A replacement that fails keeps the account's current key
// and key hint. Agents already running keep the key they started with until
// they start again.
func (s *Service) ReplaceAPIKey(ctx context.Context, accountID, key string) (AccountView, error) {
	key, err := cleanAPIKey(key)
	if err != nil {
		return AccountView{}, err
	}
	account, err := s.find(ctx, accountID)
	if err != nil {
		return AccountView{}, err
	}
	if !account.APIKey() {
		return AccountView{}, ports.ErrAgentAccountKindMismatch
	}
	approver, ok := s.providers[account.Provider].(apiKeyApprover)
	if !ok {
		return AccountView{}, ports.ErrAgentAccountProviderMismatch
	}
	if err := s.checkKey(ctx, account.Provider, key); err != nil {
		return AccountView{}, err
	}
	if err := s.replaceAPIKey(ctx, accountID, approver, key); err != nil {
		return AccountView{}, err
	}
	return s.view(ctx, accountID)
}

// replaceAPIKey changes the key under the account's lifecycle and profile
// locks, so it never runs beside a removal, a sign-in or a launch reading the
// key, and the key file, its approval and its hint describe the same key.
func (s *Service) replaceAPIKey(ctx context.Context, accountID string, approver apiKeyApprover, key string) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	release, err := s.acquireProfileMutation(accountID)
	if err != nil {
		return err
	}
	defer release()
	account, err := s.find(ctx, accountID)
	if err != nil {
		return err
	}
	if err := accountAvailability(account); err != nil {
		return err
	}
	if err := s.checkAccountProfile(account.Home); err != nil {
		return err
	}
	previous, previousErr := s.readAPIKey(account.Home)
	// Approving the new key first leaves the current one working if this fails.
	if err := approver.ApproveAPIKey(account.Home, key); err != nil {
		return fmt.Errorf("approve api key: %w", err)
	}
	if err := s.writeAPIKey(account.Home, key); err != nil {
		return err
	}
	if err := s.store.UpdateAgentAccountKeyHint(ctx, account.ID, apiKeyHint(key)); err != nil {
		if previousErr == nil {
			if restoreErr := s.writeAPIKey(account.Home, previous); restoreErr != nil {
				s.log.Warn("restore api key after a failed replace", "account", account.ID, "reasonCode", "api_key_restore_failed")
			}
		}
		return err
	}
	s.invalidateAccount(account.ID)
	s.notifyDefaultChanged(account.Provider)
	return nil
}

// readAPIKeyAccount is read for an API key account: it is logged in while its
// key is saved. There is no sign-in to ask the CLI about and no limits to read.
func (s *Service) readAPIKeyAccount(ctx context.Context, account domain.AgentAccount) *reading {
	// The sequence is taken before the file is read, so a reading that saw an
	// older file never replaces one that saw a newer key saved meanwhile.
	s.mu.Lock()
	s.readSeq++
	seq := s.readSeq
	s.mu.Unlock()
	_, err := s.readAPIKey(account.Home)
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &reading{at: s.now(), seq: seq, identity: domain.AgentAccountIdentityCheck{LoggedIn: err == nil}}
	confirmed := r.identity
	r.confirmed, r.confirmedSeq = &confirmed, r.seq
	if prev := s.readings[account.ID]; prev != nil && prev.seq > seq {
		return prev
	}
	if ctx.Err() == nil {
		s.readings[account.ID] = r
		s.bumpDefaultRevision()
	}
	return r
}

// accountLaunchEnv is the environment that runs provider's CLI as account.
func (s *Service) accountLaunchEnv(provider ports.AgentAccountProviderCLI, account domain.AgentAccount) (map[string]string, error) {
	env := provider.LaunchEnv(account.Home)
	if !account.APIKey() {
		return env, nil
	}
	key, err := s.readAPIKey(account.Home)
	if err != nil {
		return env, ports.ErrAgentAccountSignedOut
	}
	if env == nil {
		env = map[string]string{}
	}
	env[apiKeyEnv[account.Provider]] = key
	return env, nil
}

// cleanAPIKey trims key, which must be one token of printable characters.
func cleanAPIKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 16*1024 || strings.IndexFunc(key, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }) >= 0 {
		return "", ports.ErrAgentAccountKeyRejected
	}
	return key, nil
}

// apiKeyHint is the last four characters of key, which tell keys apart without
// saying anything that would let someone use one.
func apiKeyHint(key string) string {
	if len(key) <= 8 {
		return ""
	}
	return key[len(key)-4:]
}

// writeAPIKey and readAPIKey reach the key only through a profile that passes
// the contained profile check, which also refuses a key file that is a link
// or not the user's own private file.
func (s *Service) writeAPIKey(home, key string) error {
	if err := s.checkAccountProfile(home); err != nil {
		return err
	}
	path := filepath.Join(home, apiKeyFile)
	// CreateTemp makes the file readable by the user only (0600).
	tmp, err := os.CreateTemp(home, apiKeyFile+".*")
	if err != nil {
		return errors.Errorf("save api key: %w", err)
	}
	// Gone after the rename; removed here only when saving failed.
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(key); err != nil {
		_ = tmp.Close()
		return errors.Errorf("save api key: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return errors.Errorf("save api key: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return errors.Errorf("save api key: %w", err)
	}
	return nil
}

func (s *Service) readAPIKey(home string) (string, error) {
	if strings.TrimSpace(home) == "" {
		return "", errors.New("read api key: no account folder")
	}
	if err := s.checkAccountProfile(home); err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(home, apiKeyFile))
	if err != nil {
		return "", errors.Errorf("read api key: %w", err)
	}
	key, err := cleanAPIKey(string(data))
	if err != nil {
		return "", errors.New("read api key: the saved key is invalid")
	}
	return key, nil
}
