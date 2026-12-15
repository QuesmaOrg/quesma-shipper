# The shipper

What runs on each developer machine: how it works, what it collects, and how to use and configure
it. Installing and enrolling it is in the repository [README](../README.md#developer-install-the-shipper-each-machine).

## Installing

The commands are in the repository [README](../README.md#developer-install-the-shipper-each-machine). What each one does:

**macOS.** The Homebrew cask installs the command on your Homebrew `PATH` and starts a per-user
background service, which waits for enrollment. It supports macOS 13 or newer on Apple Silicon and
Intel, without administrator rights. `brew uninstall --cask quesmaorg/tap/quesma-shipper` removes
it and keeps enrollment and upload history; add `--zap` to delete local state too. The signed
`.pkg` is the same thing without Homebrew: **Install for me only** puts `Quesma Shipper.app` in
`~/Applications` and registers a launchd agent; **Install for all users** needs administrator
authorization and is updated and removed by an administrator. Before switching between the two,
uninstall the previous installation without purging local state. For Jamf, Kandji and other MDM
deployment, use the same package and a `com.quesma.shipper` managed-preferences profile: see the
[macOS MDM guide](packaging/macos/mdm/README.md).
If personal and system installations already coexist, the administrator removal script removes
only the system installation and leaves personal files, services and local state intact; see
[mixed-install recovery](packaging/macos/mdm/README.md#ownership-migration-and-troubleshooting).

**Linux.** The script downloads a hash-pinned bootstrap binary into `~/.local/bin` and installs a
systemd user service. Run it again to upgrade; enrollment is kept. `--no-service` skips the
service; `--from PATH` installs a local build instead of a release. Do not run it as root. The
released binaries are also available directly for
[AMD64](https://updates.quesma.dev/download/quesma-shipper-linux-amd64) and
[ARM64](https://updates.quesma.dev/download/quesma-shipper-linux-arm64).

**Windows.** The setup offers personal and all-users installation. Personal installation uses
`%LOCALAPPDATA%`, updates your user `PATH`, and starts a scheduled task without administrator
rights. All-users installation requires an administrator, uses native `%ProgramFiles%`, and
starts a separate collector as each interactive user. Administrators or MDM own its updates and
removal; enrollment and upload history remain per user. Re-running setup repairs the same scope
without changing enrollment. Uninstall the previous scope without purging state before switching.
For Intune, see the [Intune guide](packaging/windows/intune/README.md), including
[System deployment before first login](packaging/windows/intune/README-System.md).
The raw `quesma-shipper-windows-<arch>.exe` files remain available for portable use and are what
the self-updater installs; a portable copy has no scheduled task or uninstaller.

**Updates.** Personal installations of released builds keep themselves current from Quesma's signed
[TUF](https://theupdateframework.io/) repository; `quesma-shipper update` updates at once. The
public repository and the stable download endpoints are described in
[RELEASE_DOWNLOADS.md](../RELEASE_DOWNLOADS.md). `quesma-shipper uninstall` removes the service
and program for a personal installation and keeps local state; `--purge` deletes enrollment and
state too. An administrator or MDM updates and removes all-users macOS and Windows installations.

## How it works

```
agent session files ──► discover ──► detect change ──► read ──► scrub ──► encrypt ──► upload ──► commit
                        (catalog)    (size, mtime,              (rule     (age, to     (presigned  (local
                                      content hash)              packs)    org keys)    PUT)        record)
```

- **Sources.** A compiled catalog describes where each agent stores sessions and how to read them.
  This includes live SQLite databases. The shipper never writes inside an agent's store.
- **Scrub.** Every file passes through redaction rule packs first. Three provider-key packs
  (`gitleaks-core`, `quesma-extra`, `cloud-keys`), an entropy backstop (`generic-entropy`), and a
  PII pack (`pii-core`) are compiled in. The control plane can add packs. It cannot remove them.
  In the fields that carry encrypted reasoning and inline media, any string of 160 bytes or more
  is replaced whole by the `__REDACTED:dropped__` sentinel before the packs run: the entropy
  backstop almost always shredded them, and a configured exemption still wins.
  A scrub error means the file is not uploaded.
- **Encrypt.** The scrubbed file is sealed with age to the recipients that the control plane
  supplies. The client can be configured to hold no key that decrypts what it ships.
- **Upload.** The control plane authorises each upload with a presigned URL. Ciphertext goes from
  the client directly to the sink. The control plane never receives trajectory bytes. No cloud SDK
  is linked. The upload path is `net/http` only.
- **Commit.** A local record of shipped files is updated after the sink confirms the write. That
  record is the authority for resume.
- **Update.** Personally installed release builds check a [TUF](https://theupdateframework.io/) repository. They replace
  themselves when a newer signed release exists. Development builds do not self-update.

The design rules are in [CONSTITUTION.md](../CONSTITUTION.md). The code layout is in
[ARCHITECTURE.md](../ARCHITECTURE.md). The wire contract is the
[shipper-protocol](../shipper-protocol/) module beside this one. The shipper imports its schemas
and fixtures in its contract tests, and a protocol change lands in the same pull request as the
shipper and control-plane changes that need it.

## What is collected

The shipper collects more than chat transcripts. Per agent, from the agent's own directories:

| Agent | Trajectories | Context artifacts |
|---|---|---|
| Claude Code | Session and subagent transcripts, spilled tool results | Per-project memory files, todos, file-history checkpoints (copies of files a session edited), the user-level `CLAUDE.md`, `settings.json` |
| Codex | Sessions, one object each whether live, archived or zstd-compressed (decompressed and scrubbed like the rest), the session index; includes Together Link's desktop profile | None |
| Cursor | Agent transcripts, enriched with conversation text, tool calls, and model names read from Cursor's database | Spilled tool output, terminal captures, agent scratchpad notes |
| GitHub Copilot | Copilot CLI session event logs; Copilot Chat transcripts and VS Code's chat session store, which holds tool results and token counts, including chats opened with no folder and sessions moved between workspaces | CLI session plans, checkpoints, research reports, session files and rewind snapshots; personal `copilot-instructions.md` and `instructions/*.instructions.md`; VS Code chat editing checkpoints and file baselines |
| Pi (experimental) | Native JSONL session trees, messages, usage, branches and tool results | None |
| OpenCode (experimental) | Per-session JSONL snapshots from `opencode.db` and channel databases such as `opencode-stable.db`: session, message and part records (1.x), or session and `session_message` records (2.x) | None |
| Hermes (experimental) | Per-session JSONL snapshots of messages and model usage from `state.db`, including named profiles | None |
| Antigravity (experimental) | Full session transcripts (`brain/*/.system_generated/logs/transcript_full.jsonl`, falling back to `transcript.jsonl`), enriched with workspace and subagent hierarchy metadata from `conversation_summaries.db` | None |

Codex collects its normal store (`$CODEX_HOME` or `~/.codex`) and, independently,
Together Link's `~/.codex-togetherlink` desktop profile. The latter ships under the
`codex-togetherlink-rollouts` source in the `codex` family and can be disabled separately.

Pi uses `$PI_CODING_AGENT_SESSION_DIR`, `$PI_CODING_AGENT_DIR/sessions`, or
`~/.pi/agent/sessions`. OpenCode uses `$XDG_DATA_HOME/opencode` or
`~/.local/share/opencode`. Hermes uses `$HERMES_HOME` or `~/.hermes`, including
`profiles/*/state.db`. Antigravity uses `$ANTIGRAVITY_DATA_DIR` or `~/.gemini/antigravity`. As with other sources, the first existing root wins; set the corresponding
environment variable in the shipper process or configure `sources[].roots` through
the control plane for nonstandard locations. For example:

```yaml
sources:
  - id: opencode-sessions
    roots: ["/srv/agents/opencode"]
```

A configured `include` replaces the default list, so to also collect a database
named with `OPENCODE_DB`, add its path relative to the root:
`include: ["opencode.db", "opencode-*.db", "work.db"]`. An in-memory database
(`:memory:`) has nothing to collect.

OpenCode and Hermes export selected session records as scrubbed JSONL, including
committed WAL changes. Database files and credentials are not uploaded. Each
snapshot is capped at 64 MiB by default; unchanged snapshots are not uploaded again.

A repository marked as not tracked (a `.notrajectories` file in it) is matched through the folder the session ran in. The file may be empty. You may write a short message in it saying why the folder is not tracked, for example `client NDA, ask legal`: the message is reported to your organisation together with the fact that a folder is marked, so whoever looks at the collected data can tell a deliberate gap from a broken install without asking around. Write nothing there you would not tell them; the folder's path and name are not reported. For Copilot Chat this is the folder VS Code opened; in a multi-root workspace a mark on any of its folders applies. Chats from a remote VS Code window (SSH, WSL, dev container) name a folder on another machine, so they ship without a repository and a mark there does not apply.

For Claude Code the mark also stops the folder's memory, todos and file-history. Memory is matched
through its project directory: a transcript still in it, else a directory name recorded for a
folder a run has seen marked (the marked folder's own name, and the names of the project
directories whose files were attributed to it). Two folders whose paths differ only in punctuation
(`a-b` and `a/b`) share one project directory: their sessions are told apart, but the memory in it
is shared and follows the first transcript by name, or the marked folder's record when no
transcript is left. Todos and file-history are matched through their session's
transcript. Plans (`plans/**`) are no longer collected at all.

A run that sees a marker records the folder in the upload record, `fingerprints.json` in the state
directory, so a marked folder that is later deleted stays not tracked while it is absent. `state reset`
and `state prune` keep the remembered folders. The folder on disk decides: once
it exists again without the file it is tracked, together with whatever its earlier sessions left
behind. The limits:

- Only a marker a run has seen is remembered, and a run sees one through a file it attributes to
  the folder. A folder marked and deleted between two runs, or while collection is paused, is not
  remembered; a marked folder no agent has run in is neither remembered nor reported. A marker
  removed and the folder then deleted between two runs is still remembered as marked.
- A folder marked only after all its transcripts were cleaned up is never seen marked, so its
  memory is sent.
- A linked worktree with no marker of its own (the marker was never committed) is covered by the
  main checkout's marker only while both exist. For a worktree outside the repository folder,
  once it is removed or the repository is deleted, what its sessions left behind is collected. A
  worktree that carries the marker file is remembered as a folder of its own.
- Removing a marker is not reported: the folder's record is dropped locally, and the record last
  uploaded stays in the archive as it was (`marked` or `folder_gone`).
- A tracked repository nested under a marked plain folder is treated as not tracked once the
  parent is deleted.
- `uninstall --purge` and a lost state directory forget the remembered folders. So does a
  `fingerprints.json` that is lost or cannot be loaded: it is discarded with a warning, as it always
  was, the run continues from an empty record, and what the sessions of a folder deleted while
  marked left behind is then collected. A marker still on disk keeps working.
- A rollback forgets them too: once a folder is remembered, an older build fails the checksum of
  `fingerprints.json` and discards it once (a re-hash, uploads re-probed). While it runs it also
  collects plans again and does not apply marks to memory, todos and file-history. The first run
  after an upgrade re-checks every Claude Code context file once.
- What was already uploaded stays in the archive, plans and the context files of marked folders
  included. The shipper has no delete path.
- Memory whose folder was never resolved is sent, as a transcript that names no folder is: its
  transcripts are gone and its directory name is recorded for no marked folder.
- A todos or file-history file whose folder cannot be established (usually its session transcript
  is gone) is held back, not sent. The audit log counts these files; on a first
  install the ones older than their transcripts are never collected.
- A served or local `include` for `claude-code-context` replaces the default list, so it can name
  `plans/**` again.

Each session also records the git repository its folder belongs to, read from disk when the
session is sent: the repository's git directory (shared by its worktrees), its main worktree,
and each remote as host and path (`github.com` and `Acme/api`, the same for https and ssh). Only
`remote.<name>.url` is read from the git config, and the user and any token in a remote are
dropped.

These records are produced by the shipper itself:

- **Folders not tracked.** The `shipper-untracked` source uploads one small record per folder a
  run has seen marked: a random id generated once on this machine, any text written in the
  `.notrajectories` file as the reason, `marked` or `folder_gone`, since when, and when the mark
  was first seen. Not the folder's path or name, not its git remotes, nothing else from inside it;
  the object is named by the id. The reason is at most the file's first 1024 bytes, trimmed; a
  longer file is cut at white space and the record says `reason_truncated`. It is scrubbed like
  everything sent (secrets, the username placeholder). The text is read from the file on each run
  and never stored in the local state: `fingerprints.json` keeps only a digest of it, to tell that
  it changed, so a `folder_gone` record carries no reason. A marker that is a link, not a regular
  file or unreadable gives no reason. A record is sent again when its status or its reason changes. It
  counts against `max_files_per_run` like any file and ships encrypted. This reverses earlier
  builds, which reported nothing about a marked folder: the first run of this build that sees an
  existing marker uploads that one folder is marked, and whatever text that file already holds,
  with no action by the developer. Without a key, the number of records of an install is visible,
  their content is not. With it, a reader learns how many folders an install marked, when, and
  the reasons given; which folder an id stands for is known only on the machine. `enabled: false`
  for the source stops the records, not the marks.
- **Account and usage history.** Independent Claude Code, Codex, and Cursor collectors upload
  account metadata and provider usage JSON in UTC buckets matching the collection interval (default
  15 minutes), only when it changed since the last upload, and at least once per UTC day. Unknown
  fields are preserved; these records skip scrubbing and ship encrypted.
- **Cursor usage.** A separate `cursor-usage` source uploads the signed-in user's own requests
  (model, token counts, cost, conversation id) as one object per account and UTC day,
  `cursor.usage.<account>.YYYYMMDD.jsonl`, for the past 90 days and as they happen. `<account>` is
  a short hash of the account id, never the email. It skips scrubbing too.

Large file-backed JSONL transcripts (including compressed Codex rollouts) use record batches
and private temporary files for scrubbing and encryption once they exceed 8 MiB. Smaller files
keep the in-memory path. This applies to scrubbed sources without enrichers; other formats keep
their existing collection path. The object format and full-snapshot upload behavior are unchanged.
These temporary files live in `spool/` under the state directory, not the system temp directory,
so they stay on disk where `/tmp` is a tmpfs. That volume must hold the scrubbed payload plus its
encrypted object; plaintext spools contain only scrubbed data and are removed on close or process
exit, and each run removes any a crashed run left behind.

Session and transcript sources for Claude Code, Codex (including Together Link), Cursor and
GitHub Copilot default to 512 MiB (536,870,912 bytes). Experimental Pi, OpenCode and Hermes
session sources retain their 64 MiB defaults. Account, context, settings and separately collected
tool-output sources retain their smaller limits. Explicit control-plane `max_file_bytes` overrides
continue to take precedence over these defaults.
The cap bounds the entire decoded snapshot, including every record and line ending. Streaming
does not remove the existing 1 GiB encrypted-object limit or the container's 8 GiB payload boundary.
Scrub, read, disk-space, and upload failures commit no successful fingerprint.

Each run's encrypted archive heartbeat (`state/heartbeat.json.age`) reports discovery-level
oversize files per source in `oversize_files`: relative path with username masking, observed
size, and effective limit. The list is sent even when nothing ships; an empty list clears a
previous oversize report. Older heartbeats omit it, and a source not scanned has `null`.
Unreadable paths remain an aggregate count; this is not a full inventory of read or upload
failures. Heartbeats are best effort and replaced in place, so consumers must check their `at`
timestamp and failure/stall state before treating the report as current (a stall can repeat the
last completed scan). See the
[wire contract](../shipper-protocol/PROTOCOL.md#archive-heartbeat-files-excluded-by-the-size-cap).

Records up to 64 MiB stream in batches. A larger record is processed separately: completed records
are flushed, then a process-wide slot admits only one reader to grow its exceptional record buffer,
scrub it, and write it to the scrubbed spool. Waiting readers honor cancellation; ordinary records
can continue on other workers. Processing resumes in normal batches after each exceptional record,
without falling back to loading the whole file. Both exceptional records and compressed streaming
require a positive `max_file_bytes` cap.

This is a memory tradeoff, not a fixed memory ceiling. Each waiting worker can retain roughly
64 MiB of record data plus buffer capacity, and the active exceptional record can approach the
whole-file cap. Buffer growth, decoded values and scrubbed copies can require several times that
record's size; garbage collection need not return memory immediately after the slot is released.
Increasing `max_file_bytes` therefore increases possible peak memory even with serialized
exceptional processing. Spools also consume memory if the state directory's volume is memory-backed.

All other files above pass through the scrub stage before encryption. The control plane receives no
file content. It receives the install id, hostname, platform, and agent version in each heartbeat.

Never uploaded as files: credential stores such as Claude Code's `.credentials.json` and
`~/.claude.json`, Codex's `auth.json`, Cursor's `state.vscdb`, the Copilot CLI's `config.json` (which also holds its
settings), MCP configuration and secrets, and IDE lock files, and VS Code's global `state.vscdb`. A compiled deny list blocks
these paths even when a configured glob would match them. Collectors and enrichers read only
the data they need from these stores:

- Account collectors read account metadata and use credentials only to authenticate provider requests.
- The Cursor enricher reads conversation records from `state.vscdb` and writes the conversation
  text, tool calls, and model names it finds into the transcript record, because Cursor's own
  transcript files lack them. The `cursorAuth/*` keys and the encryption-key fields are stripped
  by a compiled rule that no configuration layer can disable.

Everything derived this way passes through the scrub stage like any other file.

`quesma-shipper tracking` shows what is collected on this machine, per agent and repository.
`quesma-shipper tracking <folder>` says whether sessions run in that folder are collected, and if not, which `.notrajectories` file stops them, what is reported about the folder, or that it was marked when last seen and is gone.
`quesma-shipper preview` shows what the next run would send, after scrubbing, without sending it.

## Usage

```
quesma-shipper                Status: is it on, what is collected, what is waiting to be sent
quesma-shipper login <token>  Join your organisation with the token from your admin
quesma-shipper tracking       What is collected, per agent and repository
quesma-shipper tracking <dir> Is this folder collected, and if not, why
quesma-shipper pause [dur]    Stop collecting for 15m, 1h, 6h, 12h, 24h, or until tomorrow 9:00
quesma-shipper resume         Start collecting again
quesma-shipper doctor         Check collecting and sending, explain anything wrong
quesma-shipper update         Install the newest release
quesma-shipper uninstall      Remove the service and program, keep local state
quesma-shipper licenses       Print the license and the third-party notices
```

Debug commands. These are not shown in `--help`:

```
quesma-shipper run [--once|--drain] [-q]   Run the scheduler loop in the foreground, log to stderr
quesma-shipper preview                      Show what would be sent, without sending or recording anything
quesma-shipper config [--with-provenance]   The effective configuration and where each value came from
quesma-shipper log                          Recent audit entries: what was decided about each file
quesma-shipper state reset|prune            Inspect and repair the local record of what was sent
quesma-shipper service uninstall|restart    Manage the background service entry
quesma-shipper local-dev                    Set up without a control plane
```

To look at the pipeline without any control plane, run `quesma-shipper local-dev`, then
`quesma-shipper preview`: collection and scrubbing work, and upload is disabled.

To re-encrypt from available source files without a custodian decryption identity, run
`quesma-shipper run --once --force-resend`. Upgrade Fleet Manager to support v3 uploads first.
The command requires freshly fetched, unexpired settings and prints the recipient count and age
public keys. It drains beyond the normal file-count limit, up to `drain_deadline`, while
honoring pause and collection restrictions. A failed or interrupted pass returns an error;
rerunning the flag resumes the same seal policy and skips unchanged files already resent, including
derived outputs. Keep local state to preserve that progress. If the background service holds the
state lock, retry later or stop the service for the one-shot run and start it afterward.

Only the current bucket version is replaced: removing a reader leaves old versions readable until
the bucket's lifecycle rule expires them (seven days under the Fleet Manager templates), and
re-scrubbing removes nothing already collected in old versions or downstream ingest history. Missing,
excluded and oversize source files are not re-sealed; the command warns about outstanding objects
still remembered in local state. Ordinary runs still skip unchanged files, and the fleet-wide trigger
remains separate work in [#77](https://github.com/QuesmaOrg/quesma-shipper/issues/77).
See [operations](../fleet-manager/OPERATIONS.md) for retries, archive resealing and downgrade behavior.

If an operator revokes this install, collection and server retries stop. `status` and `doctor`
show the organization and when this machine detected the revocation. macOS and Windows attempt
a desktop notification when an interactive session allows it. A failed notification command or
an SSH session leaves it pending for a later local check. A successful command records it as
notified; the OS may still suppress the banner through notification settings.
Windows setup registers the notification's `com.quesma.shipper` AppUserModelID on its Start menu
shortcut. Notification delivery starts the absolute System32 `WindowsPowerShell/v1.0/powershell.exe`
with `-NoProfile -NonInteractive`, runs a WinRT toast script, and has a 15-second deadline.
No token or private key is passed to this process. Portable Windows binaries need the setup-created
shortcut for desktop notifications; `status` and `doctor` work without it.

To return, run `quesma-shipper login <new-token>` (the previous server URL is reused unless you
pass `--server`). This creates a fresh install identity and keeps the previous keys and local
progress under `revoked-installs/<old-install-id>` in the state directory. Existing source files
are eligible to ship again under the new identity, including history from before revocation.
Returning to the same organization can duplicate that history in its bucket; joining another
organization makes those source files eligible to upload to that organization's bucket.
The records of folders not tracked are sent again as well. A folder that exists again without
its marker has no record left: the first run drops it before any record is sent.
Failed enrollment keeps collection stopped; the same command retries the saved request exactly.
A corrected `--server` starts a new attempt at that server. A definitive enrollment conflict
starts a fresh pending identity; other errors name the pending attempt file and retain it for retry.
After enrollment succeeds, the pending directory and its extra copy of the new keys are removed.
This includes temporary key files left by an interrupted atomic write.
An invalid or incomplete `revocation.json` also stops collection. `doctor` names its path, and
`quesma-shipper login <new-token>` archives the damaged record and recovers with a fresh identity.
Read errors or unsafe file permissions must first be repaired at the path reported by `doctor`;
login does not bypass those checks. Never delete a revocation record to resume collection.
Local archived state is kept until `uninstall --purge` removes it.

For an administrator-managed installation, ask the administrator to supply a new invite or grant
and run `quesma-shipper login <new-token>` in the affected user's session. Rotating the managed
Server/Grant policy alone does not replace a revoked enrollment. Administrators or MDM must
remove a managed installation; the user's `uninstall` command cannot do that.

## Configuration

Configuration is resolved from four layers, in this order: compiled defaults, the source catalog,
the user file, the document served by the control plane. `quesma-shipper config --with-provenance`
prints each effective value and the layer that set it.

The served document has limited authority. A rulebook in the
[shipper-protocol](../shipper-protocol/) module states, field by field,
what the control plane can change. For example, it can add scrub rule packs. It cannot remove them.
It cannot turn off scrub or encryption. Contract tests here and in the control plane enforce the
rulebook.

Each config fetch reports this build's compiled catalog: every source with its root templates,
globs and size cap, the rule packs the build has, and the served-document features it reads (none
yet). Root templates are sent as compiled, such as `~/.claude`, never expanded. The report is the
same on every machine running the build and says nothing about the machine, its files or its local
configuration. The control plane uses it to offer sources by name, to catch a source or rule pack
no install has, and to leave out of a served document the sources this build does not have.

File locations. `XDG_CONFIG_HOME` and `XDG_STATE_HOME` are honoured.

| Path | Contents |
|---|---|
| `~/.config/trajectory-shipper/config.yaml` | Optional user layer |
| `~/.local/state/trajectory-shipper/` | Identity, upload record (`fingerprints.json`, which also holds the folders remembered as not tracked), audit log, run logs |

`trajectory-shipper` remains the wire identifier and the on-disk configuration and state namespace,
separate from the user-facing Quesma Shipper package and command.

**Upload targets.** The shipper refuses an upload ticket that is not HTTPS, so a store such as a
local MinIO needs an `upload_targets` entry in the user file, as in
[On one machine](../fleet-manager/README.md#on-one-machine). The pin lives there and only there: a presigned
ticket authorises itself, so a served document that could write the pin could also loosen it.

Defaults: a 15-minute schedule, a maximum of 512 files per run, a 5-minute drain deadline.

Environment variables:

| Variable | Effect |
|---|---|
| `SHIPPER_AUTH_KEY` | Supplies the login token without a prompt |
| `SHIPPER_NO_SELFUPDATE` | Any value disables the self-update check |

## Security model

- Trajectory files contain prompts, source code, shell output, and often credentials. Treat local
  state, logs, and encrypted bundles as confidential.
- Scrub and encrypt are mandatory pipeline stages in every build. No configuration layer can
  remove them.
- The control plane distributes configuration and authorises uploads. It does not proxy, receive,
  or store trajectory content.
- Uploads use per-object presigned URLs. The client holds no long-lived storage credential.
- One install cannot overwrite another install's objects. The object-key grammar and the per-upload
  authorisation enforce this.
- Updates are verified against an offline-signed TUF root that is embedded in the binary.

Report vulnerabilities as described in [SECURITY.md](../SECURITY.md).

## Building it

You need Go 1.27 or newer. `make build` at the repository root puts the binary in
`bin/quesma-shipper`; `make install` puts it in GOBIN. Development builds report their commit and
never self-update. Installers, cross-compiling and releases are in
[CONTRIBUTING.md](../CONTRIBUTING.md#build-installers-and-releases).
