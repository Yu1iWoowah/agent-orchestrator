# ao orchestrator

Manage orchestrators. `ls` lists orchestrator sessions. The other subcommands
are the Orchestrator V2 names for project commands and call the same daemon
routes: an orchestrator's ID is its project ID, so `ao project ...` and
`--project <id>` keep working. In V2, pass your ID as `--orchestrator <id>` to
`ao spawn` and `ao session` commands; it is an alias of `--project`.

## Syntax

```
ao orchestrator <subcommand> [flags]
```

## Subcommands

---

### ao orchestrator ls

List orchestrator sessions. Aliases: `ls`, `list`.

**Syntax:**
```
ao orchestrator ls [flags]
```

**Flags:**

| Flag | Meaning | Default / Required |
|---|---|---|
| `--json` | Output as JSON | - |

---

### ao orchestrator get

Fetch one orchestrator's config. Same as `ao project get`.

```
ao orchestrator get <id> [--json]
```

---

### ao orchestrator set-config

Update an orchestrator's config. Same flags as `ao project set-config`,
including `--orchestrator-rules`, `--agent-rules`, `--done-reports`,
`--silent-workers`, `--paused` and `--digest on|off` (off by default: on
shows the user your background updates as chat messages; off keeps nothing
for them).

```
ao orchestrator set-config <id> [flags]
```

---

### ao orchestrator set-objective-rules

Replace the rules an orchestrator follows for its objective, and attach or
remove its PR watch tool. Attach PR watch only when the objective has you come
back to the same pull requests, or the user asks you to watch one. Watches
already set still fire after it is removed. Enabling the tool creates no watches.
Record which PRs qualify, the trigger and the next action in the rules, then
use `ao follow-up watch --pr` for each qualifying PR. Add a daily 9 am brief
only when the objective needs it. Turning it off preserves user-created routines. Pass the whole
text; an empty string clears them, and the orchestrator then writes its own.
These are separate from `--orchestrator-rules`, which are the user's and win
where they differ. The objective itself is changed only by the user, in the
orchestrator's settings.

```
ao orchestrator set-objective-rules <id> [--rules "<text>"] [--pr-watch on|off] [--pr-watch-limit <n>|all] [--morning-brief on|off] [--json]
```

`--pr-watch-limit` is how many different PRs the orchestrator may watch at once,
5 by default and at most 50 (`all`). Raise it only when the user asks you to
watch more or all of their PRs; a new objective starts again at 5.

---

### ao orchestrator pause / unpause

Shorthand for `ao orchestrator set-config <id> --paused true|false`. While
paused, nothing wakes the orchestrator except the user's messages, which still
bring waiting reports along. Pausing takes effect at once, without a restart, so
the `orchestrator.yaml` in the orchestrator's prompt can be older.

Nothing held is lost:

- Blocked and done reports, routine results, due follow-ups and due routines wait for the
  unpause. They come in one message that starts `While paused:` with a summary
  of each, followed by the details.
- What you write on a background wake becomes a line in the user's digest when the
  digest is on. When it is off, it waits and is sent after the unpause, unless it
  starts with `[digest]` and has no question mark: that is dropped, as usual with
  the digest off. Answers to the user's own messages are never held: give them
  right away.

```
ao orchestrator pause <id> [--json]
ao orchestrator unpause <id> [--json]
```

---

### ao orchestrator routine

Same as `ao routine`; see commands/routine.md.

```
ao orchestrator routine add <id> --name <name> --schedule "<cron>" <instruction>
ao orchestrator routine list [id]
ao orchestrator routine remove <routine-id> [--orchestrator <id>]
ao orchestrator routine pause|resume <routine-id> [--orchestrator <id>]
```

## When reports reach you

These `set-config` settings decide which worker reports wake an Orchestrator V2
orchestrator. The others come with its next wake or the user's next message.

| Setting | Value | What happens |
|---|---|---|
| `--done-reports` | `wake` (default) | A done report wakes you |
| | `log` | It waits for your next wake, unless a follow-up is waiting for it or no other worker is still running |
| `--silent-workers` | `log` (default) | A worker that stopped mid-task without reporting adds one note to your next wake |
| | `wake` | That note wakes you |
| | `off` | No note is written |

A routine worker's result wakes you whatever these are set to, unless you are
paused. The finer timing:

- **Gathering:** while you are idle, a report that wakes you waits up to 20
  seconds, so reports arriving together come in one wake.
