package slackbot

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

func mentionFrame(envelopeID, ts string) string {
	return `{"type":"events_api","envelope_id":"` + envelopeID + `","payload":{"event":{"type":"app_mention","user":"U1","text":"<@UAO> hi","ts":"` + ts + `","channel":"C1"}}}`
}

func TestListenAcksEveryEnvelopeAndReconnectsAfterDisconnect(t *testing.T) {
	slack := newFakeSlack(t)
	slack.connections = [][]string{
		{`{"type":"hello"}`, mentionFrame("e1", "1.1"), `{"type":"events_api","envelope_id":"e2","payload":{"event":{"type":"message"}}}`, `{"type":"disconnect","reason":"refresh_requested"}`},
		{`{"type":"hello"}`, mentionFrame("e3", "1.3")},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	events := make(chan Event, 4)
	done := make(chan error, 1)
	go func() {
		done <- listen(ctx, slack.api(), io.Discard, func(ev Event) { events <- ev })
	}()
	var got []string
	for len(got) < 2 {
		select {
		case ev := <-events:
			got = append(got, ev.TS)
		case <-ctx.Done():
			t.Fatalf("mentions handled = %q before timeout", got)
		}
	}
	// The last ack is written before the event is handed off; wait for the
	// server to record it.
	for {
		slack.mu.Lock()
		acks, opens := slices.Clone(slack.acks), slack.opens
		slack.mu.Unlock()
		if len(acks) == 3 {
			if !slices.Equal(acks, []string{"e1", "e2", "e3"}) || opens != 2 {
				t.Fatalf("acks = %q, opens = %d", acks, opens)
			}
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("acks = %q", acks)
		}
		time.Sleep(time.Millisecond)
	}
	if !slices.Equal(got, []string{"1.1", "1.3"}) {
		t.Fatalf("mentions = %q, want only the two app_mention events", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("listen after cancel = %v", err)
	}
}

func TestListenEndsWhenConnectionsOpenFails(t *testing.T) {
	slack := newFakeSlack(t)
	slack.openErr = "invalid_auth"
	err := listen(t.Context(), slack.api(), io.Discard, func(Event) { t.Error("no event expected") })
	if err == nil || !strings.Contains(err.Error(), "apps.connections.open: invalid_auth") || slack.opens != 1 {
		t.Fatalf("err = %v, opens = %d", err, slack.opens)
	}
}
