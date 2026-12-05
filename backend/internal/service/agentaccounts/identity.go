package agentaccounts

import (
	"context"
	"errors"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Every account of a provider has its own color, so two accounts never look
// alike in the app. A new account takes the first color in
// domain.AgentAccountAutoColors that no other account of its provider uses,
// and a color the user picks must be free. Only a provider with more accounts
// than colors repeats one, taking the least used.

// coloredAccounts is accounts, with a color saved for each account that has
// none yet (one just signed in, or added before colors were unique) and a new
// one for each that shares an earlier account's color while one is free.
func (s *Service) coloredAccounts(ctx context.Context) ([]domain.AgentAccount, error) {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	accounts, err := s.accounts(ctx)
	if err != nil {
		return nil, err
	}
	taken := map[domain.AgentAccountProvider]map[string]bool{}
	for i, account := range accounts {
		if taken[account.Provider] == nil {
			taken[account.Provider] = map[string]bool{}
		}
		seen := taken[account.Provider]
		if account.Color != "" && (!seen[account.Color] || len(seen) >= len(domain.AgentAccountAutoColors)) {
			seen[account.Color] = true
			continue
		}
		color := freeColor(accounts, account.Provider, account.ID)
		if err := s.saveIdentity(ctx, account, account.Label, color); err != nil {
			// The account may be mid-removal; it shows uncolored until the next list.
			if !errors.Is(err, ports.ErrAgentAccountUnknown) {
				s.log.Warn("assign agent account color", "account", account.ID, "error", err)
			}
			continue
		}
		accounts[i].Color = color
		seen[color] = true
	}
	return accounts, nil
}

// freeColor is the color an account of p takes: the first auto color no other
// account of p uses, or the least used one once all are taken.
func freeColor(accounts []domain.AgentAccount, p domain.AgentAccountProvider, id string) string {
	used := make(map[string]int, len(domain.AgentAccountAutoColors))
	for _, account := range accounts {
		if account.Provider == p && account.ID != id && account.Color != "" {
			used[account.Color]++
		}
	}
	best := domain.AgentAccountAutoColors[0]
	for _, color := range domain.AgentAccountAutoColors {
		if used[color] < used[best] {
			best = color
		}
	}
	return best
}

// pickColor is the color account id of p is saved with: color when no other
// account of p uses it, or a free one when color is empty. Callers hold
// identityMu, so two accounts cannot take the same color at once.
func pickColor(accounts []domain.AgentAccount, p domain.AgentAccountProvider, id, color string) (string, error) {
	if color == "" {
		return freeColor(accounts, p, id), nil
	}
	if !domain.ValidAgentAccountColor(color) {
		return "", ports.ErrAgentAccountColorInvalid
	}
	for _, account := range accounts {
		if account.Provider == p && account.ID != id && account.Color == color {
			return "", ports.ErrAgentAccountColorTaken
		}
	}
	return color, nil
}

// saveIdentity writes an account's name and color: a "This computer" account's
// to its own table, since it has no saved account row, and to the cache of it.
func (s *Service) saveIdentity(ctx context.Context, account domain.AgentAccount, name, color string) error {
	if !account.Device() {
		return s.store.UpdateAgentAccountIdentity(ctx, account.ID, name, color)
	}
	s.deviceLabelsMu.Lock()
	defer s.deviceLabelsMu.Unlock()
	if err := s.store.SetDeviceAgentAccountIdentity(ctx, account.ID, name, color); err != nil {
		return err
	}
	if s.deviceLabels != nil {
		s.deviceLabels[account.ID] = domain.AgentAccountLabel{Name: name, Color: color}
	}
	return nil
}

// deviceAccountLabels is the "This computer" accounts' names and colors, read
// from the store the first time and kept after. The write holds the same lock,
// so a read never caches a label a concurrent save is replacing.
func (s *Service) deviceAccountLabels(ctx context.Context) (map[string]domain.AgentAccountLabel, error) {
	s.deviceLabelsMu.Lock()
	defer s.deviceLabelsMu.Unlock()
	if s.deviceLabels == nil {
		labels, err := s.store.ListDeviceAgentAccountIdentities(ctx)
		if err != nil {
			return nil, err
		}
		s.deviceLabels = labels
	}
	out := make(map[string]domain.AgentAccountLabel, len(s.deviceLabels))
	for id, label := range s.deviceLabels {
		out[id] = label
	}
	return out, nil
}

// maxAccountName bounds the name a user gives an account.
const maxAccountName = 80

// UpdateIdentity renames an account and sets its color. A nil field is left as
// it is; an empty name falls back to the account's email in the app, and an
// empty color takes the first free one. A color another account of the
// provider uses is ErrAgentAccountColorTaken. The name is the account's label.
func (s *Service) UpdateIdentity(ctx context.Context, id string, name, color *string) (AccountView, error) {
	if color != nil && *color != "" && !domain.ValidAgentAccountColor(*color) {
		return AccountView{}, ports.ErrAgentAccountColorInvalid
	}
	if err := s.writeIdentity(ctx, id, name, color); err != nil {
		return AccountView{}, err
	}
	return s.view(ctx, id)
}

// writeIdentity reads the account and writes its merged name and color under
// identityMu, so two partial updates never write back a field the other just
// changed. The slower view refresh runs after the lock is released.
func (s *Service) writeIdentity(ctx context.Context, id string, name, color *string) error {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	accounts, err := s.accounts(ctx)
	if err != nil {
		return err
	}
	account, ok := accountByID(accounts, id)
	if !ok {
		return ports.ErrAgentAccountUnknown
	}
	newName, newColor := account.Label, account.Color
	if name != nil {
		newName = cleanAccountName(*name)
	}
	if color != nil && *color != account.Color {
		if newColor, err = pickColor(accounts, account.Provider, id, *color); err != nil {
			return err
		}
	}
	return s.saveIdentity(ctx, account, newName, newColor)
}

func accountByID(accounts []domain.AgentAccount, id string) (domain.AgentAccount, bool) {
	for _, account := range accounts {
		if account.ID == id {
			return account, true
		}
	}
	return domain.AgentAccount{}, false
}

// view is the account's entry in the account list.
func (s *Service) view(ctx context.Context, id string) (AccountView, error) {
	views, err := s.List(ctx, false)
	if err != nil {
		return AccountView{}, err
	}
	for _, view := range views {
		if view.Account.ID == id {
			return view, nil
		}
	}
	return AccountView{}, ports.ErrAgentAccountUnknown
}

// cleanAccountName collapses whitespace and bounds the name's length.
func cleanAccountName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if runes := []rune(name); len(runes) > maxAccountName {
		name = strings.TrimSpace(string(runes[:maxAccountName]))
	}
	return name
}
