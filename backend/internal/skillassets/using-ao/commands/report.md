# ao report

Persist a meaningful worker report for durable delivery to the active project
orchestrator.

## Syntax

```text
ao report <free-form-text>
ao report --checkpoint --note <text> [--follow-up <id>] [output flags]
ao report --needs-input --note <text> [output flags]
ao report --stuck --note <text> [output flags]
ao report --done --note <text> [--follow-up <id>] [output flags]
ao report --waiting --note <text>
```

Under Orchestrator V2 a worker of an orchestrator has three reports:

```text
ao report --done --note <text> [--follow-up <id>] [output flags]
ao report --blocked --note <text> [--follow-up <id>] [output flags]
ao report --waiting [--for <duration>] --note <text>
```

There free-form text and `--checkpoint` are refused, and `--needs-input` and
`--stuck` are recorded as `--blocked`.

`--note` and free-form text are each limited to 1000 characters; a routine worker's `--done` note may use up to 4000.

Output flags are repeatable:

```text
--artifact <absolute-path>
--pr-created <pr-or-mr-url>
--pr-reviewed <pr-or-mr-url>
```

Use reports for meaningful transitions, decisions, blockers, required input,
outputs, and terminal judgment. Do not file a report for routine commands. Outputs do not
imply completion, and `--done` does not terminate the session.

Attach finished files the human asked for or needs to review to make a decision,
such as a preview clip, demo or comparison page. An orchestrator instruction
counts as a user request only when it says the human asked for that output.
An instruction like "register each still" alone does not override these rules.

Use `--artifact <absolute-path>` on the report for the milestone that produced
the deliverable. Attach only its entry file. The path must be in the session
artifact directory; mention issues, links, and other URLs in the note.
Attaching a file does not register it. For a deliverable, run
[`ao artifact add`](artifact.md) before attaching it.
In a chat session, an HTML file from the artifact directory that you attach
with `--artifact` also shows in the thread.

Routine test logs, command output, scratch notes, and intermediate diagnostics
are working material, not deliverables. Do not attach them unless requested or
needed to explain an actionable failure. Summarize validation in the report note;
when a separate deliverable is useful, prefer one consolidated report over
individual logs. Ordinary progress updates and concise final answers do not
need separate artifact files.

Saving a local artifact or attaching its reference to an Orchestrator report is not
external publishing authorization. Publish externally only within the
user-authorized scope.

`--pr-created` and `--pr-reviewed` accept complete GitHub PR or GitLab MR URLs.

`--needs-input` requests immediate non-interrupting delivery. `--stuck`
requests immediate delivery plus a rate-limited interrupt. Informational work
batches for up to one hour, while the first done report opens a fixed five
minute settlement window.
Under Orchestrator V2, `--blocked` (a question, or you cannot proceed) and
`--done` wake the orchestrator after a gather window of up to 20 seconds, so
reports arriving together come in one wake. When the orchestrator's
`doneReports` setting is `log`, a done report that nothing is waiting for does
not wake it and rides along with its next wake instead. A done report is never
dropped.

If your turn ends mid-task without any report, the orchestrator gets one note
that you stopped without reporting, once per idle stretch, until you report or
are given new work. Whether that note wakes it depends on its `silentWorkers`
setting: `wake` wakes it, `log` (the default) brings it along with the next
wake, and `off` sends no note at all. If you are deliberately waiting, such as for CI, say so
with `--waiting`; it covers the current turn only and does not wake the
orchestrator. Add `--for` with how long you expect to wait (1m to 24h); if you
are still quiet after that, the orchestrator gets one note saying so, under the
same `silentWorkers` setting (none when it is `off`):

```bash
ao report --waiting --for 20m --note "CI running on PR #42"
```

When the orchestrator sets a follow-up about you, it sends you its id. Once
that work is finished or the condition is true, report it with that id on a
`--done` (or `--blocked`) report; that report closes the follow-up. A
`--waiting` report can't carry it, and neither can a report that goes to a
parent session instead of the orchestrator. Use the id only for that report: it
answers that follow-up and nothing else, so when your assigned work is complete
too, also send a plain `--done` report without the id:

```bash
ao report --done --follow-up fu_3f9a2c1d7e4b --note "CI passed on PR #42"
```

An exact repeat of a report the orchestrator has not received yet is counted
on that report instead of sent again.

**Examples:**

```bash
ao report --blocked --note "Need the staging API key to run the e2e suite."
ao report --done --note "Ready for review." \
  --pr-created https://github.com/owner/repo/pull/88
```
