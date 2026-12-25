---
name: using-ao
description: "Use the Orchestrator `ao` CLI to manage workers, sessions, projects, messages, browser previews, and daemon control. Also covers first-time setup and importing existing agent sessions."
trigger: "Using the `ao` CLI, setting up Orchestrator for a user, importing existing agent sessions, or managing Orchestrator sessions, projects, messages, and browser previews."
---

# Orchestrator CLI Catalog

`ao` is a thin CLI over the local Orchestrator daemon. Every command is `ao <command> --help` for the authoritative flag list.

**Start here** when asked to set Orchestrator up or to hand it work: `ao setup --json` (one command to ready: daemon, agent, GitHub, project; exit `10` lists what a person must do in `next_actions`), then `ao task start "<brief>" --wait --json` (hands the task to the project's orchestrator and confirms it started), then, for a Chat orchestrator, `ao task wait <task-id> --until done --json` to wait for its result (it exits `2` for a terminal (TUI) task or on Orchestrator Cloud; use `ao task status <task-id> --json` to check once). Use `ao spawn` and `ao send` only for what these don't cover.

| Command | What it does | When to use | Details |
|---|---|---|---|
| `spawn` | Spawn a project worker, orchestrator, or projectless standalone worker | Starting a new task or issue | [commands/spawn.md](commands/spawn.md) |
| `subagent` | Start a helper on any agent in this session's folder, list them, and collect their results | Delegating a review, a search, or a second opinion without a new sidebar session | [commands/subagent.md](commands/subagent.md) |
| `task` | Hand a task to the project's orchestrator (or one worker) and report from the exit code whether it started | Sending a task from a script or an outside agent and confirming it really started | [commands/task.md](commands/task.md) |
| `session` | Manage agent sessions (list, kill, rename, restore, history, etc.) | Inspecting or controlling running/terminated sessions, or reading the full conversation after taking over from another agent | [commands/session.md](commands/session.md) |
| `account` | List Claude Code and Codex subscription accounts, set the default, show or move a session's account | Starting work on a specific account, or moving a session off an account that hit its limit | [commands/account.md](commands/account.md) |
| `agent` | Inspect installed harnesses and launch readiness | Choosing or diagnosing an agent harness | `ao agent ls --refresh` |
| `pr` | Merge a PR or resolve its review threads | Completing a reviewed change | [commands/pr.md](commands/pr.md) |
| `project` | Register, inspect, configure, or remove projects | Setting up or managing repos AO knows about | [commands/project.md](commands/project.md) |
| `automation` | Manage durable recurring session automations | Creating, editing, disabling, deleting, and inspecting scheduled runs | [commands/automation.md](commands/automation.md) |
| `orchestrator` | List orchestrators or accept and inspect a durable handoff | Replacing the current orchestrator and reading recovery/evidence receipts | [commands/orchestrator.md](commands/orchestrator.md) |
| `review` | Start, list, cancel, or submit AO's native reviewer for a worker's PR (default: this session) | Reviewing implementation PRs owned by AO workers. Use a normal review-only worker for someone else's PR | [commands/review.md](commands/review.md) |
| `send` | Send a message to a running agent session | Messaging a live agent; use `--steer` to correct it mid-turn | [commands/send.md](commands/send.md) |
| `report` | Persist a meaningful worker report | Completion, blockers, waits and outputs (V2: done, blocked, waiting; V1 also checkpoints) | [commands/report.md](commands/report.md) |
| `ask` | Create, inspect, revise, cancel or answer durable user questions | Explicit user decisions with grouped options and versioned answers | [commands/ask.md](commands/ask.md) |
| `follow-up` | Be woken later, when a worker reports or when a PR changes (V2 orchestrators) | Checking back on a worker at a set time, or watching a PR for replies, commits, CI or merge | [commands/follow-up.md](commands/follow-up.md) |
| `routine` | Add, list or remove scheduled orchestrator wakes (V2) | Only when the user asks for a recurring check, such as a morning brief | [commands/routine.md](commands/routine.md) |
| `artifact` | Register files in the artifact directory as deliverables | Making a finished file appear as one of the session's artifacts | [commands/artifact.md](commands/artifact.md) |
| `preview` | Start a session-owned app or open an exact URL/file | Running and showing the worker's relevant app, Markdown, HTML, PDF, or image | [commands/preview.md](commands/preview.md) |
| `pane` | Split this session's tabs in the desktop window and run commands in its terminal tabs (Developer Mode preview) | Putting a terminal, file or reviewer beside the chat, or running a command in a terminal the user can see | [commands/pane.md](commands/pane.md) |
| `render` | Show a self-contained HTML page inline in a chat thread | Answering with a chart, table, diagram, or mockup | [commands/render.md](commands/render.md) |
| `slack-bot` | Join or leave a Slack channel for this project, list joined channels, or run the Slack bot | The user asks you to join or leave a Slack discussion and gives a Slack link | [commands/slack-bot.md](commands/slack-bot.md) |
| `app` | Read consented local desktop structure and audit | Diagnosing the AO shell itself; requires native user consent | [commands/app.md](commands/app.md) |
| `media` | Post a photo or video inline in a chat thread | Showing a screenshot, photo, or video recording in chat | [commands/media.md](commands/media.md) |
| `computer` | List and call the session’s desktop tools | Inspect windows and interact with native apps | [commands/cua.md](commands/cua.md) |
| `browser` | Inspect and control the session's shared live browser | Verifying a web app through snapshots, interactions, waits, screenshots, console, and errors; `batch` runs a known multi-step flow in one call | [commands/browser.md](commands/browser.md) |
| `browser` (remote host) | Drive the host's shared remote Chromium, used when `AO_AGENT_BROWSER_URL` is set | Same browser verification on a self-hosted remote host; one browser is shared across sessions | [commands/browser-remote.md](commands/browser-remote.md) |
| `remote-host` | Link this machine to the user's Orchestrator account, or turn its remote access on or off | Setting up a VM or other headless machine so the user's desktops and phones can use it | [commands/remote-host.md](commands/remote-host.md) |
| `start` | Fetch (if needed) and open the Orchestrator desktop app | Launching the app | [commands/start.md](commands/start.md) |
| `stop` | Stop the Orchestrator daemon | Shutting down Orchestrator | [commands/stop.md](commands/stop.md) |
| `serve` | Run the Orchestrator daemon without the desktop app, or reuse the running one | Starting Orchestrator headless (servers, scripts, setting up for a user) | [commands/serve.md](commands/serve.md) |
| `service` | Install, check, or remove a user service that keeps `ao serve` running across reboots | Keeping Orchestrator running without the app | [commands/service.md](commands/service.md) |
| `setup` | Start the daemon, check the agent and GitHub, and register the project in one command; optionally start a first task | Setting up Orchestrator for a user | [commands/setup.md](commands/setup.md) |
| `status` | Show daemon status | Verifying the daemon is up and healthy | [commands/status.md](commands/status.md) |
| `doctor` | Run local health checks | Diagnosing Orchestrator setup problems | [commands/doctor.md](commands/doctor.md) |
| `import` | Import projects from a legacy Orchestrator install | Migrating from the old flat-file store | [commands/import.md](commands/import.md) |
| `version` | Print version information | Checking installed version | - |
| `completion` | Generate shell completion scripts | Setting up tab completion | - |

## Conventions

- When the user asks you to set up Orchestrator, add their first project, or get them started, read [commands/setup.md](commands/setup.md) first and follow it: run `ao setup` when it is available.
- For importing existing agent conversations from outside Orchestrator, read [commands/import.md](commands/import.md). This includes Claude Code and Codex terminal sessions.
- Every `ao` command accepts `--json`: it prints one JSON value on stdout (`ao serve --foreground` can exit with none; use `ao serve --json`), and a failure prints `{"error": {"message", "code", "requestId", "exitCode", "hint", "suggestions"}}` on one line of stderr. Interactive commands, command groups and internal processes refuse it with exit 2.
- To wait for another session, run `ao session wait <id>` once after `ao spawn`, not a loop of `ao session get`. To message a session and wait for its reply, run `ao send --wait --json` on a session that is idle (the result holds the reply as `reply`): if the session is in the middle of a turn, the command refuses with exit 1 and sends nothing, so run `ao session wait <id>` first or add `--steer`. Exit 3 means the session waits for an answer, 4 that it is still working when the wait ended, and 1 that it failed or was terminated.
- A failed command prints its error on stderr, then `Did you mean this?` with the closest command or flag names when you mistyped one, and, when the next step is known, a `hint:` line with the command to run (for example `ao session ls` after an unknown session id). When there is a hint, follow it before retrying.
- `-p / --project` scopes session subcommand lookups to one project.
- Session and project ids are shown by `ao session ls` and `ao project ls`.
- To refer to a session in Orchestrator Chat or the Orchestrator terminal, use the canonical in-app
  link `ao://sessions/{project-id}/{session-id}`. Read
  [commands/session.md](commands/session.md) for identity, encoding, and safety
  rules before constructing one.
- To point the user at a place in the app (a Settings page, Artifacts, Automations,
  a project's board or settings, or one section of a page), link it, for example
  `ao://settings/mobile`. Read [commands/links.md](commands/links.md) for every link.
- `--agent` is an alias for `--harness` on `ao spawn`.
- Every command accepts `-h / --help` for the full flag list.
- For frontend launch or preview selection, read
  [commands/preview.md](commands/preview.md) before acting. Its static-file,
  project-runtime, and artifact rules are load-bearing: artifacts render in the
  Artifacts tab after `ao artifact add`, never through `ao preview` unless the
  user explicitly asks to see one in the Browser panel.
- For page inspection, interaction, or request diagnosis, read
  [commands/browser.md](commands/browser.md). It defines shared-tab behavior
  and the opt-in network policy.

Use [references.md](references.md) only when a natural-language request does
not map clearly to a command above.
