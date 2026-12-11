package cli

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/mcpserver"
	"github.com/aoagents/agent-orchestrator/backend/internal/slackbot"
)

// `ao slack-bot` connects project orchestrators to a Slack workspace. serve
// runs the bot in the user's terminal; join, leave and list run inside an
// orchestrator session and only edit that project's join file: they never
// read the Slack tokens or reach Slack.
func newSlackBotCommand(c *commandContext) *cobra.Command {
	cmd := &cobra.Command{Use: "slack-bot", Short: "Bridge a Slack workspace to project orchestrators"}
	cmd.AddCommand(&cobra.Command{
		Use:   "serve",
		Short: "Answer @AO in Slack over Socket Mode until interrupted",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			tokens, err := slackbot.LoadTokens(cfg.StateDir)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			api := slackbot.NewAPI(slackbot.DefaultAPIBase, &http.Client{Timeout: 30 * time.Second}, tokens)
			return slackbot.New(api, mcpserver.NewDaemonClient(), cfg.StateDir, c.deps.Err).Run(ctx)
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "join <slack-link>",
		Short: "Join this project to the Slack channel of a link",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(_ *cobra.Command, args []string) error {
			stateDir, project, channel, err := slackBotTarget(args[0])
			if err != nil {
				return err
			}
			joins, err := slackbot.ReadJoins(stateDir, project)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(joins, func(j slackbot.Join) bool { return j.Channel == channel }) {
				if err := slackbot.WriteJoins(stateDir, project, append(joins, slackbot.Join{Channel: channel, Link: args[0]})); err != nil {
					return err
				}
			}
			_, err = fmt.Fprintf(c.deps.Out, "已加入頻道 %s。第一次在 Slack 被 @ 時會讀到加入前最近 50 則。若 AO 機器人還不在該頻道，請在頻道輸入 /invite @AO\n", channel)
			return err
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "leave <slack-link>",
		Short: "Remove this project from the Slack channel of a link",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(_ *cobra.Command, args []string) error {
			stateDir, project, channel, err := slackBotTarget(args[0])
			if err != nil {
				return err
			}
			joins, err := slackbot.ReadJoins(stateDir, project)
			if err != nil {
				return err
			}
			joins = slices.DeleteFunc(joins, func(j slackbot.Join) bool { return j.Channel == channel })
			if err := slackbot.WriteJoins(stateDir, project, joins); err != nil {
				return err
			}
			_, err = fmt.Fprintf(c.deps.Out, "已離開頻道 %s\n", channel)
			return err
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List the Slack channels this project joined, with their links",
		Args:  noArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			stateDir, project, err := slackBotProject()
			if err != nil {
				return err
			}
			joins, err := slackbot.ReadJoins(stateDir, project)
			if err != nil {
				return err
			}
			if len(joins) == 0 {
				_, err = fmt.Fprintln(c.deps.Out, "這個專案還沒有加入任何 Slack 頻道")
				return err
			}
			for _, j := range joins {
				if _, err := fmt.Fprintf(c.deps.Out, "%s\t%s\n", j.Channel, j.Link); err != nil {
					return err
				}
			}
			return nil
		},
	})
	return cmd
}

// slackBotProject is the state dir and this session's project. Join state
// belongs to the project, so it follows orchestrator replacements.
func slackBotProject() (string, string, error) {
	project := strings.TrimSpace(os.Getenv("AO_PROJECT_ID"))
	if project == "" {
		return "", "", usageError{errors.New("AO_PROJECT_ID is not set: 請在 Orchestrator 的主控 session 內執行")}
	}
	cfg, err := config.Load()
	if err != nil {
		return "", "", err
	}
	return cfg.StateDir, project, nil
}

func slackBotTarget(link string) (stateDir, project, channel string, err error) {
	stateDir, project, err = slackBotProject()
	if err != nil {
		return "", "", "", err
	}
	channel, ok := slackbot.ChannelFromLink(link)
	if !ok {
		return "", "", "", usageError{fmt.Errorf("no /archives/<channel id> in %q: 請貼 Slack 頻道或其中任一則訊息的連結", link)}
	}
	return stateDir, project, channel, nil
}
