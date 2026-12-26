# ao artifact

Register files in the session's artifact directory as its deliverables.

## Syntax

```text
ao artifact add <path>...
```

A path is absolute, or relative to the artifact directory. It names a regular
file or a bundle directory (`.icon`, `.app`, `.bundle`, `.xcassets`), which is
listed as one artifact.

## What belongs in the artifact directory

- A durable file the human asked for or a finished output the human needs
  to review to make a decision, such as a preview clip, demo or comparison page.
  An orchestrator instruction counts as a user request only when it says the
  human asked for that output.
- Files a deliverable needs to work, such as images a page links to. Keep the
  relative links between them intact. Register and attach only the entry file
  unless the user also asked for a supporting file as a separate deliverable.

For local and cloud HTML, embed small assets and use relative links for large
media. Download saves only the selected file. For offline use, provide a
self-contained file or a single archive with the page and its dependencies
in the same relative layout.

Only sessions with a registered deliverable may store an unregistered
diagnostic needed for a [failure attachment](report.md).
Other working material goes in the system temp directory unless
the user asked for it: frames and partial renders, drafts, downloaded inputs,
caches, build output, logs, and the scripts that generate the deliverable. Do not
write deliverables into the git workspace, even temporarily or under `docs/` or
`notes/`.

A chart, table, or diagram that answers a question in a chat goes in the thread
(`html_render`), not here.

## What registering does

Only registered files are listed as the session's artifacts. Other files stay in
the directory, so a page's relative links to its images keep working, but they
are not listed. A session that registers nothing lists the files at the root of
its artifact directory instead.

Register each deliverable once, as soon as it exists:

```bash
ao artifact add report.html
```

- **Edits** need no command. AO records new versions on its own.
- **A renamed or moved file** stays registered and keeps its version history and share link. Rename it with `mv` in the artifact directory.
- **A copied file** is a new file. Link the worker's original deliverable instead of copying it to your artifact directory.
- **Supporting files**, such as a page's images, stay unregistered.

The command prints how many files stay unlisted and names the ones at the root
of the directory. If one of those is a deliverable, register it too.

`ao report --artifact` does not register a file. Neither does keeping a render
with `ao render --artifact` or `artifact: true` in `html_render`: run
`ao artifact add` on the path it returns.
