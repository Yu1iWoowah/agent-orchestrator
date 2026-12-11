// Package slackbot bridges a Slack workspace to project orchestrators: it
// receives @AO mentions over Socket Mode, forwards the discussion to the
// project's current orchestrator through the daemon, and posts the reply back.
// It binds no port; Slack is reached only by outbound HTTPS and WebSocket.
package slackbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// DefaultAPIBase is Slack's Web API root.
const DefaultAPIBase = "https://slack.com/api/"

// Tokens are the two Slack tokens the bot needs. They are read only from
// <DataDir>/slack-bot/tokens.json, never from flags or the environment.
type Tokens struct {
	AppToken string `json:"appToken"` // xapp-…, Socket Mode
	BotToken string `json:"botToken"` // Bot User OAuth Token, Web API
}

// TokensPath is where the user puts the token file.
func TokensPath(stateDir string) string {
	return filepath.Join(stateDir, "slack-bot", "tokens.json")
}

// LoadTokens reads the token file. Errors name the file only, never its content.
func LoadTokens(stateDir string) (Tokens, error) {
	path := TokensPath(stateDir)
	data, err := os.ReadFile(path) // #nosec G304 -- fixed file under the AO state dir.
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Tokens{}, fmt.Errorf("slack token file %s does not exist; create it as described in docs/slack-bot.md", path)
		}
		return Tokens{}, fmt.Errorf("read Slack token file %s: %w", path, errors.Unwrap(err))
	}
	var tokens Tokens
	if json.Unmarshal(data, &tokens) != nil || strings.TrimSpace(tokens.AppToken) == "" || strings.TrimSpace(tokens.BotToken) == "" {
		return Tokens{}, fmt.Errorf("slack token file %s must be JSON with non-empty appToken and botToken", path)
	}
	return tokens, nil
}

// API calls the Slack Web API methods the bot uses.
type API struct {
	Base   string
	HTTP   *http.Client
	tokens Tokens
}

// NewAPI returns a client for base (DefaultAPIBase in production).
func NewAPI(base string, httpClient *http.Client, tokens Tokens) *API {
	return &API{Base: base, HTTP: httpClient, tokens: tokens}
}

// Message is a Slack message as conversations.history/replies return it.
type Message struct {
	User       string      `json:"user"`
	BotID      string      `json:"bot_id"`
	Text       string      `json:"text"`
	TS         string      `json:"ts"`
	ThreadTS   string      `json:"thread_ts"`
	BotProfile *botProfile `json:"bot_profile"`
}

type botProfile struct {
	Name string `json:"name"`
}

// call POSTs form params to a Web API method with token as a bearer header.
// Slack's ok:false and HTTP 429 become errors; nothing is retried.
func (a *API) call(ctx context.Context, token, method string, params url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.Base+method, strings.NewReader(params.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := a.HTTP.Do(req) // #nosec G704 -- fixed Slack API base.
	if err != nil {
		return fmt.Errorf("slack %s: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("slack %s: rate limited (retry after %ss)", method, resp.Header.Get("Retry-After"))
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("slack %s: HTTP %d", method, resp.StatusCode)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return fmt.Errorf("slack %s: decode response: %w", method, err)
	}
	var status struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return fmt.Errorf("slack %s: decode response: %w", method, err)
	}
	if !status.OK {
		return fmt.Errorf("slack %s: %s", method, status.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// OpenConnection asks for a Socket Mode WebSocket URL (apps.connections.open).
func (a *API) OpenConnection(ctx context.Context) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if err := a.call(ctx, a.tokens.AppToken, "apps.connections.open", url.Values{}, &out); err != nil {
		return "", err
	}
	return out.URL, nil
}

// AuthTest returns the bot's own user id (auth.test).
func (a *API) AuthTest(ctx context.Context) (string, error) {
	var out struct {
		UserID string `json:"user_id"`
	}
	if err := a.call(ctx, a.tokens.BotToken, "auth.test", url.Values{}, &out); err != nil {
		return "", err
	}
	return out.UserID, nil
}

// History returns up to limit top-level channel messages, newest first.
func (a *API) History(ctx context.Context, channel string, limit int) ([]Message, error) {
	var out struct {
		Messages []Message `json:"messages"`
	}
	err := a.call(ctx, a.tokens.BotToken, "conversations.history", url.Values{"channel": {channel}, "limit": {strconv.Itoa(limit)}}, &out)
	return out.Messages, err
}

// Replies returns up to limit messages of a thread, parent first.
func (a *API) Replies(ctx context.Context, channel, threadTS string, limit int) ([]Message, error) {
	var out struct {
		Messages []Message `json:"messages"`
	}
	err := a.call(ctx, a.tokens.BotToken, "conversations.replies", url.Values{"channel": {channel}, "ts": {threadTS}, "limit": {strconv.Itoa(limit)}}, &out)
	return out.Messages, err
}

// PostMessage posts text to a channel, inside threadTS when it is set.
func (a *API) PostMessage(ctx context.Context, channel, threadTS, text string) error {
	params := url.Values{"channel": {channel}, "text": {text}}
	if threadTS != "" {
		params.Set("thread_ts", threadTS)
	}
	return a.call(ctx, a.tokens.BotToken, "chat.postMessage", params, nil)
}
