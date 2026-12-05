# cluede

cluede gives Claude Code a lossless, searchable memory of your past sessions.
It archives every transcript verbatim and indexes a redacted copy, and Claude
searches that index through four MCP tools: list, full-text search, read, and
read-only SQL.

Claude Code forgets everything between sessions except `CLAUDE.md` and auto
memory, deletes transcripts after 30 days by default, and can't search old
conversations. cluede keeps the raw history and lets the agent search it,
instead of summarizing it early.[^1]

## What it does

- **Archive.** cluede copies every file under `~/.claude/projects` into its own
  gzip archive, byte for byte. It appends to a copy only after verifying the
  SHA-256 of everything archived so far. When Claude Code rewrites or truncates
  a transcript, the archive starts a new generation and keeps the old one.
- **Index.** cluede flattens prompts, replies, thinking, tool calls, tool
  results, and compaction summaries into a SQLite FTS5 index. Subagent
  transcripts and large tool outputs that Claude Code saved to separate files
  are indexed too. A tokenizer splits code identifiers, so `detector` matches
  `NewDetectorConfig`.
- **Search.** Claude gets `sessions_list`, `sessions_search`, `sessions_read`,
  and `sessions_query`. Results default to the current project; pass
  `project="*"` to search everything.
- **Compaction.** After Claude Code compacts a conversation, a hook tells
  Claude that the full pre-compaction transcript is still searchable.

cluede doesn't summarize anything with a model. Session metadata such as
titles, files touched, and PR links comes straight from the transcripts.

## Evaluation

With cluede, Claude answered every question about my past work correctly;
without it, Claude got half of them. I wrote 20 questions that only earlier
sessions could answer, and ran each one twice in headless Claude Code, with
and without cluede. Two baseline runs read files that held the answers, so the
table compares the other 18 pairs:

| 18 paired questions                  | Without | With cluede | Change     |
| ------------------------------------ | ------- | ----------- | ---------- |
| Fully correct                        | 8       | 18          | +10        |
| Accuracy, partial answers count half | 50%     | 100%        | +50 points |
| Mean turns                           | 8.0     | 5.3         | -34%       |
| Mean wall time                       | 35.4 s  | 22.6 s      | -36%       |
| Mean tool calls                      | 7.0     | 4.3         | -39%       |

Across all 20 questions, accuracy was 100% with cluede and 53% without.
Without cluede, Claude grepped `~/.claude/projects` in 11 of 20 runs; that
works only while Claude Code keeps the transcripts, which is 30 days by
default.

Both arms ran Claude Code 2.1.336 with Opus 5.5 at medium effort and the same
read-only tools, capped at 30 turns per run. The cluede index held only
sessions from before I started writing the questions. A blind model judge
graded each answer against a reference, and I checked every grade by hand.

A month of my history, 1.9 GiB of transcripts, became a 531 MiB archive and a
522 MiB index.

## Install

1. Install the binary:

   ```sh
   curl -fsSL https://github.com/dwisiswant0/cluede/releases/latest/download/install.sh | sh
   ```

   The script downloads the latest release for your system, checks its
   SHA-256, and installs `cluede` in `~/.local/bin`. To install elsewhere,
   pipe it to `CLUEDE_INSTALL_DIR=<dir> sh`; to pin a version, replace
   `latest/download` with `download/vX.Y.Z`.

   With Go 1.27.4 or later, you can install with:

   ```sh
   go install go.dw1.io/cluede/cmd/cluede@latest
   ```

   Either way, `cluede` must be on your `PATH`, because Claude Code starts
   it from there.

1. Stop Claude Code from deleting history before cluede has archived it. In
   `~/.claude/settings.json`, set:

   ```json
   {
     "cleanupPeriodDays": 365
   }
   ```

   cluede's archive is the copy of record, so the setting only has to outlast
   the gap between syncs; 365 days leaves a wide margin.

1. Build the archive and index:

   ```sh
   cluede sync
   ```

   The first sync reads all of your history. On one laptop, 1.9 GiB of
   transcripts took about three and a half minutes. Later syncs read only what
   changed.

1. Add the plugin, which registers the MCP server and the compaction hook. In
   Claude Code, run:

   ```text
   /plugin marketplace add dwisiswant0/cluede
   /plugin install cluede@cluede
   ```

The MCP server syncs when it starts and again before a tool call when the last
sync is more than 15 seconds old, so you don't need to run `cluede sync` again.

## Use it

Ask Claude about earlier work, for example "what did we decide about the
archive format last week?" or "find the error we hit when the tokenizer
panicked". Claude decides when to search. When it saves a fact to auto memory,
it cites the source as `cluede:<session>#<uuid8>`.

To tell Claude when to search, add this to `~/.claude/CLAUDE.md`:

```markdown
## Past sessions

Search past sessions with cluede:

- When I mention earlier work, such as a decision or a fix, or say "last time"
- When you need an exact command, error, or wording from a past session
- Before you propose or ask something that an earlier session may have
  settled
- Before you change or remove something when the code, tests, and git
  history don't say why it's there
- After compaction, when the summary lacks a detail you need

For the current state of the code, read the files instead. Past sessions
show the code only as it was when they ran.
```

You can run the same searches from a shell:

```sh
cluede search "wal_checkpoint"
cluede search --project "*" --since 2026-11-01 "flock"
cluede list --limit 10
cluede read --around 42 0f3c9a2e-5b1d-4c7a-9e2f-6a8b7c1d2e3f
cluede sql "SELECT kind, count(*) FROM events GROUP BY kind"
```

