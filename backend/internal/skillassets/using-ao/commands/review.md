# ao review

Manage Orchestrator's native code reviewer for a worker's PR.

Orchestrator's reviewer is an isolated reviewer agent for implementation PRs owned by a
worker. To review that worker's PR, use `ao review trigger`. Inside a worker,
the review commands default to the calling session (`AO_SESSION_ID`), so
`ao review trigger` reviews your own implementation PR. An orchestrator passes
the implementation worker's session id.

For a requested review of someone else's PR, spawn or use a normal review-only
worker without claiming or attaching the target PR. That worker submits the
requested provider review and comments directly. Route authorized follow-ups to the same worker. Do not run `ao review trigger`,
create an ownership-only placeholder, or require an implementation owner just
to review the PR.

Orchestrator's review is internal. An Orchestrator approval is not a GitHub approval: it does not
satisfy required or independent-account reviews or branch protection, and it
does not authorize merging.

## Syntax

```
ao review <subcommand> [args] [flags]
```

The review loop can be inspected, submitted, cancelled, or triggered again.

Automatic review pauses while a PR is a draft. After Orchestrator observes that it is
ready, its head becomes eligible on a later sweep once the worker meets the idle
gate. Explicit review triggers can still review drafts.

## Subcommands

---

### ao review ls

List review runs for a worker session (default: the calling session). Alias: `list`.

**Syntax:**
```
ao review ls [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--json` | Output reviews as JSON | - |

`--json` prints `{reviewerHandleId, reviews[]}`. Each review has `prUrl`,
`prNumber`, `status` and `latestRun` (`status`, `verdict` (`approved` or
`changes_requested`, or empty while the run is still going or when it
failed, was cancelled or was superseded), `body`, `failureReason`).

**Example:**

```bash
ao review ls mer-3
```

---

### ao review submit

Record a reviewer's result for a worker's PR.

**Syntax:**
```
ao review submit [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--body string` | Review body: a path to a Markdown file, or `-` to read from stdin | - |
| `--body-json string` | Review body as one JSON string (a path, or `-` for stdin), so a shell-restricted reviewer can write any character as a JSON escape. Cannot be combined with `--body` | - |
| `--review-id string` | Id of the GitHub PR review just posted (the `.id` from the `gh api` POST that created the review) | - |
| `--reviews string` | JSON review results array or object: a path, or `-` to read from stdin | - |
| `--run string` | Review run id | Required |
| `--session string` | Worker session id (or pass it as the positional argument) | - |
| `--verdict string` | Review verdict: `approved` or `changes_requested` | Required |

Each `ao review submit` sends the result at most once. The CLI first checks the
loopback daemon's identity and readiness; if that check fails, nothing is sent
and the error says why. If the request was sent but no valid result came back,
or the daemon answered with a server error or rejected a batch of several
results, some results may already be recorded: the command reports the result
as unconfirmed, keeps the daemon's error code and request ID, and does not
retry. Check the runs with `ao review ls` before deciding to submit the same
results again; repeating identical results for a run that already recorded them
is safe.

**Examples:**

```bash
# Submit an approved review for session mer-3
ao review submit mer-3 --run review-run-1 --verdict approved
```

```bash
# Submit a changes-requested review with a body from stdin
echo "Please fix the null check on line 42." | ao review submit --session mer-3 --run review-run-1 --verdict changes_requested --body -
```

---

### ao review cancel

Cancel every running review for a worker's PR (default: the calling session). Alias: `stop`.

**Syntax:**
```
ao review cancel [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--session string` | Worker session id (or pass it positionally) | - |

**Example:**

```bash
ao review cancel mer-3
```

---

### ao review trigger

Start Orchestrator's reviewer on a worker's open PR heads (default: the calling session).
Aliases: `execute`, `restart`. Reviewer panes cannot run it.

**Syntax:**
```
ao review trigger [worker-session-id] [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--session string` | Worker session id (or pass it positionally) | The calling Orchestrator-managed session |
| `--pr string` | Review only this session's implementation PR URL, attaching it to the session first if Orchestrator does not track it yet (never from another active session). Do not pass an external review target | Every eligible PR on the session |
| `--agent string` | Reviewer agent for this pass only (alias `--harness`) | Session reviewer, then project reviewer, then the project's default worker agent |
| `--model string` | Reviewer model for this pass only | As above |
| `--effort string` | Reviewer reasoning effort for this pass only | As above |
| `--rerun` | Review a head that already has a review again, or add a reviewer with a different agent alongside one that is still running | - |
| `--no-inject` | Leave the session's review auto-inject setting unchanged | Auto-inject is turned on |

Orchestrator fetches the session's PRs fresh from the provider before deciding what is
due, so the pass covers the commit really on the PR. Right after opening a PR,
pass `--pr <url>`.

A head that is already being reviewed, or already has a review, is not reviewed
again: the command exits 1 with `REVIEW_ALREADY_RUNNING` or
`REVIEW_HEAD_ALREADY_REVIEWED` and says what to do. Push new commits, or pass
`--rerun`. The trigger re-reads the PR from the provider first; if you
just pushed and it still says already reviewed, wait a few seconds and retry. The same reviewer agent never runs twice on one head at the same time.
When Orchestrator cannot fetch the PR from the provider and the stored head was already reviewed, it does not report the head as already reviewed: the command exits 1 with `REVIEW_INVALID` (HTTP 422) and says it "could not fetch … from the provider; try again shortly". Retry once the provider is reachable. If the stored head was not reviewed yet, the review can still start from the stored facts.

By default the command turns on the worker session's review auto-inject. The
reviewer posts an inline GitHub comment for each change it requires, and Orchestrator
forwards those comments to the worker like any other review comments. An
approval adds no comments, so check the verdict with `ao review ls`. If a run
shows `failed` or `cancelled`, trigger again; nothing else reports it.

**Examples:**

```bash
# Inside a worker: request a review of this session's PR once it is ready
ao review trigger
```

```bash
# Orchestrator: review a worker's PR with a specific reviewer
ao review trigger mer-3 --agent codex --model gpt-5.5
```

```bash
# Add a second opinion on the same commit while the first reviewer runs
ao review trigger --agent claude-code --rerun
```
