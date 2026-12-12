package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/slackbot"
)

func TestSlackBotServeWithoutTokenFileNamesOnlyThePath(t *testing.T) {
	cfg := setConfigEnv(t)
	stdout, stderr, err := executeCLI(t, Deps{}, "slack-bot", "serve")
	path := slackbot.TokensPath(cfg.dataDir)
	if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), path) || stdout != "" || stderr != "" {
		t.Fatalf("err = %v (exit %d), stdout = %q, stderr = %q; want exit 1 naming %s", err, ExitCode(err), stdout, stderr, path)
	}
}

func TestSlackBotJoinListLeave(t *testing.T) {
	cfg := setConfigEnv(t)
	t.Setenv("AO_PROJECT_ID", "agent-orchestrator")
	thread := "https://ws.slack.com/archives/C0CRAQGHEF9/p1765473700000300?thread_ts=1765473631.000200&cid=C0CRAQGHEF9"
	message := "https://ws.slack.com/archives/C0CRAQGHEF9/p1765473631000200"

	stdout, _, err := executeCLI(t, Deps{}, "slack-bot", "join", thread)
	want := "已加入頻道 C0CRAQGHEF9。第一次在 Slack 被 @ 時會讀到加入前最近 50 則。若 AO 機器人還不在該頻道，請在頻道輸入 /invite @AO\n"
	if err != nil || stdout != want {
		t.Fatalf("join: err = %v, stdout = %q", err, stdout)
	}
	if _, _, err := executeCLI(t, Deps{}, "slack-bot", "join", message); err != nil {
		t.Fatalf("second join of the same channel: %v", err)
	}
	stdout, _, err = executeCLI(t, Deps{}, "slack-bot", "list")
	if err != nil || stdout != "C0CRAQGHEF9\t"+thread+"\n" {
		t.Fatalf("list: err = %v, stdout = %q", err, stdout)
	}
	dir := filepath.Join(cfg.dataDir, "slack-bot", "joins")
	for path, mode := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "agent-orchestrator.json"): 0o600} {
		if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != mode) {
			t.Fatalf("%s: %v, %v; want %o", path, info.Mode(), err, mode)
		}
	}
	stdout, _, err = executeCLI(t, Deps{}, "slack-bot", "leave", message)
	if err != nil || stdout != "已離開頻道 C0CRAQGHEF9\n" {
		t.Fatalf("leave: err = %v, stdout = %q", err, stdout)
	}
	stdout, _, err = executeCLI(t, Deps{}, "slack-bot", "list")
	if err != nil || stdout != "這個專案還沒有加入任何 Slack 頻道\n" {
		t.Fatalf("list after leave: err = %v, stdout = %q", err, stdout)
	}
}

func TestSlackBotJoinUsageErrors(t *testing.T) {
	setConfigEnv(t)
	cases := []struct {
		name, project, link, want string
	}{
		{"outside an orchestrator session", "", "https://ws.slack.com/archives/C1", "AO_PROJECT_ID is not set"},
		{"a link without a channel id", "agent-orchestrator", "#ao-test", "no /archives/<channel id>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AO_PROJECT_ID", tc.project)
			_, _, err := executeCLI(t, Deps{}, "slack-bot", "join", tc.link)
			if ExitCode(err) != 2 || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v (exit %d), want exit 2 with %q", err, ExitCode(err), tc.want)
			}
		})
	}
}
