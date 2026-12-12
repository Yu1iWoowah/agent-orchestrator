package slackbot

import (
	"slices"
	"testing"
)

func TestPostReplyWaitsForTheTurnAndPostsItsLastAnswer(t *testing.T) {
	cases := []struct {
		name   string
		states []string
		want   string
	}{
		{name: "completed posts the turn's last assistant text with the project label", states: []string{"queued", "running", "completed"},
			want: "[atm 主控] answer from atm-1"},
		{name: "recovered also counts as answered", states: []string{"running", "recovered"},
			want: "[atm 主控] answer from atm-1"},
		{name: "failed posts an unlabelled notice", states: []string{"running", "failed"},
			want: "AO：atm 主控這一輪未完成（failed），請重新 @ 或到 Orchestrator 查看"},
		{name: "interrupted posts an unlabelled notice", states: []string{"interrupted"},
			want: "AO：atm 主控這一輪未完成（interrupted），請重新 @ 或到 Orchestrator 查看"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slack := newFakeSlack(t)
			daemon := &fakeDaemon{states: tc.states}
			bot := newTestBot(t, slack, daemon, nil)
			var posted []string
			bot.postReply(t.Context(), "atm", "sessions/atm-1/conversation", "C1", "turn-atm-1", 10, func(text string) { posted = append(posted, text) })
			if !slices.Equal(posted, []string{tc.want}) {
				t.Fatalf("posted = %q, want %q", posted, tc.want)
			}
			if daemon.polls != len(tc.states) {
				t.Fatalf("polls = %d, want %d", daemon.polls, len(tc.states))
			}
			if want := "sessions/atm-1/conversation?afterSequence=10&limit=500"; daemon.paths[0] != want {
				t.Fatalf("poll path = %q, want %q", daemon.paths[0], want)
			}
		})
	}
}
