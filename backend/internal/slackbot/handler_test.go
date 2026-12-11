package slackbot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeSlack is a Slack Web API and Socket Mode endpoint on httptest.
type fakeSlack struct {
	srv *httptest.Server

	mu           sync.Mutex
	openErr      string
	opens        int
	history      []Message // newest first, as conversations.history returns
	replies      []Message // parent first, as conversations.replies returns
	historyCalls []string
	posts        []post
	acks         []string
	// connections lists the frames each Socket Mode connection sends, in order;
	// after an events_api frame the server waits for its ack.
	connections [][]string
}

type post struct{ channel, thread, text string }

func newFakeSlack(t *testing.T) *fakeSlack {
	t.Helper()
	f := &fakeSlack{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlack) api() *API {
	return NewAPI(f.srv.URL+"/", f.srv.Client(), Tokens{AppToken: "xapp-test", BotToken: "xoxb-test"})
}

func (f *fakeSlack) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/ws" {
		f.serveSocket(w, r)
		return
	}
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := map[string]any{"ok": true}
	switch r.URL.Path {
	case "/apps.connections.open":
		f.opens++
		if f.openErr != "" {
			reply = map[string]any{"ok": false, "error": f.openErr}
		} else {
			reply["url"] = "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/ws"
		}
	case "/auth.test":
		reply["user_id"] = "UAO"
	case "/conversations.history":
		f.historyCalls = append(f.historyCalls, "history")
		reply["messages"] = f.history
	case "/conversations.replies":
		f.historyCalls = append(f.historyCalls, "replies:"+r.Form.Get("ts"))
		reply["messages"] = f.replies
	case "/chat.postMessage":
		f.posts = append(f.posts, post{r.Form.Get("channel"), r.Form.Get("thread_ts"), r.Form.Get("text")})
	default:
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(reply)
}

func (f *fakeSlack) serveSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	f.mu.Lock()
	n := f.opens - 1
	var frames []string
	if n < len(f.connections) {
		frames = f.connections[n]
	}
	f.mu.Unlock()
	for _, frame := range frames {
		if err := conn.Write(r.Context(), websocket.MessageText, []byte(frame)); err != nil {
			return
		}
		if strings.Contains(frame, `"envelope_id"`) {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var ack struct {
				EnvelopeID string `json:"envelope_id"`
			}
			_ = json.Unmarshal(data, &ack)
			f.mu.Lock()
			f.acks = append(f.acks, ack.EnvelopeID)
			f.mu.Unlock()
		}
	}
	// Hold the connection open until the client goes away.
	_, _, _ = conn.Read(r.Context())
}

func (f *fakeSlack) snapshot() (posts []post, historyCalls []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posts), slices.Clone(f.historyCalls)
}

// fakeDaemon answers the daemon routes the bot calls.
type fakeDaemon struct {
	mu       sync.Mutex
	sessions map[string][]fakeSession // by project
	sendErr  error
	// states are the turn states successive polls report; the last repeats.
	states []string
	polls  int
	paths  []string
	sent   []sentMessage
}

type fakeSession struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
}

type sentMessage struct {
	session, text, clientMessageID string
}

func respond(out, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (d *fakeDaemon) GetJSON(_ context.Context, path string, out any) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.paths = append(d.paths, path)
	switch {
	case path == "projects":
		return respond(out, map[string]any{"projects": []map[string]string{{"id": "agent-orchestrator"}, {"id": "atm"}, {"id": "other"}}})
	case strings.HasPrefix(path, "sessions?"):
		query, _ := url.ParseQuery(strings.TrimPrefix(path, "sessions?"))
		return respond(out, map[string]any{"sessions": d.sessions[query.Get("project")]})
	case strings.HasSuffix(path, "/conversation?limit=1"):
		return respond(out, map[string]any{"latestSequence": 10})
	default:
		session := strings.TrimPrefix(strings.Split(path, "/conversation")[0], "sessions/")
		state := "completed"
		if len(d.states) > 0 {
			state = d.states[min(d.polls, len(d.states)-1)]
		}
		d.polls++
		turn := "turn-" + session
		return respond(out, map[string]any{
			"turns": []map[string]string{{"id": "turn-earlier", "state": "completed"}, {"id": turn, "state": state}},
			"messages": []map[string]any{
				{"turnId": turn, "role": "user", "text": "question"},
				{"turnId": turn, "role": "assistant", "text": "working on it"},
				{"turnId": "turn-earlier", "role": "assistant", "text": "another turn"},
				{"turnId": turn, "role": "assistant", "text": "answer from " + session},
			},
		})
	}
}

