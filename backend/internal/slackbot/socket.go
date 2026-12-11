package slackbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"

	"github.com/coder/websocket"
)

// Event is the app_mention event the bot acts on.
type Event struct {
	Type       string      `json:"type"`
	User       string      `json:"user"`
	BotID      string      `json:"bot_id"`
	Text       string      `json:"text"`
	TS         string      `json:"ts"`
	ThreadTS   string      `json:"thread_ts"`
	Channel    string      `json:"channel"`
	BotProfile *botProfile `json:"bot_profile"`
}

type envelope struct {
	Type       string `json:"type"`
	EnvelopeID string `json:"envelope_id"`
	Payload    struct {
		Event Event `json:"event"`
	} `json:"payload"`
}

// listen keeps a Socket Mode connection open until ctx ends. Each connection
// comes from apps.connections.open; a disconnect envelope or a dropped
// connection opens a new one, because Slack refreshes connections every few
// hours. A failing apps.connections.open ends listen: it is not retried.
func listen(ctx context.Context, api *API, log io.Writer, handle func(Event)) error {
	for {
		wsURL, err := api.OpenConnection(ctx)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Ctrl-C stops serve; it is not a failure.
		}
		if err != nil {
			return err
		}
		err = connect(ctx, wsURL, log, handle)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Ctrl-C stops serve; it is not a failure.
		}
		if err != nil {
			_, _ = fmt.Fprintf(log, "slack-bot: Socket Mode connection ended (%v); reconnecting\n", err)
		} else {
			_, _ = fmt.Fprintln(log, "slack-bot: Slack asked to reconnect; reconnecting")
		}
	}
}

// connect reads one connection until Slack sends disconnect (nil) or the
// connection fails. Every envelope with an id is acknowledged before its
// event is handed off, so Slack does not redeliver it.
func connect(ctx context.Context, wsURL string, log io.Writer, handle func(Event)) error {
	conn, response, err := websocket.Dial(ctx, wsURL, nil)
	if response != nil && response.Body != nil {
		defer func() { _ = response.Body.Close() }()
	}
	if err != nil {
		// The URL carries a connection ticket; keep it out of the log.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("dial: %w", err)
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(1 << 20)
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var env envelope
		if err := json.Unmarshal(data, &env); err != nil {
			_, _ = fmt.Fprintf(log, "slack-bot: ignoring undecodable Socket Mode frame: %v\n", err)
			continue
		}
		if env.EnvelopeID != "" {
			ack, _ := json.Marshal(map[string]string{"envelope_id": env.EnvelopeID})
			if err := conn.Write(ctx, websocket.MessageText, ack); err != nil {
				return err
			}
		}
		switch env.Type {
		case "hello":
			_, _ = fmt.Fprintln(log, "slack-bot: connected to Slack")
		case "disconnect":
			return nil
		case "events_api":
			if env.Payload.Event.Type == "app_mention" {
				handle(env.Payload.Event)
			}
		}
	}
}
