package slackbot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// postReply polls the conversation after the sequence it had before the send
// until turnID settles. There is no time limit: a queued turn waits for the
// orchestrator's current one, and every turn ends. The wait lives in memory
// only, so a restarted serve loses it and the user mentions AO again.
func (b *Bot) postReply(ctx context.Context, project, conversation, channel, turnID string, after int64, say func(string)) {
	path := conversation + "?limit=500"
	if after > 0 {
		path = fmt.Sprintf("%s?afterSequence=%d&limit=500", conversation, after)
	}
	answer := turnID // the turn whose outcome is posted; a batch moves it
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(b.poll):
		}
		var snapshot struct {
			Turns []struct {
				ID                string   `json:"id"`
				State             string   `json:"state"`
				BatchInputTurnIDs []string `json:"batchInputTurnIds"`
			} `json:"turns"`
			Messages []struct {
				TurnID string `json:"turnId"`
				Role   string `json:"role"`
				Text   string `json:"text"`
			} `json:"messages"`
		}
		if err := b.daemon.GetJSON(ctx, path, &snapshot); err != nil {
			if ctx.Err() == nil {
				say(fmt.Sprintf("AO：讀不到 %s 主控這一輪的回覆：%v", project, err))
			}
			return
		}
		state, found, next := "", false, ""
		var inputs []string
		for _, turn := range snapshot.Turns {
			if turn.ID == answer {
				state, found, inputs = turn.State, true, turn.BatchInputTurnIDs
			}
			if slices.Contains(turn.BatchInputTurnIDs, answer) {
				next = turn.ID
			}
		}
		if !found {
			// A message batched into, or steered into, another turn leaves the
			// turn list; follow the turn that consumed it. Without one there is
			// no outcome to wait for, so say the turn did not finish.
			if next != "" {
				answer = next
				continue
			}
		} else if !domain.TurnState(state).Terminal() {
			continue
		}
		text := ""
		for _, m := range snapshot.Messages {
			if m.TurnID == answer && m.Role == string(domain.MessageRoleAssistant) {
				text = m.Text
			}
		}
		if (state == string(domain.TurnStateCompleted) || state == string(domain.TurnStateRecovered)) && text != "" {
			// The reply answers the turn and every input batched into it; keep it
			// out of this channel unless each other turn's Slack message came from
			// here. The daemon keeps each message's clientMessageId, so this holds
			// across a serve restart. A turn missing from the newest page, or a page
			// that could not be read, cannot show the channel is shared.
			others := slices.DeleteFunc(append(inputs, answer), func(id string) bool { return id == turnID })
			if len(others) > 0 {
				var latest struct {
					Messages []struct {
						TurnID          string `json:"turnId"`
						Role            string `json:"role"`
						ClientMessageID string `json:"clientMessageId"`
					} `json:"messages"`
				}
				if err := b.daemon.GetJSON(ctx, conversation+"?limit=500", &latest); err != nil {
					say(fmt.Sprintf("AO：%s 主控這一輪已與其他訊息合併處理，請到 Orchestrator 查看", project))
					return
				}
				for _, id := range others {
					same := false
					for _, m := range latest.Messages {
						if m.TurnID == id && m.Role == string(domain.MessageRoleUser) {
							rest, slack := strings.CutPrefix(m.ClientMessageID, "slack:")
							from, _, _ := strings.Cut(rest, ":")
							same = !slack || from == channel
						}
					}
					if !same {
						say(fmt.Sprintf("AO：%s 主控這一輪已與其他訊息合併處理，請到 Orchestrator 查看", project))
						return
					}
				}
			}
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