func (d *fakeDaemon) PostJSON(_ context.Context, path string, body, out any) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sendErr != nil {
		return d.sendErr
	}
	var req struct {
		Text            string `json:"text"`
		ClientMessageID string `json:"clientMessageId"`
	}
	if err := respond(&req, body); err != nil {
		return err
	}
	session := strings.TrimSuffix(strings.TrimPrefix(path, "sessions/"), "/conversation/messages")
	d.sent = append(d.sent, sentMessage{session, req.Text, req.ClientMessageID})
	return respond(out, map[string]any{"turnId": "turn-" + session, "state": "running"})
}

func newTestBot(t *testing.T, slack *fakeSlack, daemon *fakeDaemon, joins map[string][]string) *Bot {
	t.Helper()
	stateDir := t.TempDir()
	for project, channels := range joins {
		var list []Join
		for _, channel := range channels {
			list = append(list, Join{Channel: channel, Link: "https://ws.slack.com/archives/" + channel})
		}
		if err := WriteJoins(stateDir, project, list); err != nil {
			t.Fatal(err)
		}
	}
	bot := New(slack.api(), daemon, stateDir, io.Discard)
	bot.botUserID = "UAO"
	bot.poll = time.Millisecond
	return bot
}

func TestHandleMentionChoosesJoinedAndNamedProjects(t *testing.T) {
	old := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	sessions := map[string][]fakeSession{
		"agent-orchestrator": {{ID: "ao-1", CreatedAt: old}, {ID: "ao-2", CreatedAt: old.Add(time.Hour)}},
		"atm":                {{ID: "atm-1", CreatedAt: old}},
	}
	cases := []struct {
		name        string
		user        string
		text        string
		joins       map[string][]string
		wantSent    []string // sessions, sorted
		wantPosts   []string // texts, sorted
		wantHistory int
	}{
		{name: "the bot's own mention is skipped", user: "UAO", text: "<@UAO> [agent-orchestrator 主控] hi",
			joins: map[string][]string{"agent-orchestrator": {"C1"}}},
		{name: "no name and nobody joined", text: "<@UAO> hello",
			wantPosts: []string{"AO：這個討論還沒有主控加入。請在 Orchestrator 請主控加入，並附上這個討論的 Slack 連結"}},
		{name: "no name and a project of another channel", text: "<@UAO> hello", joins: map[string][]string{"atm": {"C2"}},
			wantPosts: []string{"AO：這個討論還沒有主控加入。請在 Orchestrator 請主控加入，並附上這個討論的 Slack 連結"}},
		{name: "no name and one joined project goes to its newest orchestrator", text: "<@UAO> hello",
			joins: map[string][]string{"agent-orchestrator": {"C2", "C1"}}, wantSent: []string{"ao-2"},
			wantPosts: []string{"[agent-orchestrator 主控] answer from ao-2"}, wantHistory: 1},
		{name: "no name and several joined projects", text: "<@UAO> hello",
			joins:     map[string][]string{"agent-orchestrator": {"C1"}, "atm": {"C1"}},
			wantPosts: []string{"AO：這個討論有多位主控：agent-orchestrator、atm，請指定專案，例如 @AO agent-orchestrator …"}},
		{name: "a named project that joined is sent, one that did not gets a notice", text: "<@UAO> atm、other 你們怎麼看",
			joins: map[string][]string{"agent-orchestrator": {"C1"}, "atm": {"C1"}}, wantSent: []string{"atm-1"},
			wantPosts: []string{"AO：other 主控還沒加入這個討論。請在 Orchestrator 請 other 主控加入，並附上這個討論的 Slack 連結", "[atm 主控] answer from atm-1"}, wantHistory: 1},
		{name: "two named joined projects each get one message from one history read", text: "<@UAO> agent-orchestrator atm 一起看看",
			joins: map[string][]string{"agent-orchestrator": {"C1"}, "atm": {"C1"}}, wantSent: []string{"ao-2", "atm-1"},
			wantPosts: []string{"[agent-orchestrator 主控] answer from ao-2", "[atm 主控] answer from atm-1"}, wantHistory: 1},
		{name: "a joined project without an orchestrator", text: "<@UAO> other",
			joins: map[string][]string{"other": {"C1"}}, wantPosts: []string{"AO：other 目前沒有主控"}, wantHistory: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slack := newFakeSlack(t)
			slack.history = []Message{{User: "U1", Text: tc.text, TS: "1700000100.000200"}, {User: "U1", Text: "earlier", TS: "1700000000.000100"}}
			daemon := &fakeDaemon{sessions: sessions}
			bot := newTestBot(t, slack, daemon, tc.joins)
			user := tc.user
			if user == "" {
				user = "U1"
			}
			bot.handleMention(t.Context(), Event{User: user, Text: tc.text, TS: "1700000100.000200", Channel: "C1"})

			posts, history := slack.snapshot()
			var texts []string
			for _, p := range posts {
				if p.channel != "C1" || p.thread != "" {
					t.Errorf("post went to %s/%s, want the channel's top level", p.channel, p.thread)
				}
				texts = append(texts, p.text)
			}
			slices.Sort(texts)
			if !slices.Equal(texts, tc.wantPosts) {
				t.Errorf("posts = %q, want %q", texts, tc.wantPosts)
			}
			var sent []string
			for _, m := range daemon.sent {
				sent = append(sent, m.session)
				project := strings.TrimSuffix(strings.TrimSuffix(m.session, "-1"), "-2")
				if project == "ao" {
					project = "agent-orchestrator"
				}
				if want := "slack:C1:1700000100.000200:" + project; m.clientMessageID != want {
					t.Errorf("clientMessageId = %q, want %q", m.clientMessageID, want)
				}
				if !strings.HasPrefix(m.text, "[via Slack #C1 頻道] 使用者 @ 了你。") || !strings.HasSuffix(m.text, "觸發訊息："+tc.text) {
					t.Errorf("message text = %q", m.text)
				}
			}
			slices.Sort(sent)
			if !slices.Equal(sent, tc.wantSent) {
				t.Errorf("sent to %q, want %q", sent, tc.wantSent)
			}
			if len(history) != tc.wantHistory {
				t.Errorf("history reads = %q, want %d", history, tc.wantHistory)
			}
			if tc.user == "UAO" && len(daemon.paths) != 0 {
				t.Errorf("own mention called the daemon: %q", daemon.paths)
			}
		})
	}
}

func TestHandleMentionReportsADaemonErrorInTheDiscussion(t *testing.T) {
	slack := newFakeSlack(t)
	daemon := &fakeDaemon{
		sessions: map[string][]fakeSession{"atm": {{ID: "atm-1"}}},
		sendErr:  errors.New("session is a terminal session (SESSION_MODE_MISMATCH)"),
	}
	bot := newTestBot(t, slack, daemon, map[string][]string{"atm": {"C1"}})
	bot.handleMention(t.Context(), Event{User: "U1", Text: "<@UAO> hi", TS: "1.2", Channel: "C1", ThreadTS: "1.0"})
	posts, history := slack.snapshot()
	want := []post{{"C1", "1.0", "AO：atm 主控沒有收到訊息：session is a terminal session (SESSION_MODE_MISMATCH)"}}
	if !slices.Equal(posts, want) || !slices.Equal(history, []string{"replies:1.0"}) {
		t.Fatalf("posts = %q, history = %q", posts, history)
	}
}
