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
| `ao session answer <id> [<answer>...]` | `GET /api/v1/sessions/{id}/conversation`, then `POST .../conversation/approvals/{requestId}/resolve` or `.../inputs/{requestId}/resolve` |
| `ao subagent start "<brief>"`       | `POST /api/v1/sessions` with `kind: subagent` and the calling session, or `--session`, as parent; `--wait` then polls `GET /api/v1/sessions/{id}/subagent-result` |
| `ao subagent ls [<session-id>]`     | `GET /api/v1/sessions?kind=subagent` |
| `ao subagent wait [<id>...]`        | `GET /api/v1/sessions/{id}/subagent-result` until each has finished. Read by the session that started it, a result is not delivered to that session again. |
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
canonical when configured, otherwise origin. A full PR/MR URL may name either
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
