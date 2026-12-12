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

- A finished deliverable the user asked for or will open directly: a document,
  page, dashboard, image, video, dataset, or export.
- Files a deliverable needs to work, such as images a page links to. Keep the
  relative links between them intact.

Everything else is working material and goes in the system temp directory unless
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
- **A copied file** is a new file, so run `ao artifact add` on the copy if it is a deliverable.
- **Supporting files**, such as a page's images, stay unregistered.

The command prints how many files stay unlisted and names the ones at the root
of the directory. If one of those is a deliverable, register it too.

`ao report --artifact` does not register a file. Neither does keeping a render
with `ao render --artifact` or `artifact: true` in `html_render`: run
`ao artifact add` on the path it returns.
