package slackbot

import (
	"context"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// postReply polls the conversation after the sequence it had before the send
// until turnID settles. There is no time limit: a queued turn waits for the
// orchestrator's current one, and every turn ends. The wait lives in memory
// only, so a restarted serve loses it and the user mentions AO again.
func (b *Bot) postReply(ctx context.Context, project, conversation, turnID string, after int64, say func(string)) {
	path := conversation + "?limit=500"
	if after > 0 {
		path = fmt.Sprintf("%s?afterSequence=%d&limit=500", conversation, after)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(b.poll):
		}
		var snapshot struct {
			Turns []struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"turns"`
			Messages []struct {
				TurnID           string `json:"turnId"`
				ConsumedByTurnID string `json:"consumedByTurnId"`
				Role             string `json:"role"`
				Text             string `json:"text"`
			} `json:"messages"`
		}
		if err := b.daemon.GetJSON(ctx, path, &snapshot); err != nil {
			if ctx.Err() == nil {
				say(fmt.Sprintf("AO：讀不到 %s 主控這一輪的回覆：%v", project, err))
			}
			return
		}
		state, found := "", false
		for _, turn := range snapshot.Turns {
			if turn.ID == turnID {
				state, found = turn.State, true
			}
		}
		if !found {
			// A message batched into, or steered into, another turn leaves the
			// turn list; follow the turn that consumed it. Without one there is
			// no outcome to wait for, so say the turn did not finish.
			next := ""
			for _, m := range snapshot.Messages {
				if m.TurnID == turnID && m.Role == string(domain.MessageRoleUser) {
					next = m.ConsumedByTurnID
				}
			}
			if next != "" {
				turnID = next
				continue
			}
		} else if !domain.TurnState(state).Terminal() {
			continue
		}
		text := ""
		for _, m := range snapshot.Messages {
			if m.TurnID == turnID && m.Role == string(domain.MessageRoleAssistant) {
				text = m.Text
			}
		}
		if (state == string(domain.TurnStateCompleted) || state == string(domain.TurnStateRecovered)) && text != "" {
			say(replyPrefix(project) + " " + text)
			return
		}
		// No [<project> 主控] prefix: this is not a reply, so the next mention
		// still reads from the orchestrator's last real reply and the
		// unanswered question reaches whoever is orchestrator then.
		say(fmt.Sprintf("AO：%s 主控這一輪未完成（%s），請重新 @ 或到 Orchestrator 查看", project, state))
		return
	}
}
