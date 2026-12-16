# pmq

[![ci](https://github.com/prerit714/pmq/actions/workflows/ci.yml/badge.svg)](https://github.com/prerit714/pmq/actions/workflows/ci.yml)

Run commands on your host machine from a sandbox that can only touch files.

AI desktop apps (Claude, ChatGPT, …) work on your repository inside a Linux sandbox. The
sandbox can read and write the repo's files, but it cannot reach your real toolchain, your
Docker daemon, your devices or your network. `pmq` ("prerit's message queue") bridges that
gap with files in the shared folder:

```
        sandbox                    shared repo folder                    host
  ┌────────────────┐   append   ┌────────────────────┐    poll    ┌──────────────┐
  │  AI assistant  │ ─────────▶ │ .pmq/inbox.jsonl   │ ─────────▶ │              │
  │                │            │                    │            │     pmq      │
  │                │ ◀───────── │ .pmq/outbox.jsonl  │ ◀───────── │   (shell)    │
  └────────────────┘    read    │ .pmq/jobs/…        │   write    └──────────────┘
                                └────────────────────┘
```

Every request gets exactly one result, matched by `id`. One binary, no database, no
network, no background service.

> **Security.** pmq executes whatever is written to the inbox, with your user's
> permissions. It is a deliberate hole in the sandbox. Only run it against a folder shared
> with a sandbox you would trust with your shell, stop it when you are done, and consider
> `-approve`, which makes every command wait for your yes.

## Install

With Go 1.26 or later:

```sh
go install github.com/prerit714/pmq@latest
```

That puts `pmq` in `$(go env GOPATH)/bin` (usually `~/go/bin`), which has to be on your
PATH.

Or use an install script. It clones this repository, builds the binary and adds it to
your user PATH. It needs `git` and Go 1.26+.

Linux / macOS:

```sh
curl -fsSL https://raw.githubusercontent.com/prerit714/pmq/master/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://raw.githubusercontent.com/prerit714/pmq/master/install.ps1 | iex
```

Or, from a checkout: `sh install.sh` / `powershell -ExecutionPolicy Bypass -File install.ps1`.

|               | source                    | binary                    | PATH is added to                                      |
|---------------|---------------------------|---------------------------|-------------------------------------------------------|
| `install.sh`  | `~/.local/share/pmq`      | `~/.local/bin/pmq`        | `~/.bashrc`, `~/.zshrc`, fish config or `~/.profile`  |
| `install.ps1` | `%LOCALAPPDATA%\pmq\src`  | `%LOCALAPPDATA%\pmq\bin`  | the user `Path` environment variable                  |

Override with `PMQ_REPO`, `PMQ_SRC` and `PMQ_BIN`. Running a script again updates the clone
and rebuilds. To build by hand: `go build -o pmq .`

## Quick start

On the host, in the repository:

```sh
cd /path/to/your/repo
pmq                           # opens the TUI; q quits
```

From anywhere that can see the folder (the sandbox, or a second terminal):

```sh
sh .pmq/pmq.sh run 'uname -a; exit 3'    # needs only sh
pmq run "uname -a; exit 3"               # needs the pmq binary
```

Both print the command's output and exit with its exit code, here 3. Add `.pmq/` to the
repo's `.gitignore`.

## The TUI

In a terminal, `pmq` shows what it is doing instead of a log. It is laid out like
lazygit and its keys follow vim.

```
╭─[1] Status────────────────────╮╭─build-1 · failed · exit 2 · 1.2s────────────────╮
│● serving  epoch 0  up 4m      ││$ go build ./...                                 │
│1 running 1 pending 2 done     ││compiling                                        │
╰───────────────────────────────╯│linking                                          │
╭─[2] Queue─────────────────────╮│error: undefined foo                             │
│▶ dev        npm run dev    12s││                                                 │
│? deploy     kubectl apply …   ││                                                 │
╰────────────────────────1 of 2─╯│                                                 │
╭─[3] History───────────────────╮│                                                 │
│✗ build-1    go build ./…  1.2s││                                                 │
│✓ lint-1     golangci-li…  3.4s││                                                 │
╰────────────────────────1 of 2─╯│                                                 │
╭─[4] Events────────────────────╮│                                                 │
│12:00:00 INFO  command_done   …││                                                 │
╰────────────────────────1 of 1─╯╰─────────────────────────────────────────────────╯
 r run again  y yank  enter view  1-4 panel  / filter  : command      ? keys  q quit
```

Four panels on the left, a main view on the right for whatever is selected:

- **Status**: the daemon. The main view shows its folder, shell, limits and modes.
- **Queue**: requests that are running, queued or waiting for approval, oldest first.
- **History**: finished requests, the latest first. The main view shows the output.
- **Events**: the daemon's log. The main view shows the selected line in full.

The bottom line lists the keys that apply to what is selected; `?` lists all of them,
and in that list `/` filters and `enter` runs the selected one.

| key | does |
|-----|------|
| `1` `2` `3` `4` | jump to a panel |
| `h` `l` `←` `→` `tab` `shift+tab` | previous and next panel |
| `enter` | focus the main view; `esc` goes back |
| `j` `k` `↓` `↑` | move the selection, or scroll when the main view is focused |
| `gg` `G` `<` `>` | first and last |
| `ctrl+f` `ctrl+b` `pgdn` `pgup` | a page down and up |
| `ctrl+d` `ctrl+u` | scroll the main view half a page, from any panel |
| `H` `M` `L` | top, middle and bottom of the rows shown |
| `/` | in a panel: filter by id, command or status. In the main view: search the text |
| `n` `N` | next and previous match of the search |
| `esc` | clear the filter, then the search, then the zoom |
| `space` | run the request that is waiting for approval |
| `d` | reject a request that is waiting for approval; cancel one that is queued or running |
| `r` | run the command again, under a new id |
| `yy` `yi` `yo` | copy the command, the id, the output |
| `f` | follow the end of the output, or stop following |
| `a` | switch approval mode on or off |
| `p` | pause: nothing new starts until pressed again |
| `C` | clean: archive everything and start fresh |
| `+` `_` | zoom the focused view: normal, half the window, all of it |
| `:` | command line |
| `?` | keys |
| `q` `ctrl+c` | quit; commands still running are interrupted |

Rejecting, cancelling, cleaning, and quitting while commands run ask first: `enter`
confirms, `esc` does not.

A number before a motion repeats it or names a row: `5j`, `8k`, `50G`. Because `1` to `4`
are the panels, such a number has to start with `5` to `9`; `:12` goes to row 12.

The command line takes:

```
:run COMMAND     queue COMMAND (also :!COMMAND)
:bg COMMAND      start COMMAND in the background
:cancel ID       cancel a request by id
:clean           archive everything and start fresh; :clean! cancels what is unfinished first
:pause  :resume
:approve on|off
:N               go to row N
:q               quit; :q! does not ask
```

The mouse works too: a click selects a row or focuses a view, the wheel scrolls what is
under it. While pmq has the mouse, most terminals select text only with `shift` held.

Copying goes through the terminal (an escape sequence called OSC 52). Windows Terminal,
WezTerm and kitty support it; some terminals need a setting, and tmux needs
`set -g set-clipboard on`. In a terminal without it nothing is copied, and pmq cannot tell.

In a window narrower than 80 columns the main view moves below the panels, and in a very
small one only the focused view is shown.

Without a terminal, or with `-no-tui`, pmq prints its log instead: readable and coloured
on a terminal, JSON when piped (`-log-format auto|pretty|json`).

## Commands

```
pmq [flags]                  serve the folder: a TUI in a terminal, plain logs otherwise
pmq run [flags] COMMAND      queue COMMAND, wait, print its output, exit with its code
pmq start [flags] COMMAND    start COMMAND in the background and print its id
pmq wait ID                  wait for ID, print its output, exit with its code
pmq logs [-f] ID             print the output of ID so far
pmq cancel ID                stop ID, running or queued
pmq ps [-a]                  list requests and their state
pmq status [-json]           show whether the daemon is alive and what it is doing
pmq clean [-force] [-purge]  archive the queue and start fresh
pmq mcp                      serve these as tools to an AI assistant (MCP over stdio)
pmq docs                     print this document
pmq version
```

Every command takes `-dir` (default `.pmq`); `pmq COMMAND -h` lists its flags. `run` and
`start` take `-id`, `-timeout`, `-cwd`, `-shell`, `-stdin` and `-max-output`; `run` also
takes `-f` (print output while it runs) and `-full` (print all of it).

Exit codes of `run` and `wait`: the command's own; 124 if it hit its time limit; 125 if it
was cancelled, rejected or interrupted; 126 if pmq itself failed (no daemon, bad options).

### Flags for serving

| flag           | default    | meaning                                                         |
|----------------|------------|-----------------------------------------------------------------|
| `-dir`         | `.pmq`     | folder holding the inbox, the outbox and everything else        |
| `-timeout`     | `5m`       | time limit per command                                          |
| `-max-timeout` | none       | most a request may ask for with `timeout`                       |
| `-shell`       | `sh`; on Windows `powershell` | `sh`, `bash`, `powershell`, `pwsh` or `cmd`  |
| `-jobs`        | `4`        | background commands that may run at once                        |
| `-approve`     | off        | ask before running each command                                 |
| `-allow`       | none       | comma-separated command prefixes that need no approval          |
| `-max-output`  | `65536`    | bytes of output kept in a result line                           |
| `-max-log`     | `268435456`| bytes of output kept in a command's output file                 |
| `-poll`        | `250ms`    | how often to look at the inbox                                  |
| `-no-tui`      | off        | print logs instead of showing the TUI                           |
| `-log-format`  | `auto`     | terminal log format without the TUI: `auto`, `pretty`, `json`   |

Commands run in the directory pmq was started from. The folder and its files are created
on start. Only one pmq can serve a folder; a second one refuses to start.

### Approval

With `-approve` (or `a` in the TUI) a command does not run until you approve it. In the
TUI the request waits in the Queue panel with a `?`: `space` runs it, `d` rejects it.
With `-no-tui` there is a `[y/N]` prompt on the terminal instead. A refused request ends
with status `rejected` and never starts a process. `-allow "go test,git status"` lets
commands that begin with one of those prefixes through without asking, unless they
contain a character that could chain another command (`;`, `&`, `|`, `<`, `>`, `$`, a
backtick, brackets or a newline).

### Starting fresh

`pmq clean` (or `C` or `:clean` in the TUI, or a `clean` request) moves the inbox, the
outbox and the job files into `.pmq/archive/<time>-epoch<n>/` and leaves an empty queue.
`-purge` deletes them instead. It refuses while requests are running or waiting unless given `-force`,
which cancels them first. It also works when no daemon is running.

Each clean starts a new *epoch*: ids used before may be used again. A caller that appends
to the inbox at the very moment of a clean can lose that line, so do not clean while
another caller is active. In the TUI, `C` cancels unfinished requests after asking;
`:clean` refuses while there are any and `:clean!` does not.

## Giving it to an AI assistant

Three ways, from least to most setup:

1. **`pmq.sh`.** The daemon writes this script into its folder. An assistant whose sandbox
   has `sh` runs `sh .pmq/pmq.sh run 'go test ./...'` and gets the output and the exit
   code. It never writes JSON, never polls, and never reads the outbox. Tell the assistant
   to run `sh .pmq/pmq.sh help`, or paste the Protocol section below.
2. **MCP.** `pmq mcp -dir /path/to/repo/.pmq` is an MCP server on stdio with the tools
   `run`, `start`, `wait`, `output`, `cancel`, `status` and `clean`. It needs the pmq
   binary where the assistant's MCP servers run, and that place must see the folder.
3. **The files.** Anything that can append a line to a file and read another can use the
   protocol directly.

To put this document where the assistant can read it:

```sh
pmq docs > PMQ.md
```

## Protocol

*This section is self-contained. Paste it into the AI's instructions.*

pmq runs shell commands on the user's host machine, outside your sandbox. Its folder,
`.pmq/` in the repository, is how you talk to it.

**If you have `sh`, use the helper** and skip the rest of this section:

```sh
sh .pmq/pmq.sh run 'go test ./...'           # prints the output, exits with the exit code
sh .pmq/pmq.sh run -t 10m -d api 'make'      # time limit, working directory
sh .pmq/pmq.sh start 'npm run dev'           # background; prints an id
sh .pmq/pmq.sh output ID                     # what ID has written so far
sh .pmq/pmq.sh cancel ID
sh .pmq/pmq.sh status                        # host OS, shell, limits, what is running
```

Exit codes: the command's own; 124 time limit; 125 cancelled, rejected or interrupted;
126 pmq failed (for example, the daemon is not running: ask the user to start `pmq`).

**Without the helper,** read `.pmq/status.json` first. It names the host's `os`, the
`shell` your commands run in, the working directory and the limits. If `state` is not
`running`, or `heartbeat` is more than 10 seconds old, the daemon is not running: ask the
user to start `pmq` on the host.

To run a command, append **one line** to `.pmq/inbox.jsonl`:

```json
{"id":"build-1","cmd":"go test ./..."}
```

- `id`: any string you have not used before; a reused id is ignored. Prefer lower-case
  letters, digits, `.`, `_` and `-`, starting with a letter or digit: then the files below
  are named after it.
- `cmd`: a command for the host's shell, run from the directory pmq was started in,
  normally the repository root.
- The line must be valid JSON and end with a newline. Never write to `outbox.jsonl`.

Optional fields:

| field        | meaning                                                                   |
|--------------|---------------------------------------------------------------------------|
| `bg`         | `true`: start now and run beside the queue (servers, watchers)            |
| `timeout`    | time limit such as `"90s"` or `"10m"`; the default is in `status.json`    |
| `cwd`        | working directory, absolute or relative to the daemon's                   |
| `env`        | object of extra environment variables                                     |
| `shell`      | `sh`, `bash`, `powershell`, `pwsh` or `cmd`                               |
| `max_output` | bytes of output to return in the result                                   |
| `stdin`      | text for the command's standard input                                     |

A bad value (unknown shell, missing directory, malformed duration) gives a `failed`
result that says what was wrong; the command is not run.

Then wait for the file `.pmq/jobs/<id>.json`. It appears, complete, when the command has
ended, and holds the result:

```json
{"id":"build-1","status":"done","exit":0,"duration_ms":1240,"output":"ok\n","truncated":false,"output_bytes":3,"output_file":"jobs/build-1.log","time":"2026-12-16T15:30:13Z"}
```

| status        | meaning                                                              |
|---------------|----------------------------------------------------------------------|
| `done`        | exit code 0                                                          |
| `failed`      | non-zero exit code, in `exit`; or the request could not be run (`exit` is -1) |
| `timeout`     | killed at its time limit; `exit` is -1                               |
| `cancelled`   | stopped by a cancel request or by the user; `exit` is -1             |
| `rejected`    | the user refused it; it never ran; `exit` is -1                      |
| `interrupted` | the daemon stopped while it ran; it will not be re-run; `exit` is -1 |

- `output` is stdout and stderr combined. If it was longer than the limit, `truncated` is
  `true` and `output` holds the start and the end around a line that says how many bytes
  were dropped. All of it is in `.pmq/jobs/<id>.log`, which is written while the command
  runs: read that file to follow a long build or a background command.
- Commands without `bg` run one at a time, in the order they appear in the inbox.
- To retry a command, send it again under a new `id`.
- In PowerShell, an error that does not stop the script does not fail the command: the
  result is `done` unless the last statement failed or the script called `exit N`. Check
  the output, or add `-ErrorAction Stop`.

To stop a command, running or waiting, or to empty the queue:

```json
{"id":"c1","cancel":"build-1"}
{"id":"z1","clean":true}
```

Each gets its own result. A cancelled command ends with status `cancelled`. `clean`
archives all requests and results; afterwards old ids may be used again. It refuses while
requests are unfinished unless you add `"force":true`.

The same results are also appended to `.pmq/outbox.jsonl`, one line each, after a
`{"id":…,"status":"started"}` line when the command begins (and a `"pending"` line if the
user must approve it first). Reading the per-request file is cheaper than re-reading the
outbox.

## Guarantees

- **One-to-one.** Every valid inbox line gets exactly one final outbox line.
- **At most once.** `started` is recorded before a command runs, and an id that has a
  `started` or a final line is never run again: across restarts, crashes, Ctrl-C,
  duplicate ids, and the inbox being rewritten, reordered or deleted. A command that was
  cut off is reported as `interrupted`, never silently repeated. The one exception is
  deliberate: after a clean, ids start over.
- **The outbox is the only state.** On start the daemon rebuilds everything from the inbox
  and the outbox. The status file, the job files and the log are conveniences; losing them
  loses no request.
- **No locks between sandbox and host.** Each outbox line is one complete line written
  with a single `write` from a single goroutine. Callers only append whole lines to the
  inbox. The one lock, `daemon.lock`, is local to the host and keeps a second daemon out.
- **Tolerant reader.** A line without a trailing newline is treated as still being written
  and left alone. An invalid line is logged once and skipped; later lines still run.
- **Whole files or nothing.** `status.json` and `jobs/<id>.json` are written to a temporary
  file and renamed into place, so a reader never sees half of one.
- **Clean kills.** Timeout, cancel and Ctrl-C kill the command's whole process group (on
  Windows, its Job Object, which also catches detached children). If the daemon itself is
  killed, Windows takes the commands with it.
- **Paths stay inside.** An id is used as a file name only if it is a plain lower-case
  name; any other id is hashed, so no id can write outside `.pmq/jobs/`.

## Why these choices

- **JSONL, not Markdown or one JSON document.** A JSON-lines file can be appended to, each
  line is either complete or not, and `encoding/json` does all parsing and escaping.
- **Polling, not inotify.** File events generally do not cross sandbox mounts (virtiofs,
  9p, bind mounts). The inbox is small; it is checked every 250 ms and re-read only when
  its size or time stamp changed.
- **Whole-file re-read, not tailing.** AI edit tools often rewrite a file instead of
  appending, which makes byte offsets meaningless. Ids make re-reading safe.
- **A file per result.** A caller that re-reads the whole outbox on every poll pays for
  every earlier result again; an AI caller pays in context. `jobs/<id>.json` costs one
  read, and the helper needs no JSON parser to wait for it.
- **Head and tail.** Compiler and test failures are at the end of the output, so a cap
  that keeps only the start throws away what matters.
- **PowerShell through a wrapper.** Windows PowerShell 5.1 writes errors as CLIXML,
  encodes output in the console code page and reports a failed native program as exit
  code 1. pmq runs commands so that errors are plain text, output is UTF-8 and the native
  exit code comes through.

## Files

Everything is in the pmq folder.

| file                     | written by | contents                                              |
|--------------------------|------------|-------------------------------------------------------|
| `inbox.jsonl`            | callers    | requests, one per line                                |
| `outbox.jsonl`           | daemon     | progress and result lines                             |
| `jobs/<name>.log`        | daemon     | a command's full output, written while it runs        |
| `jobs/<name>.json`       | daemon     | a request's result, the same as its final outbox line |
| `status.json`            | daemon     | host, limits, heartbeat, what is running              |
| `pmq.sh`                 | daemon     | the helper script for callers                         |
| `pmq.log`, `pmq.log.1`   | daemon     | the event log; rolls over at 10 MiB                   |
| `daemon.lock`            | daemon     | held while a daemon serves the folder                 |
| `archive/<time>-epoch<n>/` | daemon   | what each clean moved away                            |

`<name>` is the id itself if it is up to 64 of `a-z 0-9 . _ -` and starts with a letter or
digit; otherwise `_h_` followed by a hash of the id. `output_file` in the outbox always
names the right file.

`status.json`:

```json
{
  "state": "running",
  "heartbeat": "2026-12-16T18:51:37Z",
  "pid": 20056,
  "version": "0.2.0",
  "started": "2026-12-16T18:51:33Z",
  "os": "windows",
  "arch": "amd64",
  "shell": "powershell",
  "shell_version": "5.1.26100.10068",
  "cwd": "C:\\src\\repo",
  "default_timeout": "5m0s",
  "max_output": 65536,
  "max_output_limit": 1048576,
  "bg_jobs": 4,
  "epoch": 0,
  "approve": false,
  "paused": false,
  "running": ["dev"],
  "pending": [],
  "queued": 0
}
```

The heartbeat is refreshed every 2 seconds, also while commands run. After a clean stop
`state` is `stopped`.

## Logs

Structured JSON, one event per line, appended to `<dir>/pmq.log`. The TUI shows the same
events in its Events panel; without the TUI they are also printed to stderr.

```sh
tail -f .pmq/pmq.log | jq
```

| `msg`                   | fields                                                             |
|-------------------------|--------------------------------------------------------------------|
| `daemon_start`          | `dir`, `cwd`, `shell`, `timeout`, `pid`, `version`                 |
| `command_start`         | `id`, `cmd`, `bg`, `shell`, `timeout`                              |
| `command_done`          | `id`, `status`, `exit`, `duration_ms`, `output_bytes`, `truncated` |
| `bad_request`           | `id`, `reason`: a request with a bad option; it got a `failed` line |
| `cancel`                | `id` (of the cancel request; empty if from the TUI), `target`, `result` |
| `approval_pending`      | `id`, `cmd`                                                        |
| `approved`, `rejected`  | `id`                                                               |
| `approve_mode`, `pause` | `on`                                                               |
| `clean`                 | `id`, `epoch`, `archive`                                           |
| `clean_refused`         | `id`, `running`, `waiting`                                         |
| `recovered_interrupted` | `id`: a command the previous daemon never finished                 |
| `inbox_bad_line`        | `line`, `reason`                                                   |
| `error`                 | `op`, `err`                                                        |
| `daemon_stop`           | `reason`                                                           |

## Limits

- Commands get no TTY; interactive programs will not work. `stdin` is a fixed text, not a
  conversation.
- Commands in the queue run one at a time. A long one blocks those behind it until it
  ends, is cancelled or hits its time limit; use `bg` for anything that keeps running.
- The inbox and the outbox grow until you clean.
- A process a command leaves in the background keeps running after the command ends
  normally, as with any shell. It is killed only if the command itself is killed. On Unix
  a process that moved itself to another process group or session escapes even then.
- On Unix a command that leaves a background process holding its stdout is given 2 s after
  the shell exits, then reported with the output collected so far.
- A command line for PowerShell or `cmd` is limited by Windows to about 32,000
  characters, which is roughly 12,000 characters of PowerShell after encoding.
- With `-approve` and neither a TUI nor a terminal on stdin, nothing can be approved, so
  every command stays `pending`.
- On Solaris and AIX two daemons on one folder are not detected.

## Development

```sh
go vet ./... && go test -race ./...
```

The tests start a real daemon against a temp directory and run real commands. The
protocol tests use `sh` on every platform (on Windows, the one that comes with Git);
`shell_unix_test.go` and `shell_windows_test.go` cover what is specific to each. They
cover every guarantee above, the client commands, the helper script, the MCP server and
the TUI, including one run of the whole program with pipes for a terminal. Run them after
every change; all of them must pass.

To add a key to the TUI, add one entry to `bindings` in `tui_keys.go`. Key handling, the
bottom line and the `?` menu all read that table, so nothing else needs to change except
the table in this document. This document is also what `pmq docs` prints; a test fails if
the two differ.

| file                         | contents                                              |
|------------------------------|-------------------------------------------------------|
| `main.go`                    | subcommands and flags                                 |
| `protocol.go`                | request and result shapes, statuses, file names       |
| `daemon.go`                  | the event loop: inbox, queue, cancel, approval, clean |
| `job.go`                     | running one command, head-and-tail output             |
| `shell.go`                   | how each shell is invoked; the PowerShell wrapper     |
| `proc_unix.go`, `proc_windows.go`, `lock_*.go` | process groups, Job Objects, the lock |
| `status.go`, `logfmt.go`     | status file, log file, readable log lines             |
| `client.go`, `pmq.sh`, `mcp.go` | the three ways to call the daemon                  |
| `tui.go`, `tui_view.go`      | the terminal UI: its state, and how it is drawn       |
| `tui_keys.go`, `tui_cmd.go`  | every key of the TUI in one table; its `:` commands   |

## Licence

MIT; see [LICENSE](LICENSE).
