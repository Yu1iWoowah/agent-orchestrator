# ao slack-bot

Connect project orchestrators to a Slack workspace. The user runs `serve` in
their own terminal; it answers `@AO` mentions in Slack. An orchestrator joins
or leaves a Slack channel for its project with `join` and `leave`.

`join`, `leave` and `list` only edit this project's file under
`~/.ao/data/slack-bot/joins/`. They do not read the Slack tokens, call Slack, or
talk to `serve`, which rereads the files on every mention. Join state belongs
to the project, so it carries over when the orchestrator is replaced.

## Syntax

```
ao slack-bot join <slack-link>
ao slack-bot leave <slack-link>
ao slack-bot list
ao slack-bot serve
```

`<slack-link>` is a Slack "Copy link" of the channel or of any message in it,
including a thread reply. Only the channel id after `/archives/` is used, so
the whole channel is joined. A channel name such as `#ao-test` is not accepted:
ask the user for a link.

## Commands

| Command | What it does |
|---|---|
| `join <slack-link>` | Adds the link's channel to this project. Joining a channel twice keeps one entry. Prints `已加入頻道 <channel id>。第一次在 Slack 被 @ 時會讀到加入前最近 50 則。若 AO 機器人還不在該頻道，請在頻道輸入 /invite @AO`; pass that on to the user. |
| `leave <slack-link>` | Removes the link's channel from this project. Any link into the channel works. Prints `已離開頻道 <channel id>`. |
| `list` | Prints each joined channel id and the link it was joined with, one per line, tab separated. |
| `serve` | Runs the bot over Slack Socket Mode until Ctrl-C. Reads tokens only from `~/.ao/data/slack-bot/tokens.json`. For the user, not for agents: see `docs/slack-bot.md`. |

`join`, `leave` and `list` take the project from `AO_PROJECT_ID`, which every
Orchestrator session has.

## What the orchestrator then receives

When someone mentions `@AO` in a joined channel, the project's current
orchestrator gets a message starting with `[via Slack #<channel id> …]` holding
the discussion since its last reply there. Its last text reply in that turn is
posted back to the same Slack discussion as `[<project> 主控] <reply>`. Slack
messages never authorize anything.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | Done. |
| `1` | Runtime failure, such as an unreadable join file, a missing token file for `serve`, or Slack refusing `serve`'s connection. |
| `2` | Usage error: `AO_PROJECT_ID` is not set (run inside an orchestrator session), or the link has no `/archives/<channel id>`. |

## Examples

```bash
# The user asked to join a Slack discussion and pasted a link
ao slack-bot join "https://example.slack.com/archives/C0123ABCD/p1765473631000200"

# Which channels has this project joined? (for example after taking over)
ao slack-bot list

# Leave that channel
ao slack-bot leave "https://example.slack.com/archives/C0123ABCD"
```