- **Repeats:** when a worker sends the same blocked report again within 15
  minutes of one you received, the repeat does not wake you at once. It comes
  with your next wake, or wakes you when the 15 minutes are over. A blocked
  report with different text wakes you as usual.
- **Overdue waits:** when a waiting report named how long (`--for`) and the
  worker is still quiet after that, you get one note. It follows
  `--silent-workers`: it wakes you on `wake` and is not written on `off`.
- **Old done reports:** a done report that has waited 60 minutes for a wake also goes to
  the user's digest when the digest is on. You still get it with your next wake.

The digest is off by default and the user turns it on in the orchestrator's
settings. While it is off, a reply that starts with `[digest]` is dropped,
unless it asks the user a question with a question mark: that goes to the chat
like any other reply, so it waits while the user is writing and follows the pause rules above.

## Examples

```bash
# List all orchestrator sessions
ao orchestrator ls
```

```bash
# List orchestrator sessions as JSON
ao orchestrator ls --json
```

```bash
# Replace your rules and wake on every done report
ao orchestrator set-config my-orch --orchestrator-rules "<text>" --done-reports wake

# Hold every wake until unpaused
ao orchestrator pause my-orch
```

### ao orchestrator replace

Accept a durable handoff for the current project orchestrator. Acceptance returns
before preparation or retirement finishes; it is not proof of completion.

```bash
ao orchestrator replace --project <project-id> --from <source-session-id> \
  --operation-key <canonical-uuid> --json
```

`--project` (`-p`) and `--from` are required. `--operation-key` is optional; the
CLI generates a UUID if omitted. Supply and retain your own key when retrying
after an unknown response: repeating the same key only reads the same operation.
A different key does not override an active replacement. Phase 1 accepts only
Claude Code Chat or TUI sources and a configured Claude Code Chat successor;
unsupported sources are refused before retirement.

The daemon asks the source to write the configured shared handoff document, then
verifies its managed write receipt, freezes it, and publishes the complete
transcript and manifest as immutable evidence. It waits for the source's current
work to settle, without interrupting workers. Source worktrees, dirty files, and
untracked files are retained. The successor must pass a same-native-conversation
stop/resume and fresh acknowledgement before receiving the shared writer lease.

In a local orchestrator Chat, `/handoff` invokes the same daemon operation. It is
an AO composer command, not a message to the provider. The composer retains the
request identity for safe retry and shows an acceptance receipt with a read
command. Send or remove attachments and references first. Worker, cloud, remote,
terminated, and TUI views do not offer this composer command; a local TUI source
may still be submitted through the CLI.

### ao orchestrator replacement get / retry / cancel

```bash
ao orchestrator replacement get <operation-id> --json
ao orchestrator replacement retry <operation-id> --json
ao orchestrator replacement cancel <operation-id> --json
```

`get` reads durable phase, waiting/recovery reasons, safe provisioning-attempt
receipts, and evidence references without advancing the operation. `retry`
continues the same operation and bound successor only when its persisted facts
permit it. A known failure before native launch may retry that same seed; an
uncertain launch never starts a second successor. `cancel` is allowed only before
source shutdown. Neither command is an unconditional restart or rollback.

Pending worker notifications remain visible in `notifying`; acceptance, a spawn
ID, queue-drain acceptance, and provider idleness are not completion receipts.

If `recovery_required` retains a resume intent without a launch receipt, inspect
`resumeEvidence`, `controlAttempts`, `retainedRetry` and `operatorGuidance` in
`get --json`. `retainedRetry.failure` is the cause recorded when that Retry was
accepted, not a later polling failure. Retry only reconciles retained ownership;
absence of a receipt does not prove absence of a live provider. The same
`replacement retry <id>` is the restricted recovery entry: after a strongly
confirmed stop, an unchanged pre-launch capability/owner proves the intent did
not cross launch admission and records an archived no-launch receipt. Retry
again to authorize its new attempt. If capability rotated, reconciliation only
looks up the exact reserved generation or reconnects an existing host with
required same-native replay; it cannot start a provider or fall back fresh.
Positive replay/owner evidence lets the operation continue to its probe. Missing
host, changed owner, incomplete history or unknown evidence preserves the fence.
Inspect `get --json` after each step. Do not clear the intent, edit the database,
revive the retired source, or start a fresh conversation. This interface provides
no force-relaunch authority.

On Unix, positive runtime stop proof covers the AO-owned provider process group,
not tools that detached into their own groups, workers, or user-managed services.
Retired AO capabilities remain fenced. On Windows, Job Object cleanup provides
the positive process-tree proof. Host descriptor removal may finish after a
positive stop receipt; that cleanup delay is not a failed provider stop.

