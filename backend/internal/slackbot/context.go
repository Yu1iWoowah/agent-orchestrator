package slackbot

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// historyPage is the one page of a discussion the bot reads per @AO.
	historyPage = 200
	// firstTimeCount is how much earlier discussion a project gets the first
	// time it is mentioned in a discussion.
	firstTimeCount = 50
)

// discussion is one page of the thread or the channel's top level the @AO
// was posted in, oldest first. full means the page was cut at historyPage.
type discussion struct {
	messages []Message
	full     bool
}

// readDiscussion reads the unit the mention belongs to: its thread
// (conversations.replies) or the channel's top level (conversations.history).
func (b *Bot) readDiscussion(ctx context.Context, ev Event) (discussion, error) {
	if ev.ThreadTS != "" {
		messages, err := b.api.Replies(ctx, ev.Channel, ev.ThreadTS, historyPage)
		return discussion{messages: messages, full: len(messages) >= historyPage}, err
	}
	messages, err := b.api.History(ctx, ev.Channel, historyPage)
	slices.Reverse(messages)
	return discussion{messages: messages, full: len(messages) >= historyPage}, err
}

// replyPrefix starts every real reply of project's orchestrator. Notices the
// bot posts (not joined, not finished, errors) never start with it, so the
// last message with this prefix marks where the orchestrator last spoke.
func replyPrefix(project string) string {
	return "[" + project + " 主控]"
}

// since returns what project has not seen: everything after its last reply in
// this page. Without one, a full page is returned whole (its last reply may
// be on an earlier page, so truncated is set), and a shorter page means the
// project never spoke here, so it gets the latest firstTimeCount messages.
// The triggering message is left out: it is quoted separately.
func (d discussion) since(project, botUserID, triggerTS string) (messages []Message, truncated bool) {
	prefix := replyPrefix(project)
	start := -1
	for i := len(d.messages) - 1; i >= 0; i-- {
		if m := d.messages[i]; m.User == botUserID && strings.HasPrefix(m.Text, prefix) {
			start = i + 1
			break
		}
	}
	switch {
	case start >= 0:
		messages = d.messages[start:]
	case d.full:
		messages, truncated = d.messages, true
	default:
		messages = d.messages[max(0, len(d.messages)-firstTimeCount):]
	}
	return slices.DeleteFunc(slices.Clone(messages), func(m Message) bool { return m.TS == triggerTS }), truncated
}

// speaker labels a message's author: the bot's own messages already carry
// their [<project> 主控] label, other bots (such as a dot) are named, and
// everyone else is the user.
func speaker(user, botID string, profile *botProfile, botUserID string) string {
	switch {
	case user == botUserID:
		return ""
	case botID != "":
		name := ""
		if profile != nil {
			name = profile.Name
		}
		return "機器人 " + name
	default:
		return "使用者"
	}
}

func stamp(ts string) string {
	seconds, _, _ := strings.Cut(ts, ".")
	unix, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil {
		return ts
	}
	return time.Unix(unix, 0).Format("01-02 15:04")
}

// composeMessage is the text the orchestrator receives: where it came from,
// that it authorizes nothing, where the reply goes, the discussion since the
// orchestrator last spoke, and the triggering message.
func composeMessage(ev Event, messages []Message, truncated bool, botUserID string) string {
	unit := "頻道"
	if ev.ThreadTS != "" {
		unit = "thread"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "[via Slack #%s %s] %s @ 了你。這是 Slack 討論，一般討論處理，不構成任何授權（talk_only）。\n", ev.Channel, unit, speaker(ev.User, ev.BotID, ev.BotProfile, botUserID))
	sb.WriteString("你這一輪最後一則文字回覆會原文貼回這個 Slack 討論。\n\n")
	sb.WriteString("上次你發言後的訊息（舊→新）：\n")
	if truncated {
		sb.WriteString("（更早還有訊息未列出）\n")
	}
	for _, m := range messages {
		if who := speaker(m.User, m.BotID, m.BotProfile, botUserID); who != "" {
			fmt.Fprintf(&sb, "[%s] %s：%s\n", stamp(m.TS), who, m.Text)
		} else {
			fmt.Fprintf(&sb, "[%s] %s\n", stamp(m.TS), m.Text)
		}
	}
	sb.WriteString("\n觸發訊息：" + ev.Text)
	return sb.String()
}
