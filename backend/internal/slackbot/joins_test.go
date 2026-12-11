package slackbot

import "testing"

func TestChannelFromLink(t *testing.T) {
	cases := []struct {
		name, link, want string
		ok               bool
	}{
		{"channel", "https://ws.slack.com/archives/C0CRAQGHEF9", "C0CRAQGHEF9", true},
		{"top-level message", "https://ws.slack.com/archives/C0CRAQGHEF9/p1765473631000200", "C0CRAQGHEF9", true},
		{"thread reply", "https://ws.slack.com/archives/C0CRAQGHEF9/p1765473700000300?thread_ts=1765473631.000200&cid=C0CRAQGHEF9", "C0CRAQGHEF9", true},
		{"channel name", "#ao-test", "", false},
		{"no channel id", "https://ws.slack.com/archives/", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ChannelFromLink(tc.link)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("ChannelFromLink(%q) = %q, %v; want %q, %v", tc.link, got, ok, tc.want, tc.ok)
			}
		})
	}
}
