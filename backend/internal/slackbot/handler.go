package slackbot

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Daemon is the loopback daemon API (mcpserver.NewDaemonClient in production).
type Daemon interface {
	GetJSON(ctx context.Context, path string, out any) error
	PostJSON(ctx context.Context, path string, body, out any) error
}

// Bot answers @AO mentions for the projects that joined a channel.
type Bot struct {
	api       *API
	daemon    Daemon
	stateDir  string
	log       io.Writer
	poll      time.Duration
	botUserID string
}

// New returns a bot that reads joins from <stateDir>/slack-bot/joins.
func New(api *API, daemon Daemon, stateDir string, log io.Writer) *Bot {
	return &Bot{api: api, daemon: daemon, stateDir: stateDir, log: log, poll: 5 * time.Second}
}

// Run learns the bot's own user id and serves mentions until ctx ends.
func (b *Bot) Run(ctx context.Context) error {
	id, err := b.api.AuthTest(ctx)
	if err != nil {
		return err
	}
	b.botUserID = id
	return listen(ctx, b.api, b.log, func(ev Event) { go b.handleMention(ctx, ev) })
}

// handleMention answers one @AO: it picks the projects, reads the discussion
// once for all of them, and forwards to each project's orchestrator.
func (b *Bot) handleMention(ctx context.Context, ev Event) {
	if ev.User == b.botUserID {
		// The bot quoting itself would trigger itself.
		return
	}
	say := func(text string) {
		if err := b.api.PostMessage(ctx, ev.Channel, ev.ThreadTS, text); err != nil {
			_, _ = fmt.Fprintf(b.log, "slack-bot: post to %s: %v\n", ev.Channel, err)
		}
	}
	projects, err := b.chooseProjects(ctx, ev, say)
	if err != nil {
		say("AO：無法處理這則訊息：" + err.Error())
		return
	}
	if len(projects) == 0 {
		return
	}
	d, err := b.readDiscussion(ctx, ev)
	if err != nil {
		say("AO：無法讀取這個討論：" + err.Error())
		return
	}
	var wg sync.WaitGroup
	for _, project := range projects {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.forward(ctx, ev, project, d, say)
		}()
	}
	wg.Wait()
}

// chooseProjects returns the projects to send to. J is the set of projects
// that joined the channel; N is the project ids written in the message. Named
// projects that joined are sent to, the others get a notice. With no name, a
// single joined project is sent to, and none or several get a notice.
func (b *Bot) chooseProjects(ctx context.Context, ev Event, say func(string)) ([]string, error) {
	joined, err := joinedProjects(b.stateDir, ev.Channel)
	if err != nil {
		return nil, err
	}
	var list struct {
		Projects []struct {
			ID string `json:"id"`
		} `json:"projects"`
	}
	if err := b.daemon.GetJSON(ctx, "projects", &list); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(list.Projects))
	for _, p := range list.Projects {
		ids = append(ids, p.ID)
	}
	named := namedProjects(ev.Text, ids)
	if len(named) > 0 {
		var send []string
		for _, project := range named {
			if slices.Contains(joined, project) {
				send = append(send, project)
			} else {
				say(fmt.Sprintf("AO：%s 主控還沒加入這個討論。請在 Orchestrator 請 %s 主控加入，並附上這個討論的 Slack 連結", project, project))
			}
		}
		return send, nil
	}
	switch len(joined) {
	case 0:
		say("AO：這個討論還沒有主控加入。請在 Orchestrator 請主控加入，並附上這個討論的 Slack 連結")
	case 1:
		return joined, nil
	default:
		say(fmt.Sprintf("AO：這個討論有多位主控：%s，請指定專案，例如 @AO %s …", strings.Join(joined, "、"), joined[0]))
	}
	return nil, nil
}

// projectIDChars are the characters a project id may contain.
const projectIDChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-"

// namedProjects returns the project ids written as words in text, in order.
func namedProjects(text string, ids []string) []string {
	words := strings.FieldsFunc(text, func(r rune) bool { return !strings.ContainsRune(projectIDChars, r) })
	var named []string
	for _, word := range words {
		if slices.Contains(ids, word) && !slices.Contains(named, word) {
			named = append(named, word)
		}
	}
	return named
}

// currentOrchestrator is the project's newest live orchestrator, looked up on
// every mention so a replaced orchestrator is never used. Empty when none.
func (b *Bot) currentOrchestrator(ctx context.Context, project string) (string, error) {
	var list struct {
		Sessions []struct {
			ID        string    `json:"id"`
			CreatedAt time.Time `json:"createdAt"`
		} `json:"sessions"`
	}
	if err := b.daemon.GetJSON(ctx, "sessions?orchestratorOnly=true&active=true&project="+url.QueryEscape(project), &list); err != nil {
		return "", err
	}
	newest := ""
	var at time.Time
	for _, s := range list.Sessions {
		if newest == "" || s.CreatedAt.After(at) {
			newest, at = s.ID, s.CreatedAt
		}
	}
	return newest, nil
}

// forward sends the discussion to project's orchestrator as a human message of
// its own turn and posts the turn's reply back. A redelivered Slack event
// carries the same clientMessageId, so the daemon reports a duplicate instead
// of starting a second turn. Daemon errors become one line in the discussion.
func (b *Bot) forward(ctx context.Context, ev Event, project string, d discussion, say func(string)) {
	session, err := b.currentOrchestrator(ctx, project)
	if err != nil {
		say(fmt.Sprintf("AO：%s 主控沒有收到訊息：%v", project, err))
		return
	}
	if session == "" {
		say(fmt.Sprintf("AO：%s 目前沒有主控", project))
		return
	}
	conversation := "sessions/" + url.PathEscape(session) + "/conversation"
	var before struct {
		LatestSequence int64 `json:"latestSequence"`
	}
	if err := b.daemon.GetJSON(ctx, conversation+"?limit=1", &before); err != nil {
		say(fmt.Sprintf("AO：%s 主控沒有收到訊息：%v", project, err))
		return
	}
	messages, truncated := d.since(project, b.botUserID)
	body := struct {
		Text            string `json:"text"`
		ClientMessageID string `json:"clientMessageId"`
	}{composeMessage(ev, messages, truncated, b.botUserID), "slack:" + ev.Channel + ":" + ev.TS + ":" + project}
	var sent struct {
		TurnID    string `json:"turnId"`
		Duplicate bool   `json:"duplicate"`
	}
	if err := b.daemon.PostJSON(ctx, conversation+"/messages", body, &sent); err != nil {
		say(fmt.Sprintf("AO：%s 主控沒有收到訊息：%v", project, err))
		return
	}
	if sent.Duplicate {
		return
	}
	_, _ = fmt.Fprintf(b.log, "slack-bot: sent %s %s to %s (%s, turn %s)\n", ev.Channel, ev.TS, project, session, sent.TurnID)
	b.postReply(ctx, project, conversation, ev.Channel, sent.TurnID, before.LatestSequence, say)
}
