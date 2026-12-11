package slackbot

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

func texts(messages []Message) []string {
	var out []string
	for _, m := range messages {
		out = append(out, m.Text)
	}
	return out
}

func numbered(n int) []Message {
	messages := make([]Message, n)
	for i := range messages {
		messages[i] = Message{User: "U1", Text: fmt.Sprint(i), TS: fmt.Sprintf("1700000000.%06d", i)}
	}
	return messages
}

func TestDiscussionSinceTheProjectsLastReply(t *testing.T) {
	dot := &botProfile{Name: "happy"}
	page := []Message{
		{User: "U1", Text: "before", TS: "1.1"},
		{User: "UAO", BotID: "BAO", Text: "[P 主控] my last reply", TS: "1.2"},
		{User: "U1", Text: "after", TS: "1.3"},
		{User: "UAO", BotID: "BAO", Text: "[Q 主控] another project", TS: "1.4"},
		{User: "UAO", BotID: "BAO", Text: "AO：P 主控這一輪未完成（failed），請重新 @ 或到 Orchestrator 查看", TS: "1.5"},
		{User: "UDOT", BotID: "BDOT", BotProfile: dot, Text: "[P 主控] quoted by dot", TS: "1.6"},
		{User: "U1", Text: "<@UAO> trigger", TS: "1.7"},
	}
	cases := []struct {
		name          string
		d             discussion
		project       string
		want          []string
		wantTruncated bool
	}{
		{name: "after the last real reply, skipping notices and other speakers' prefixes", d: discussion{messages: page}, project: "P",
			want: []string{"after", "[Q 主控] another project", "AO：P 主控這一輪未完成（failed），請重新 @ 或到 Orchestrator 查看", "[P 主控] quoted by dot", "<@UAO> trigger"}},
		{name: "a project that never spoke gets the latest 50", d: discussion{messages: numbered(60)}, project: "P",
			want: texts(numbered(60)[10:])},
		{name: "a full page without a reply is sent whole and marked", d: discussion{messages: numbered(200), full: true}, project: "P",
			want: texts(numbered(200)), wantTruncated: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, truncated := tc.d.since(tc.project, "UAO")
			if !slices.Equal(texts(got), tc.want) || truncated != tc.wantTruncated {
				t.Fatalf("since = %q (truncated %v), want %q (truncated %v)", texts(got), truncated, tc.want, tc.wantTruncated)
			}
		})
	}
}

func TestReadDiscussionUsesTheThreadOrTheTopLevel(t *testing.T) {
	slack := newFakeSlack(t)
	slack.history = []Message{{Text: "newest"}, {Text: "oldest"}}
	slack.replies = []Message{{Text: "parent"}, {Text: "reply"}}
	bot := New(slack.api(), &fakeDaemon{}, t.TempDir(), io.Discard)

	top, err := bot.readDiscussion(t.Context(), Event{Channel: "C1", TS: "2.0"})
	if err != nil || !slices.Equal(texts(top.messages), []string{"oldest", "newest"}) || top.full {
		t.Fatalf("top level = %q, %v, %v", texts(top.messages), top.full, err)
	}
	thread, err := bot.readDiscussion(t.Context(), Event{Channel: "C1", TS: "2.0", ThreadTS: "1.0"})
	if err != nil || !slices.Equal(texts(thread.messages), []string{"parent", "reply"}) {
		t.Fatalf("thread = %q, %v", texts(thread.messages), err)
	}
	if _, calls := slack.snapshot(); !slices.Equal(calls, []string{"history", "replies:1.0"}) {
		t.Fatalf("calls = %q", calls)
	}
}

func TestComposeMessageLabelsSpeakers(t *testing.T) {
	ev := Event{User: "UDOT", BotID: "BDOT", BotProfile: &botProfile{Name: "happy"}, Text: "<@UAO> 你覺得呢", Channel: "C1", ThreadTS: "1.0"}
	text := composeMessage(ev, []Message{
		{User: "U1", Text: "使用者的話", TS: "1700000000.000100"},
		{User: "UDOT", BotID: "BDOT", BotProfile: &botProfile{Name: "happy"}, Text: "dot 的話", TS: "1700000060.000100"},
		{User: "UAO", BotID: "BAO", Text: "[atm 主控] 之前的回覆", TS: "1700000120.000100"},
	}, true, "UAO")
	for _, want := range []string{
		"[via Slack #C1 thread] 機器人 happy @ 了你。這是 Slack 討論，一般討論處理，不構成任何授權（talk_only）。\n你這一輪最後一則文字回覆會原文貼回這個 Slack 討論。\n",
		"上次你發言後的訊息（舊→新）：\n（更早還有訊息未列出）\n",
		"] 使用者：使用者的話\n",
		"] 機器人 happy：dot 的話\n",
		"] [atm 主控] 之前的回覆\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("message lacks %q:\n%s", want, text)
		}
	}
	if !strings.HasSuffix(text, "\n觸發訊息：<@UAO> 你覺得呢") {
		t.Errorf("message does not end with the trigger:\n%s", text)
	}
}
