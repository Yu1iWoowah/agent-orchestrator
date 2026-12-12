# Orchestrator CLI

The `ao` CLI is a thin Go/Cobra client for the local Orchestrator daemon.
It opens the desktop app and discovers, inspects, or stops its daemon through the
loopback HTTP surface and the `running.json` handshake. It must not open SQLite
directly or call runtime, workspace, tracker, or agent adapters in-process.

When using the CLI directly from a shell, make sure the daemon is running first
by opening the desktop app or running `ao daemon` under a service manager. Product commands such as
`ao agent ls` and `ao spawn` call the loopback daemon. They fail with a
"daemon is not running" error when there is no `running.json`, and they send
nothing when the daemon at that port does not answer `/healthz` and `/readyz`
with the AO service name and the run-file PID. The host PID itself does not need
to be visible, so a sandbox that hides host processes but allows loopback still
reaches the daemon. From
a source checkout, build and run the local binary explicitly, for example:

```bash
cd backend
go build -o ./bin/ao ./cmd/ao
./bin/ao agent ls
```

## Drive Orchestrator from a script or another agent

A script, a CI job or an agent you run yourself can do what the app does to
sessions: start work, message agents, wait for them and read what they did. It
calls the Orchestrator on the same machine, which must be running. The steps:

1. The person makes a token for it.
2. The caller checks what the token allows.
3. The caller acts, and reads the result from the exit code or `--json`.

Example output below comes from a test machine with a made-up project,
`notes-app`. Request ids are shortened to `[request ...]`.

### Who is calling

| Caller | How the daemon knows | Limit |
| --- | --- | --- |
| You, at a terminal with no `AO_TOKEN` | No token is sent | None |
| A script or agent with `AO_TOKEN=aoa_...` | The CLI sends the token | The token's grant |
| An agent inside an Orchestrator session | The session runs the command | None. `AO_TOKEN` is not used |

`ao whoami` prints the caller:

```console
$ ao whoami
user
  grant: none, no limit
```

### Make a token

Make tokens at a terminal on the machine they are for. A caller with a token
cannot make, list or revoke tokens, and remote access does not serve these
commands.

```console
$ ao token create notes-bot --level operate --project notes-app --expires 7d
Made token notes-bot (tok_...): operate on notes-app, expires 2026-12-12 04:58.

  AO_TOKEN=aoa_...

This is the only time the secret is shown. Revoke it with `ao token revoke notes-bot`.
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--level` | `read` | `read`, `operate` or `manage`. Each level allows everything the one before it does. |
| `--project`, `-p` | every project | Limit the token to this project id. Repeat for more. |
| `--expires` | `30d` | A span such as `12h` or `30d`, or `never`. |
| `--json` | off | Print the token and its secret as JSON. |

| Level | What it allows |
| --- | --- |
| `read` | Look: sessions, their history, PRs and reviews, projects, automations, agents, accounts, settings and reports. |
| `operate` | Also run work: start, message, steer, interrupt, restore, rename, fork, switch and kill sessions; answer their questions and approvals; claim and merge PRs and resolve review threads; start and cancel reviews; add a project; create and edit automations and run one now. |
| `manage` | Also change setup and delete: project settings, removing a project, deleting sessions, deleting automations, machine settings, the default account and moving a session to another account. |

A token limited to projects is refused for any call that names another
project, and for calls that reach every project at once: listing all projects,
orchestrators or notifications, `ao search`, adding a project, automations,
`ao pr merge`, `ao pr resolve-comments`, changing machine settings and the
default account. Such a token must name its project, for example
`ao session ls -p notes-app`; without `-p` it gets
`session.list needs a project, and this grant is limited to: notes-app`.

Only `read` is a hard limit. A token that can start or message a session can
have that session's agent run any command as you. Give `operate` or `manage`
only to a caller you trust with this machine. A grant limits calls to the
daemon. It does not confine a process that runs as your OS user, and it does
not change the agent's own permission mode.

A session has no limit, whoever started it. It keeps running when the token
that started it is revoked.

`ao token ls` lists the tokens. `ao token revoke <id-or-name>` ends one; it
then leaves the list.

```console
$ ao token ls
ID       NAME       GRANT    PROJECTS   EXPIRES           LAST USED
tok_...  notes-bot  operate  notes-app  2026-12-12 04:58  2026-12-05 04:58
```

### Pass the token

Set `AO_TOKEN` in the caller's environment. The CLI sends it to the daemon on
this machine.

- A value that does not start with `aoa_` is refused with exit `5` and
  `AO_TOKEN is not an agent token`. It is never treated as no token.