### ao orchestrator replacement diagnose / repair

These operator commands are data-only. Diagnose returns raw-row and latest
sealed-snapshot revision/digest pairs without raw bytes or controller secrets.
Repair requires explicit authorization of both pairs:

```bash
ao orchestrator replacement diagnose <operation-id> --json
ao orchestrator replacement repair <operation-id> \
  --expected-revision <row-revision> --expected-digest <row-sha256> \
  --snapshot-revision <sealed-revision> --snapshot-digest <sealed-sha256> --json
```

Only a corrupt row with a trusted snapshot and preservable managed/native facts
can be repaired. A stale CAS, healthy row, unknown fact, or absent snapshot is
refused and keeps the fence. A successful repair reads as `recovery_required`;
it does not operate the provider, release intake, or unfreeze a writer. Only a
positively pre-stop operation may subsequently use Cancel. An uncertain native
launch on a healthy row cannot be cleared through repair.

Do not downgrade to a version that cannot interpret the durable replacement
schema while any operation remains active.

已完成的 operation 若含 `notificationCompletion` 或 `workerFYIPayload`，同樣不能降版到不相容的 build：舊版 strict decoder 無法讀取這些 facts，包含 retired source 的查詢路徑。保留這些歷史時須使用相容版本；不要刪除欄位或改寫資料庫來迎合舊版。

### ao orchestrator replacement intake

```bash
ao orchestrator replacement intake <operation-id> --json
```

Read canonical pending input and worker reports, including attachment references.
Reading does not claim or acknowledge them and does not confirm native delivery.
Inputs arriving after the frozen transcript cutoff remain separate from that
immutable export. Never-dispatched messages transfer with their original
identity and content; source history is retained.

### ao orchestrator replacement prepared

This agent-facing command submits the source's managed write receipt. Use the
operation, attempt, nonce, path, and hash supplied by the daemon's preparation
prompt; do not invent a receipt or manually freeze documents.

```bash
ao orchestrator replacement prepared <operation-id> \
  --attempt <attempt-uuid> --nonce <nonce-uuid> \
  --path <configured-relative-path> --hash <sha256> \
  --write-receipt-id <managed-write-receipt-id> --json
```

It requires the owning source's `AO_SESSION_ID` and `AO_BROWSER_CAPABILITY`.
Submission alone does not mark preparation verified or activate a writer.

### Worker FYI notification receipts

`replacement get <operation-id> --json` 的 `notificationReceipts` 是逐筆持久化的通知證據：

- `pending`：尚無正面 delivery 證據；busy／blocked／draft／exited 不代表已送達。
- `uncertain`：可能已寫入或仍在處理，但沒有足夠回條。TUI 不盲重送；同 canonical conversation 的 Chat 使用原 ContactID 去重。
- `accepted`：Chat 已有 canonical automation message，或 TUI 有相符 runtime/native 的私有 coordination checkpoint。不代表已讀、已執行或 D 的 ACK。
- `skipped`：有正面 terminated worker 事實，不把未知 liveness 當 terminated。

只有全體目標都有 accepted／skipped 回條，才產生 `notificationCompletion` 的 counts／receipt hash 並完成 operation。targets 與通知歷史保留；不靠清空 pending targets 完成。通知未完成時維持 `notifying`，successor 已 release 的一般 intake 不因此重新被 hold。不要為了處理 uncertain 另送新 key、強寫 completed、清除 receipt 或喚回 retired source。


activation 排除 task preparation。hibernated 或尚未 ready 的 Chat worker 可先將 FYI 原子排入 durable queue，等下次自然喚醒才派送，不主動 wake 或 interrupt。TUI 必須取得正面 native idle 與 empty composer 證據；未知畫面保持 pending。相符的 coordination hook 與接受回條在同一筆交易保存，後續 prompt 或 owner epoch 不會抹掉證據。

正面 no-write 結果才允許再次 guarded attempt；每個目標有獨立、有界的 retry 額度。`DELIVERY_RETRY_CAPACITY` 表示該目標額度已用滿，不影響其他目標或正面 accepted／terminated 回條收尾。不要只為改變通知狀態而 kill worker。

若成功回應帶有 `notificationReceiptsUnavailable: true`，代表 operation 已提交，但附帶的 receipt projection 暫時無法讀取。使用回應中的 `readCommand` 重讀；不要因缺少回條細節就以新 operation key 重送 mutation。