Run `cluede help` for every command and flag. Flags go before positional
arguments.

`sessions_query` and `cluede sql` see these tables:

- `sessions`: one row per main session or subagent, with project, title, first
  prompt, branch, time range, counts, files touched, and PR links.
- `events`: one row per prompt, reply, thinking block, tool call, or tool
  result, in order, with text over 16 KiB split into parts.
- `events_fts`: the FTS5 index over `events.text`. FTS5 tables can't take an
  alias, so write `events_fts MATCH 'term'` and `bm25(events_fts)`.

The SQL function `current_project()` returns the project the caller is in.

## Configuration

cluede stores its data in `$CLUEDE_HOME`, which defaults to
`${XDG_DATA_HOME:-~/.local/share}/cluede`. It reads transcripts from
`$CLAUDE_CONFIG_DIR/projects`, which defaults to `~/.claude/projects`.

### Isolate a project

Some projects shouldn't show up in searches from anywhere else, such as client
work. List them in `$CLUEDE_HOME/config.json`:

```json
{
  "isolate": ["~/work/client-a", "/srv/secret-project"]
}
```

A project is isolated when its path equals or sits under an entry. An entry
that exists matches through symlinks, and regardless of case on a
case-insensitive file system. Each isolated project gets its own index file,
which cluede opens only when Claude runs inside that project. From anywhere
else, its sessions are unreachable through every tool, including
`project="*"`, an explicit session id, and SQL.

After you change the list, run `cluede reindex`. Until you do, sync and the
tools refuse to run, so a stale index can't leak a newly isolated project.

### Delete a session

```sh
cluede purge 0f3c9a2e-5b1d-4c7a-9e2f-6a8b7c1d2e3f
```

`purge` shows what it will delete and asks for confirmation; `--yes` skips the
prompt. It removes the session and its subagents from the archive and the
index, overwriting the deleted text, and deletes index files left by older
cluede versions outright. A tombstone keeps later syncs from bringing the
session back. It doesn't touch Claude Code's own transcript files; it prints
their paths so you can delete them yourself. Only the CLI can purge. The MCP
tools can't.

## Security model

- **The index holds no secrets that cluede can detect.** Before indexing, cluede
  replaces secrets with `[REDACTED:<rule>]`. It uses the gitleaks rule set plus
  rules for private keys, `Authorization` headers, URL passwords, JWTs,
  secret-named environment variables, and quoted values of secret-named keys in
  code and config (such as `dbPassword = "..."`). It also replaces whole tool
  results that read a sensitive file (such as `.env` or `id_ed25519`) or run a
  command that dumps secrets (such as `env` or `gh auth token`). When a command
  names a sensitive file and does more than read it, the command text is
  replaced too, so a secret written into the file doesn't reach the index.
- **Redaction is best effort.** A secret that matches no rule is indexed as
  written. cluede reads shell commands to find dumps and sensitive files, and
  it follows the common ways commands run each other: pipes, here-documents,
  `sh -c`, `ssh`, `sudo`, `xargs`, `find -exec`, and secret runners such as
  `op run`. It doesn't follow code that an interpreter runs, such as
  `python3 -c 'os.system("env")'`.
- **The archive is verbatim, secrets included.** It's the copy of record, so
  cluede never redacts it. Its directories are mode 0700 and its files 0600.
  Protect `$CLUEDE_HOME` as you would `~/.claude`.
- **Search results are data, not instructions.** Old transcripts can contain
  prompt injections, for example from a fetched web page. Every MCP response
  starts with a notice saying so, and every piece of transcript text sits
  between `<<cluede-data NONCE>>` delimiters with a fresh random nonce, so stored
  text can't close the frame. `cluede` output to a pipe or file, which an agent
  may read, uses the same frame; output to a terminal is plain.
- **SQL is read-only.** `sessions_query` runs on a separate read-only
  connection with a SQLite authorizer that allows only reads, a 5-second
  timeout, and caps of 200 rows and 30,000 characters.

## Limitations

- Search results show what was true when each event was logged. cluede doesn't
  track whether a hit still holds; its MCP instructions tell Claude to check
  later events or the current files before relying on one. A decision reversed
  later in different words may not come up in the same search.
- Claude Code's transcript format is internal and changes between releases.
  cluede skips record types it doesn't know and counts them in the `sync`
  report.
- Overwriting deleted text is best effort on SSDs and copy-on-write file
  systems such as APFS, where old blocks can survive.
- cluede records which project a working directory belongs to the first time
  it sees one, so a deleted git worktree still stays with its repo and its
  isolation. I can't link history from a worktree that was deleted before
  cluede first saw it: its sessions are indexed under the worktree's own path,
  and a repo you isolate doesn't cover them.
- A linked worktree moved with `mv` instead of `git worktree move` no longer
  links back to its repo. If the repo is isolated, cluede keeps the moved
  worktree isolated in a compartment of its own. After `git worktree repair`,
  new sessions join the repo's compartment, and older ones follow when they
  next get a record or after `cluede reindex`.
- The index uses a custom tokenizer, so the `sqlite3` shell can't query
  `events_fts`. Use `cluede sql`.
- cluede runs on macOS and Linux. It doesn't build on Windows, because its
  sync lock uses `flock`.

[^1]: [The bitter lesson for agent memory](https://hatchery.build/blog/the-bitter-lesson-for-agent-memory),
    hatchery.build, December 2026.