- A revoked or expired token is refused with exit `5` and `AGENT_TOKEN_INVALID`.
- The `ao task` commands exit `5` too, and print the task as `failed` with the
  error in `reason`, except a refused `--dry-run`, which prints its `Refused.`
  verdict; see [Exit codes](#exit-codes-and---json).
- Inside an Orchestrator session the CLI does not send `AO_TOKEN`, so a token
  in a shell profile cannot limit the app's own sessions. `ao whoami` warns
  when it is set there.
- With remote access on, the same token also works as
  `Authorization: Bearer aoa_...` on this machine's remote address, held to the
  same grant.

### See what you can do

```console
$ export AO_TOKEN=aoa_...
$ ao whoami
token notes-bot tok_...
  grant: operate
  projects: notes-app
  expires: 2026-12-12 04:58
```

`ao actions ls` lists every action a token can reach, the level it needs, and
whether this token may run it. A token can reach only these actions; every
other daemon route answers `GRANT_REFUSED`.

```console
$ ao actions ls
ACTION                        LEVEL    ALLOWED  WHAT IT DOES
session.list                  read     yes      List sessions
session.get                   read     yes      Fetch one session
...
session.spawn                 operate  yes      Spawn a new agent session
...
session.delete                manage   no       Permanently delete a terminated session whose workspace is released
...
project.list                  read     no       List all registered projects (active + degraded)
project.get                   read     yes      Fetch one project; discriminates ok vs degraded
project.add                   operate  no       Register a new project from a git repository path
...
```

Most actions have a typed command (`ao session get`, `ao send`). For the rest,
`ao actions show <action>` prints the input as JSON (path and query parameters
and the body schema), and `ao call <action> --input '<json>'` runs it. Keys that
name a path or query parameter go there; the rest form the body. `--input -`
reads the JSON from stdin. `ao call` prints the daemon's JSON answer. When the
action answers with no body, such as `automation.delete`, it prints nothing.

```console
$ ao call session.get --input '{"sessionId":"notes-app-1"}'
{"session":{"needsResume":false,"id":"notes-app-1","projectId":"notes-app","kind":"worker","harness":"pi", ...}}
```

### Act

| To | Run |
| --- | --- |
| Hand a task to the project's orchestrator, which plans it and starts workers | `ao task start "<brief>" --project P --wait` |
| Hand a task to one worker | `ao task start "<brief>" --project P --worker --wait` |
| Follow a task | `ao task status <task-id>` once, or `ao task wait <task-id>` |
| Start a session and choose its agent, model, branch and name | `ao spawn --project P --name "<name>" --prompt "<text>"` |
| Wait until a session stops working | `ao session wait <id>...` |
| Message a session and wait for its reply | `ao send --session <id> --message "<text>" --wait --json` |
| List sessions | `ao session ls -p P` |
| Read a session | `ao session get <id>`, `ao session history <id>` |
| Read a chat session's transcript | `ao session get <id> --transcript N` |

`ao task start` prints a task id. It is the session id, or `<session-id>:<turn-id>`
when the task went to a session that already had turns. `--wait` (and
`ao task wait`) waits up to `--timeout` (default 2 minutes) until the task has
started, failed, or needs the person. It does not wait for the task to finish.
`ao task status` reads the state once; the task is `done` when the agent's turn
and every worker it started have finished. A terminal orchestrator does not
report the workers it started, so its `done` covers only its own turn. Before
dependent work, check its workers with `ao session ls -p P --include-terminated`.

`status` is one of `starting`, `queued`, `running`, `done`, `failed` or
`needs_input`. `fix` says what to do next when there is something to do. The
[worked example](#worked-example-from-token-to-finished-task) shows each of
these commands with its output.

`ao session wait` returns when the first of the named sessions stops working,
and prints which one and why. A new session reads as idle until its agent
starts, so the command waits until it has seen the session work, or for two
minutes. An agent that never reports its activity cannot be waited on:

```console
$ ao session wait notes-app-1
notes-app-1: no_signal after 0s
the agent in notes-app-1 has reported no activity since it started, so the daemon cannot tell when it finishes
```

`ao send --wait` waits for the turn that answers the message. If the session is
in the middle of a turn, it sends nothing and exits `1`: run
`ao session wait <id>`, then send again. A Chat session also takes `--steer`,
which steers the running turn; a terminal session does not.

### Check before you act: `--dry-run`

`--dry-run` asks whether this caller may run a command and changes nothing. It
works on the commands that take `--host`: `task`, `session`, `project`, `send`,
`orchestrator`, `pr`, `review`, `automation` and `search`. `ao spawn`, `ao call`
and `ao token` do not take it.

```console
$ ao task start "Add a subtract(a, b) function to calc.py" --project notes-app --worker --dry-run
Would run orchestrator.delegate
  project  notes-app
  needs    operate
  you have operate
Allowed. Nothing was changed.
```

With a `read` token:

```console
$ ao send --session notes-app-1 --message "Also add a test" --dry-run
Would run session.send on notes-app-1
  needs    operate
  you have read
Refused. Nothing was sent.
this grant is read, and session.send needs operate
```

- The command stops at its first changing call and prints that call's action,
  the level it needs and the level the caller has. Exit `0` allowed, `5` refused.
- Reads still run. A command that only reads prints its usual output, and a
  read the grant refuses fails as it would without `--dry-run`.
- It checks permission only, not the message or the agent's state. A session
  that does not exist is not reported as missing.
- A command that asks for confirmation still asks first.
- `ao task start` does not run its agent sign-in check. It reports the call
  that starts the work, or the refusal of the sign-in check.
- `ao session cleanup`, `ao import` and `ao setup` have their own `--dry-run`
  with another meaning.

### Exit codes and `--json`

| Exit | Meaning |
| --- | --- |
| `0` | The command succeeded. A task can still be `queued` or `running`: read its `status` before going on. |
| `1` | Failed. Also: `ao session wait` and `ao send --wait` when the agent's turn failed, or on a session that was terminated, failed to start or reports no activity. |
| `2` | Wrong usage, including an unknown catalog action. |
| `3` | A person must act: the session waits for an answer or an approval. |
| `4` | Still going when the wait ended. Do not start it again. |
| `5` | Refused by the grant or the token. Do not retry; tell the person what was refused. |

A failed command prints its error on stderr. When the error is a mistyped
command, subcommand or flag, `Did you mean this?` follows with the closest
names, and when the next step is known a last `hint:` line names the command to
run: `ao start` when the daemon is down, `ao login` when not signed in,
`ao session ls` or `ao project ls` for an unknown id, `ao whoami` for a refused
grant. A mistyped subcommand (`ao session lst`) is wrong usage and exits `2`,
as `ao task strat` does, instead of printing help.

`ao task start`, `status` and `wait` print a refused call or a bad token as a
failed task, with `GRANT_REFUSED`, `AGENT_TOKEN_INVALID` or
`AO_TOKEN is not an agent token` in `reason`, and exit `5`. When the output has
a `taskId` (always for `status` and `wait`; for `start` when the refusal came
after the task was submitted), the task was submitted and may still be running.
A refused `ao task start --dry-run` prints the `Refused.` verdict shown in
[`--dry-run`](#check-before-you-act---dry-run) instead, also with exit `5`.

Every command takes `--json`, a flag of `ao` itself. A command that succeeds
prints one JSON value on stdout, except `ao serve --foreground`, which can run
the daemon itself and then exits with no result (use `ao serve --json` for one); a command with no data of its own prints a
small object that says what it did, such as `{"key": "github", "removed": true}`
for `ao connector remove`. Text meant for a person, such as a sign-in link or a
warning, goes to stderr. A command that fails prints one object on one line of
stderr, and the exit code stays as in the table above. `code` and `requestId`
come from the daemon's error and are left out when it sent none:

```json
{"error": {"message": "Unknown session (SESSION_NOT_FOUND) [request r-1]", "code": "SESSION_NOT_FOUND", "requestId": "r-1", "exitCode": 1, "hint": "list session ids with `ao session ls`", "suggestions": []}}
```

A few commands refuse `--json` with exit `2`: the command groups `ao task`,
`ao artifact` and `ao service` (run one of their subcommands), `ao help`,
`ao completion`, `ao mcp`, `ao update`, `ao triage`, and the internal processes
Orchestrator starts itself. `ao actions show` always prints JSON, and `ao call`
prints the action's JSON answer, or `{"action", "done"}` when it has none.

- `ao task ... --json` prints `{status, taskId, sessionIds, reason, fix}`.
  `ao task start` adds `agent`, `model` and `effort`, each `{value, source}`,
  once it has read the session.
- `ao send --wait --json` prints `{sessionId, wait, reply}`, where `reply` is
  the agent's answer. It prints the object also when the wait ends with exit
  `1`, `3` or `4`, but without `reply`: check the exit code and `wait` first.
  When the agent's turn failed, `wait.state` is `turn_failed` and the error is
  on stderr.
- `ao session delete`, `ao session cleanup`, `ao project rm`,
  `ao automation delete` and `ao bot delete` ask a question, so `--json`
  needs `--yes` (or `--dry-run` for cleanup).
- `--dry-run --json` prints the verdict as one object:
  `{action, level, grant, target, allowed, message}`.

### How the person sees a token's messages

The daemon puts `[via <token name>]` in front of the text a token sends: a task
brief, the prompt of a session it starts, a message and a steer. The person and
the agent both see which token sent it. In the
[worked example](#worked-example-from-token-to-finished-task), the session's
history shows the task as:

```text
User:
[via notes-bot] Add a subtract(a, b) function to calc.py next to add, then commit. Only edit files in this repository.
```

A token cannot send as a session or start a child of a session: the daemon
drops those fields from its calls. Without a token, `ao send` from a terminal
labels the message `[via ao send]`, or with the name of the agent CLI it runs
in. A message sent from inside a session is labelled `[from <session-id>]`.

### Other machines

| Command | What it does |
| --- | --- |
| `ao login` | Sign this CLI in to your Orchestrator account. It prints a link and a QR code (`--no-qr` for the link only); open it on any device, check that it shows the same code, and sign in. |
| `ao logout` | Forget the sign-in. A machine on your account stays there. |
| `ao hosts` | List your account's machines: name, id, `online` or `offline`, and address. |
| `--host NAME` | Run a command on one of those machines, by name or id. Works on `task`, `session`, `project`, `send`, `orchestrator`, `pr`, `review`, `automation` and `search`. |
| `ao remote` | Show whether other devices can reach this machine. `ao remote on` turns remote access on and adds this machine to your account, signing in first when needed. `ao remote off` turns it off. See [remote access](#remote-access). |

```console
$ ao hosts
not signed in; run `ao login`
```

`ao login` keeps the sign-in in `cli-login.json` in the data directory, readable
only by you. It does not add this machine to the account; `ao remote on` does.
To move a machine to another account, sign in to that account with `ao login`,
then run `ao remote on`. An agent without a terminal runs these in the
background and reads their output; see
[Set up a VM as an agent](../self-hosted-remote.md#set-up-a-vm-as-an-agent).

A `--host` call goes with your account sign-in, not with `AO_TOKEN`. The other
machine takes it as you, with no limit. To hold a caller to a grant on another
machine, make the token on that machine and call it there.

### Agents started outside the app

`ao mcp` gives an agent Orchestrator's tools over stdio MCP. The agent's MCP
client starts it. Add it with the agent's own command, with the token in the
environment:

```sh
claude mcp add orchestrator -e AO_TOKEN=aoa_... -- ao mcp
codex mcp add orchestrator --env AO_TOKEN=aoa_... -- ao mcp
```

For an agent that reads a JSON config:

```json
{ "mcpServers": { "orchestrator": { "command": "ao", "args": ["mcp"], "env": { "AO_TOKEN": "aoa_..." } } } }
```

Without `AO_TOKEN` the agent acts as you, with no limit. An agent inside an
Orchestrator session acts as that session. The tools reach the Orchestrator on
this machine, which must be running. They include `session_spawn`,
`session_send`, `session_wait`, `session_read`, `pending_respond`, and `actions`
and `call` for the catalog actions that have no tool of their own. Tools that
act on the calling session, such as `html_render`, `report` and
`connector_propose`, are listed only inside a session. Every tool goes through the same catalog and grant check as
`ao call`; a refusal comes back as a tool error:

```text
project.list reaches every project, and this grant is limited to: notes-app (GRANT_REFUSED)
```

`ao skills install` gives the same agent the `using-ao` skill, the guide to the
`ao` commands that sessions started by the app already have. It writes
`~/.agents/skills/using-ao`, which Codex and other agents read, and
`~/.claude/skills/using-ao` when `~/.claude` exists. `--dir <folder>` installs
into that skills folder only. Run it again after an update to refresh the copy.
It never replaces a `using-ao` folder that it did not write.

```console
$ ao skills install --dir <folder>
Installed <folder>/using-ao
```

### Worked example: from token to finished task

The project's worker agent here is Claude Code. Long replies are cut at `...`.
Every step below exited `0`. A script should stop at any other exit code and
act on it as the [exit code table](#exit-codes-and---json) says, for example
hand exit `3` to the person.

1. The person makes the token:

   ```console
   $ ao token create notes-bot --level operate --project notes-app --expires 7d
   Made token notes-bot (tok_...): operate on notes-app, expires 2026-12-12 05:14.

     AO_TOKEN=aoa_...

   This is the only time the secret is shown. Revoke it with `ao token revoke notes-bot`.
   ```

2. The script or agent checks the token and the call:

   ```console
   $ export AO_TOKEN=aoa_...
   $ ao whoami
   token notes-bot tok_...
     grant: operate
     projects: notes-app
     expires: 2026-12-12 05:14
   $ brief="Add a subtract(a, b) function to calc.py next to add, then commit. Only edit files in this repository."
   $ ao task start "$brief" --project notes-app --worker --dry-run
   Would run orchestrator.delegate
     project  notes-app
     needs    operate
     you have operate
   Allowed. Nothing was changed.
   ```

3. It starts the task and waits until the agent has picked it up (exit `0`):

   ```console
   $ ao task start "$brief" --project notes-app --worker --wait --json
   {
     "status": "running",
     "taskId": "notes-app-2",
     "sessionIds": [
       "notes-app-2"
     ],
     "reason": "the agent is working on it (terminal session)",
     "fix": "",
     "agent": {
       "value": "claude-code",
       "source": "project worker agent"
     },
     "model": {
       "value": "",
       "source": "agent default"
     },
     "effort": {
       "value": "",
       "source": "agent default"
     }
   }
   ```

4. It waits until the agent stops working (exit `0`), then reads the result:

   ```console
   $ ao session wait notes-app-2 --timeout 20m
   notes-app-2: idle after 40s
   $ ao task status notes-app-2 --json
   {
     "status": "done",
     "taskId": "notes-app-2",
     "sessionIds": [
       "notes-app-2"
     ],
     "reason": "the agent finished its turn (terminal session history)",
     "fix": ""
   }
   $ ao session history notes-app-2 --limit 1
   ## Turn 1 of 1  2026-12-04T23:45:19Z  claude-code
   User:
   [via notes-bot] Add a subtract(a, b) function to calc.py next to add, then commit. Only edit files in this repository.

   Assistant:
   I added `subtract(a, b)` to `calc.py` right after `add` and committed it as `096eccb` on `orchestrator/add-a-subtract-2/root`.
   ...
   ```

5. It sends a follow-up and gets the reply in one call (exit `0`):

   ```console
   $ ao send --session notes-app-2 --message "Also add a test for subtract. Keep it short." --wait --json
   {
     "sessionId": "notes-app-2",
     "wait": {
       "sessionId": "notes-app-2",
       "state": "idle",
       "status": "idle",
       "waitedSeconds": 26
     },
     "reply": "I added `test_calc.py` and it passes. It's committed as `27783df` on `orchestrator/add-a-subtract-2/root`, but not pushed because the repo has no remote. ..."
   }
   ```

6. The person revokes the token when the work is done. A call with the revoked
   token then fails with exit `5`:

   ```console
   $ unset AO_TOKEN
   $ ao token revoke notes-bot
   Revoked notes-bot.
   $ AO_TOKEN=aoa_... ao whoami
   this agent token is unknown, revoked or expired on this machine (AGENT_TOKEN_INVALID) [request ...]
   ```

## Current commands

Product commands use daemon HTTP routes. Run `ao <command>
--help` for the authoritative flag shape.

### Daemon control

| Command                       | Purpose                                                                                                                           |
| ----------------------------- | --------------------------------------------------------------------------------------------------------------------------------- |
| `ao start`                    | Open the desktop application, downloading a release if necessary; the app supervises its daemon.                                                                        |
| `ao stop`                     | Gracefully stop the daemon via loopback `POST /shutdown` after verifying daemon identity.                                         |
| `ao status` / `--json`        | Report daemon state from `running.json` and the identity in `/healthz` and `/readyz`. Host PID visibility is not required. Exits `0` for `ready` and `1` for any other recognized state. With `--json`, the state is written to stdout in both cases. |
| `ao doctor` / `--json`        | Check config, data directory, DB-file presence, daemon state, `git`, and (on Darwin/Linux) `tmux`; on Windows conpty is built in. |
| `ao completion <shell>`       | Generate completions for `bash`, `zsh`, `fish`, or `powershell`.                                                                  |
| `ao version` / `ao --version` | Print build metadata.                                                                                                             |
| `ao daemon`                   | Run the daemon in the foreground (normally supervised by the desktop app or an OS service manager).                               |
| `ao remote-host status/enable/disable` | Inspect or toggle this machine's authenticated remote listener through the local daemon. |
| `ao remote-host link` | Add this machine to your AO account by signing in from another device; it then gets a fixed address. |

For a self-hosted machine, use the [host setup command](../self-hosted-remote.md)
to install the daemon with its Claude Chat runtime and start the OS user
service. With `cloudflared` installed, setup `--tunnel` calls `ao remote-host
enable --tunnel-only`: its authenticated listener binds only to loopback. At a
terminal it then runs `ao remote-host link`; otherwise, or when the sign-in
does not finish, it prints the host ID, address, and a one-time pairing code for
**Settings → Remote hosts** on another desktop. Direct
`ao remote-host enable --tunnel` keeps both LAN and Cloudflare access for users
who deliberately want both. Check `ao remote-host status` when the HTTPS
address is ready.
Running `enable` again prints the current details and a new pairing code
without rotating the password. `ao remote-host pair` prints another code,
`ao remote-host devices` lists and revokes paired devices, and
`ao remote-host require-device-credentials on` stops accepting the password. The LAN
listener uses plain HTTP; do not publish its port directly to the internet.
Cloudflare terminates tunnel TLS and can see its traffic. Until the machine is
linked to an account, by `ao remote-host link` or a signed-in desktop adding
it, it uses a quick tunnel whose address changes on restart; once linked, it
moves to a fixed address.

`ao remote-host link` prints a sign-in link and a QR code, then waits up to 5
minutes. Open the link on any device, check that it shows the same code, and
sign in: the machine joins that AO account, every device signed in to it lists
the machine within about 30 seconds, and the machine keeps none of the sign-in.
`--label` sets the name devices show (default: the name the account already
has for the machine, else the hostname); `--no-qr` prints only the link. On a
LAN-only listener it adds a Cloudflare tunnel, as `enable --tunnel` does. Run
it again to move the machine to another account. An agent
without a terminal runs it in the background and reads its output; see
[Set up a VM as an agent](../self-hosted-remote.md#set-up-a-vm-as-an-agent).

### Product commands

| Command                             | Daemon route                                   |
| ----------------------------------- | ---------------------------------------------- |
| `ao project add`                    | `POST /api/v1/projects`                        |
| `ao project ls`                     | `GET /api/v1/projects`                         |
| `ao project get <id>`               | `GET /api/v1/projects/{id}`                    |
| `ao project set-config <id>`        | `PUT /api/v1/projects/{id}/config`             |
| `ao project rm <id>`                | `DELETE /api/v1/projects/{id}`                 |
| `ao agent ls`                       | `POST /api/v1/agents/readiness/ensure` (`display`) |
| `ao agent ls --refresh`             | `POST /api/v1/agents/refresh` (forced checks) |
| `ao account ls`                     | `GET /api/v1/agents/accounts`                  |
| `ao account default <account-id>`   | `POST /api/v1/agents/accounts/{id}/default`    |
| `ao account show [<session-id>]`    | `GET /api/v1/agents/accounts/sessions/{id}`    |
| `ao account switch <session-id> <account-id>` | `PUT /api/v1/agents/accounts/sessions/{id}`; `--wait` polls `GET /api/v1/sessions/{id}/interface-transition` |
| `ao automation create/list/get/update/delete/runs` | `POST/GET/PATCH/DELETE /api/v1/automations` |
| `ao ask project --audience user / orchestrator` | `GET /api/v1/projects/{id}/attention` (counts and cursor) |
| `ao ask create/list/get/answer/read/cancel/revise` | `POST/GET /api/v1/sessions/{id}/questions[/{questionId}/{action}]` |
| `ao spawn`                          | Targeted launch ensure, then `POST /api/v1/sessions` |
| `ao session ls`                     | `GET /api/v1/sessions` plus per-session PR summaries; shows branch, PR, CI, review, unresolved threads, activity, and age. |
| `ao session get <id>`               | `GET /api/v1/sessions/{id}`. `--transcript N` also reads `GET /api/v1/sessions/{id}/conversation` for chat sessions on the local daemon. |
| `ao session interrupt <id>`         | `POST /api/v1/sessions/{id}/conversation/interrupt` |
| `ao session kill <id>`              | `POST /api/v1/sessions/{id}/kill`              |
| `ao session restore <id>`           | `POST /api/v1/sessions/{id}/restore`           |
| `ao session exit-agent <id>`        | `POST /api/v1/sessions/{id}/exit-agent`        |
| `ao session resume-agent <id>`      | `POST /api/v1/sessions/{id}/resume-agent`      |
| `ao session rename <id> <name>`     | `PATCH /api/v1/sessions/{id}`                  |
| `ao session cleanup`                | `POST /api/v1/sessions/cleanup`                |
| `ao session delete <id>`            | `DELETE /api/v1/sessions/{id}?keepArtifacts=true`; artifact files stay, view only, on the Artifacts page. `--delete-artifacts` drops `keepArtifacts` so they are deleted too. |
| `ao session claim-pr [<id>] <pr-ref>` | `POST /api/v1/sessions/{id}/pr/claim`        |
| `ao pr merge <pr-number> --pr-url <url> --expected-head <sha>` | `POST /api/v1/prs/{id}/merge` |

| `ao session fork <id> [--check]` | `POST /api/v1/sessions/{id}/fork`             |
| `ao session switch <id> [agent]` / `--from <agent> [agent]` `[--model <m>] [--effort <e>] [--permission <p>] [--force] [-m <text>]` | `--from` lists via `GET /api/v1/sessions?active=true`; each switch is `POST /api/v1/sessions/{id}/provider-switch`, then `POST /api/v1/sessions/{id}/send` for `-m` |
| `ao orchestrator ls`                | `GET /api/v1/orchestrators`                    |
| `ao orchestrator replace` | `POST /api/v1/projects/{id}/orchestrator/replacements` (durable acceptance) |
| `ao orchestrator replacement get/retry/cancel/prepared/intake` | `GET/POST /api/v1/orchestrator/replacements/{id}[/{action}]` |
| `ao orchestrator replacement diagnose/repair` | `GET/POST /api/v1/orchestrator/replacements/{id}/{action}` (explicit operator CAS) |
| `ao send`                           | `POST /api/v1/sessions/{id}/send`              |
| `ao report ...`                     | `POST /api/v1/reports`                         |
| `ao preview [url]`                  | `POST /api/v1/sessions/{id}/preview`           |
| `ao preview start/status/stop`      | `POST/GET/DELETE /api/v1/sessions/{id}/preview/server` |
| `ao browser ...`                    | `GET /api/v1/browser/status`, `POST /api/v1/browser/commands` |
| `ao browser chrome status\|setup\|remove` | `GET`, `POST`, `DELETE /api/v1/browser/chrome` |
| `ao hooks <agent> <event>`          | `POST /api/v1/sessions/{id}/activity` (hidden) |

`ao agent ls` asks the daemon to ensure display readiness, then prints the
existing table or legacy JSON projection. The daemon alone decides whether a
native check is needed. `--refresh` is a deprecated compatibility flag that
forces fresh installation and authentication checks before printing.

`ao spawn` resolves project context in this order: explicit `--project`,
`AO_PROJECT_ID`, `AO_SESSION_ID` (by fetching the current session from the
daemon), then the current working directory matched against registered project
paths. If `AO_SESSION_ID` is set but the session cannot be fetched, pass
`--project` explicitly. Use `ao spawn --standalone --agent <agent> --name
<name>` to launch a worker in an AO-managed plain directory without resolving
or registering a project. Standalone sessions do not support orchestrator,
branch, issue, or PR-claim options.

`ao session claim-pr <pr-ref>` attaches a PR to the current worker by reading
`AO_SESSION_ID`. From an orchestrator or external shell, pass the target
explicitly with `ao session claim-pr <session-id> <pr-ref>`. The explicit form
remains supported for backward compatibility and cross-session coordination.

To review someone else's PR, claim it as a review:
`ao session claim-pr <pr-ref> --no-takeover --review`, or
`ao spawn --claim-pr <pr-ref> --no-takeover --review`. Before the claim, the CLI
turns off the session's automatic CI and review-comment fixing
(`PATCH /api/v1/sessions/{id}/auto-inject-ci` and `.../auto-inject-review`) and
its native auto-review (`PUT /api/v1/sessions/{id}/auto-review`), so the session
gets none of the PR's CI failures, merge conflicts, or review comments. These
switches cover every PR the session owns; if the claim is refused, the CLI puts
them back. `--review` implies `--no-takeover`, so it never takes the PR from a
session that is working on it. To take the PR over, run `ao session claim-pr <pr-ref> --review=false`,
which turns CI and review-comment fixing back on.

Both `ao session claim-pr` and `ao spawn --claim-pr` claim ownership metadata
only. The claim step does not check out a branch or change HEAD, so
`branchChanged: false` renders as `checkout: not performed; workspace unchanged`
without asserting that HEAD matches the provider PR. `ao session claim-pr --json`
keeps that field; `ao spawn --json` leaves it out when it is false. Verify the branch and HEAD before
editing or pushing. Automatic checkout is deferred until exact-head verification,
takeover, concurrent provider changes, and worktree preservation can be handled
together.

`ao report` persists a worker-originated coordination claim before reporting
success. Checkpoints, free-form messages, and output-only reports batch until
another flush or the first report's one-hour fallback. The first `--done`
report opens a five-minute settlement window. AO tries to deliver the batch about 15
seconds after no other worker of the project is still working, and at the
latest when the window closes. `--needs-input` delivers
immediately without interrupting current orchestrator work. `--stuck` requests
an interrupt at most once per worker every three minutes and coalesces equal
repeats. Reports route to the active project orchestrator at each attempt and
remain pending when none is active. AO never spawns an orchestrator to deliver
a report.

Scheduled delivery and exact same-turn user-message piggyback use Chat's
durable semantic message boundary. Supported TUIs acknowledge delivery only
after their native prompt hook reports acceptance of the exact durable batch
identity. A successful terminal write is never acknowledgement. Reports remain
pending for TUI adapters that cannot expose this semantic boundary.

`GET /api/v1/reports?projectId=<id>` is the read-only persisted report
projection. Consumers such as Project Summary can read ordered report facts
and outputs through it without claiming, acknowledging, waking, or interrupting
delivery.

If `--agent` / `--harness` is omitted, `ao spawn` uses the resolved project's
`worker.agent` config. Before spawning, the CLI performs one targeted launch
ensure. It fails early for unsupported or definitely missing harnesses and
warns-but-continues for unauthorized or unknown observations; daemon session
creation repeats launch validation and native launch remains authoritative.
`--skip-agent-check` suppresses only the CLI warnings and early check, never the
daemon validation.

Standalone spawns require `--agent` because there is no project configuration
from which to resolve a default harness.

`ao spawn --output artifact` marks a worker whose deliverable is a file rather
than a pull request. The daemon persists the kind with the session and adds an
artifact-delivery section to the worker's system prompt, including after
restore and agent switching. It does not change derived status or the Kanban
column: the session shows artifact output once a file exists in its artifact
directory. Any other value exits 2; the API rejects unknown `requestedOutput` values
with `400 INVALID_REQUESTED_OUTPUT`.

`ao preview` resolves its session from the `AO_SESSION_ID` environment variable
(it is meant to run inside a session), not a flag. With no argument it
autodetects an `index.html` in the session workspace. Relative file targets are
resolved from the session workspace root, regardless of the shell's current
directory, and served through AO's confined loopback preview origin. Absolute
paths and `file://` URLs must resolve inside that workspace; explicit HTTP and
HTTPS targets remain regular browser URLs.

`ao preview start [configuration]` loads `.ao/launch.json` from the session
workspace, starts that exact command under a session-owned supervisor, selects
or records its loopback port, waits for readiness, and opens application
targets in the Browser panel. `status` reports bounded recent logs and `stop`
terminates the managed process tree. Multiple configurations must be selected
by name; AO does not assign confidence scores to arbitrary localhost servers.
This is an optional, reusable project configuration, not a prerequisite for
preview. Agents must not create it automatically. Static HTML and Markdown use
the direct file preview and must not cause package-manager scaffolding,
dependency installation, or a development server to be introduced.

Agents do not open artifacts with `ao preview`. A deliverable registered with
`ao artifact add` appears in the session's Artifacts tab whatever its file type.
The tab previews supported formats; an unsupported binary file shows that it
can't be previewed. When it is registered while you are viewing a running
session, the desktop also opens that tab on it, unless you are watching a live
page in Browser or reviewing Files, where it badges the Artifacts tab and shows
a notice with an Open button instead; an artifact registered before you opened
the session, or in a terminated session, waits in the Artifacts tab. `ao
preview` is for workspace pages and running apps, or an artifact the user
explicitly asks to see in the Browser panel. Supporting assets must not replace
an active application preview.

`ao browser` also resolves its target from `AO_SESSION_ID`, but controls the
session-owned live Electron browser rather than only setting its preview URL.
The target-isolated command set includes `status`, `open`, `snapshot`, `click`,
`dblclick`, `focus`, `fill`, `type`, `press`, `hover`, `scroll`,
`scrollintoview`, `drag`, `select`, `check`, `uncheck`, `get`, `highlight`,
`unhighlight`, `tabs`, `tab new`, `tab select`, `tab close`, `frame`, `dialog`,
`wait`, `screenshot`, `network start/status/list/stop/clear`, `console`, and
`errors`. The native engine is bound internally; there is no second command or
connection setup. Logical tab IDs remain stable for the session, and allowed popups
become AO browser tabs rather than separate OS-browser windows. The AO desktop
app must be open because Electron owns the `WebContentsView`.
References from a snapshot are invalidated after navigation or DOM replacement;
they are also invalidated when changing tabs. Take another snapshot when a
command reports `STALE_REFERENCE`.
Browser waits cover load completion, text or selector appearance and
disappearance, URL matching, fixed delays, and a configurable DOM-stability
window for HMR-driven verification.
Temporary browser profiles are isolated per worker. Named profiles persist and
can be reused across sessions, intentionally sharing cookies and storage.
Profile selection does not broaden the session authorization on browser commands.
Network capture is disabled by default and must be started explicitly. It is
scoped to the active tab at start time, expires after 60 seconds by default
(maximum 300), retains at most 200 in-memory entries, and is cleared with the
tab/session. Captured data is metadata-only: request and response bodies are
never read, sensitive headers are omitted, and URL credentials, fragments, and
query values are redacted.

`go run .` in `backend/` remains a compatibility wrapper around the daemon.

### 合併 PR

`ao pr merge <pr-number>` 必須提供完整的 `--pr-url` 與已審查 commit 的
`--expected-head`。CLI 透過 daemon 的 `POST /api/v1/prs/{id}/merge` 傳送
`prUrl` 與 `expectedHeadSha`，不會自行查詢 provider 或自動接受最新 head。

```bash
ao pr merge 42 --pr-url https://github.com/owner/repo/pull/42 \
  --expected-head 0123456789abcdef0123456789abcdef01234567
```

URL 必須是與 PR 編號相符的完整 HTTPS PR/MR URL；GitLab 可使用巢狀群組的
`/-/merge_requests/<number>` URL。SHA 必須是 40 或 64 位十六進位字元，不能使用縮寫。
CLI 會將 URL 的 host 轉為小寫，並移除尾斜線、query、fragment 與 repository 的 `.git` 尾綴，
再將 canonical URL 傳給 daemon。缺少或不合法的參數回傳 exit 2，且不送出合併請求。

請指定你認可的已審查 SHA。daemon 會核對已追蹤的 head 與 provider 的最新 head，
並將相同的 SHA 作為合併條件交給 provider。若 head 已改變，回傳
`PR_HEAD_CHANGED`（exit 1，保留錯誤 code 與 request ID）；應先審查新 commit，
再指定新的 SHA，避免直接把最新 head 當作已認可版本。

`ao pr resolve-comments` 可處理 review threads。Review actions are available through `ao review ls`,
`ao review trigger` (also `execute` and `restart`), `ao review cancel` (also
`stop`), and `ao review submit`.

## Configuration

The CLI and daemon share the same environment-driven config:

| Var                   | Default              | Purpose                                                                                        |
| --------------------- | -------------------- | ---------------------------------------------------------------------------------------------- |
| `AO_PORT`             | `3001`               | Loopback daemon port.                                                                          |
| `AO_RUN_FILE`         | `~/.ao/running.json` | PID/port handshake.                                                                            |
| `AO_DATA_DIR`         | `~/.ao/data`         | SQLite data directory.                                                                         |
| `AO_LOG_LEVEL`        | `debug`              | Daemon log level: `trace`, `debug`, `info`, `warn` or `error`. Unknown values fall back to `debug`. `trace` adds the desktop app's routine reads (fast, successful GET, HEAD and OPTIONS requests). The desktop app run from source (`npm run dev`) defaults to `trace` unless the shell sets it. |
| `AO_REQUEST_TIMEOUT`  | `60s`                | REST request timeout.                                                                          |
| `AO_SHUTDOWN_TIMEOUT` | `10s`                | Graceful shutdown cap. Also scales how long a new daemon waits for the data dir (8x + 18s, plus the installer wait). |
| `AO_INSTALLER_SHUTDOWN_TIMEOUT` | about `285s` | How long the daemon waits at shutdown for an agent CLI install or update it started to stop and clean up. Never less than `AO_SHUTDOWN_TIMEOUT`. A new daemon on the same data directory waits for this too. Tests set it low. |
| `AO_KEEP_DAEMON`      | unset (off)          | Keep the desktop app's daemon running after the window closes; stop only via `ao stop`. (fork) |
| `AO_DISABLE_GPU`      | unset (off)          | Skip Chromium hardware acceleration; escape hatch for broken Linux GPU drivers.                |

The primary daemon always binds `127.0.0.1`. Connect Mobile is a separate,
opt-in authenticated listener; see [network boundaries](../architecture.md#multi-listener-architecture-loopback--lan).

## Manual smoke test

```bash
cd backend
go build -o /tmp/ao ./cmd/ao

tmp=$(mktemp -d)
export AO_RUN_FILE="$tmp/running.json"
export AO_DATA_DIR="$tmp/data"
export AO_PORT=3037

/tmp/ao status --json
/tmp/ao doctor
/tmp/ao daemon &
# In another shell with the same AO_* values, after /readyz succeeds:
/tmp/ao status --json
/tmp/ao stop
/tmp/ao status --json
rm -rf "$tmp"
```

## Adding new commands

Add a product command only when a daemon HTTP route owns the corresponding
mutation/read; the CLI must call that route rather than reimplementing daemon
behavior. Commands not yet exposed but with backend routes in place include
`ao events ...` (over the CDC/SSE endpoint) and CLI parity for PR/review
actions.

Do not port old in-process TypeScript CLI behavior that mixed command handling
with storage and runtime implementation details.

A command a token should reach needs its route in the action catalog
(`backend/internal/access/catalog.go`), with its level and the place its project
comes from. `TestRealRouterHoldsEveryActionToItsLevel` runs every action at
every level through the real router, and `TestRealRouterGatesTokensAndServesWhoami`
fails for an action whose route is not in the API spec. A new exit code needs a
new meaning in the [exit code table](#exit-codes-and---json).

### Claiming workspace PRs

Workspace projects can claim a PR/MR on their root origin or any registered
child repository origin. Use the child's full PR/MR URL: numbers still resolve
against the root's canonical repository or origin, and a root without a remote
cannot resolve numbers. Check registered children with `ao project get <id> --json`.
Unregistered repositories are rejected even if a checkout has an additional Git
remote for them. `canonicalRepoURL` requires a valid root origin; it is not a
workspace child allowlist. Scratch projects cannot claim PRs.

For automatic attribution, workspace sessions recorded on a bare branch such as
`ao/ws-1` or `ao/ws-1-2` can use hyphen siblings (`ao/ws-1-fix` or
`ao/ws-1-2-fix`) in registered repositories. Keep the entire recorded branch,
including collision suffixes. Exact and stacked branches and `/root` slash
siblings remain supported. Matching prefers the most specific owner and leaves
ambiguous ownership for explicit claiming. Custom branches and single-repository
projects do not gain hyphen-sibling ownership.

### Claiming upstream PRs from a fork

The registered origin remains the checkout and push repository. An optional
`canonicalRepoURL` in project config explicitly authorizes one upstream repository
for PR claims. Git remotes, including a remote named `upstream`, never grant claim
permission automatically. Both identities must have the same provider and host;
claims match the entire namespace and repository, including GitLab subgroups.

For a project with no other config:

```bash
ao project set-config my-project \
  --canonical-repo-url https://github.com/my-org/my-repo
```

`set-config` flags change only the fields they name, so this also works for an
existing configured project. `--config-json` replaces the whole config; to use it,
read `ao project get my-project --json`, preserve its `project.config` fields, add
`canonicalRepoURL`, and submit the complete object. The same object is accepted
by `PUT /api/v1/projects/{id}/config` as `{"config": {...}}`.
Use an HTTPS repository URL, without a PR/MR suffix, credentials, query, or fragment.
Self-managed GitLab URLs and nested namespaces are supported. Explicit ports
are preserved and must match too; `gitlab.example.com:8443` is a different
authority from `gitlab.example.com`.

Both `ao session claim-pr 42` and `ao spawn --claim-pr 42` resolve numbers against
canonical when configured, otherwise origin. A bot's worker has no project: it
claims PRs on the bot repos it was started on, and a number resolves against its
repo when it has exactly one (pass the full URL otherwise). A full PR/MR URL may name either
identity. Unrelated repositories and different hosts/providers remain rejected.
Removing `canonicalRepoURL` restores origin-only claims. This does not unlink PRs
already claimed or move existing worktrees. Repository identity is read at claim
time, so existing sessions need no restart or duplicate project.

Migration 0126 adds an empty canonical identity to existing non-NULL config JSON
where absent, preserving all other settings and any explicit canonical value.
NULL configs retain their defaults. No Git discovery runs during migration, and
no earlier migration is modified. Downgrading preserves config data; older
versions do not support canonical claims and may drop this field when saving
project settings.


## Local subscription accounts (Linux)

These commands call the daemon account APIs. They do not open the AO database,
read provider credentials, or execute a provider binary in the CLI process.
Claude subscription and ChatGPT sign-in profiles remain on this computer;
these references cannot be selected over LAN or sent to Cloud.

```bash
ao account ls --provider codex --refresh --json
ao account add --provider codex
ao account add --provider claude
ao account login <account-id>
ao account login --operation <operation-id>
ao account use <account-id> --default
ao account use <account-id> --project <project-id> --role worker
ao account use <account-id> --project <project-id> --role reviewer --reviewer claude-code
ao spawn --project <project-id> --agent codex --account <account-id> --name "Worker"
ao account use <account-id> --session <session-id> --wait
ao account use <account-id> --session <session-id> --stop-turn --wait
ao account logout <account-id>
ao account rm <account-id>
```

`use` requires exactly one scope. `--default` applies to the account's provider.
`--project` requires `--role worker`, `orchestrator`, or `reviewer` and changes
only that role's reference; projects have no provider-wide account default.
Reviewer selection always names the configured harness with `--reviewer`, never
an array position. Project mutations preserve other config fields in a daemon
transaction. A provider mismatch is rejected and never falls back to another
account. Existing sessions and reviewer executions keep their own durable
binding when any default changes. New work uses the explicit selection, then the
role account, then the provider's global default, then the device login.
Explicit device accounts preserve the device login policy.

A session move drains the current turn by default. Only `--stop-turn` authorizes
interruption. Without `--wait`, the printed transition is pending, not proof of
completion; `--wait` checks the same durable transition until completed, failed,
cancelled, or recovery required (up to ten minutes; timing out does not cancel
the durable handoff). `TARGET_STOP_UNCONFIRMED` ends the wait immediately; use
**Stop and retry** in the desktop to confirm cleanup. A failed handoff never
silently chooses another
account. Removal refuses active owners and prints their non-secret use list;
it does not automatically stop them. History and past bindings remain traceable.

Interactive add/login attaches the daemon's login PTY, not a local provider.
Native prompts and input echo stream immediately, including fragments without a
newline. ANSI/OSC controls are removed and credential-shaped values are masked
across frames. URL-decoded parameter path segments (including nested/indexed,
dotted, slash, hyphen and underscore forms) are classified by credential family,
including authorization, cookie, session and auth fields. Ambiguous encodings
are hidden at assignment. Names use Unicode case-folding and NFKC normalization;
non-ASCII or unknown name characters remain sensitive. Recognized sensitive values stay
hidden across LF, CRLF and CR. A JSON value is hidden until its complete string,
container or scalar boundary. Other uncertain output stays hidden until a blank
line or a recognizable login prompt; unrecognized continuation/metadata lines
may therefore remain hidden. Prompt recognition never ends a JSON string.
HTTP(S) URLs classify each query parameter name independently; the host, path
and previous parameter values do not taint the next name. Public OAuth URLs and
native code-entry prompts remain visible; recognized credential query values stay masked.
No transcript is written by the CLI. Do not paste API keys or tokens into a
subscription login. Ctrl+C asks the daemon to cancel and waits for confirmed
cleanup. If acceptance won the race, it reports that the account was saved.
If cleanup is unconfirmed, retain the operation reference and reconnect; do not
start a second login for the same operation.

For automation, `--detach --json` starts or reads a **pending** operation reference
without attaching; it never claims success from HTTP 202. Reconnect with
`ao account login --operation <id> --no-attach --json` to watch the terminal exit
without displaying its output. Both modes verify only after a confirmed native
exit. If verification reports **Not signed in**, the CLI asks the daemon to
cancel that operation and confirms cleanup before exiting 1. Start a new attempt
with the printed `ao account add --provider <provider>` or
`ao account login <account-id>` command. Failed new-account profiles are removed;
existing account profiles remain available for re-login. If cleanup cannot be
confirmed, the CLI reports that uncertainty and provides the same `--operation`
reference to retry cleanup; do not start another login until it is confirmed.
A completed legacy identity conflict instead directs you to remove the
conflicting legacy login in Settings > Accounts before starting a new add.
Temporary
verification failures are shown on stderr and retried at most three times with
500ms then 1s backoff, within a two-minute overall verification budget. Account
storage errors, unsupported modes and a stopped daemon exit immediately with
repair/start and reconnect instructions. This mode is useful when sign-in is completed in an
already attached terminal. A disconnect does not create another profile. The daemon
recovers unfinished operations after restart; a cancelled operation cannot be
resumed into a new login.

Malformed arguments and missing/conflicting scopes exit 2. Daemon/runtime
errors, provider mismatch, failed transitions and confirmed cancellation exit 1.
API error codes and request IDs are retained for diagnosis. No credential value
is accepted as a command-line argument. Quota exhaustion does not rotate accounts.

### Known limitations of live login output

Terminal credential masking is best-effort. A credential name split by spaces
(for example `Author ization=...`), or a credential continuation shaped like a
code-entry prompt, can be displayed without masking. In the audited fake-provider
cases, exposure was limited to the local terminal display: the corresponding
API responses, database/WAL, SSE, daemon logs and other inspected files did not
contain the output-only value. This is scoped evidence, not a guarantee for
arbitrary provider output.

Run `ao account login` in a private terminal. Do not share its screen or record
the terminal during sign-in, and do not paste API keys or tokens into this flow.
Terminal scrollback or external recording may retain visible output even though
the CLI does not save a transcript.

## Orchestrator handoff

`ao orchestrator replace --project <project-id> --from <session-id>` accepts a
durable handoff; it does not wait for completion. Keep an explicit
`--operation-key <canonical-uuid>` to safely reconcile a lost response.
`ao orchestrator replacement get <operation-id> --json` reads the persisted phase
and evidence without advancing it; `retry` and `cancel` are phase-gated.
`replacement intake <operation-id> --json` reads pending messages and worker
reports without acknowledging or dispatching them.

Local orchestrator Chats also offer the AO-native `/handoff` command and an
acceptance receipt. Phase 1 supports Claude Code Chat/TUI sources and a Claude
Code Chat successor only. Preparation, immutable evidence, same-conversation
stop/resume verification, and writer fencing remain daemon responsibilities.
Pending notifications prevent completion. See the bundled
[orchestrator command guide](../../backend/internal/skillassets/using-ao/commands/orchestrator.md)
for command flags and recovery limits.
