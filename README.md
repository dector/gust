# Gust

Gust is a Linux-first local development runner inspired by Air.

It runs one command, watches the current directory, restarts the command on file changes, and exposes a local Unix socket for agent control. It can also run an HTTP proxy that injects a small browser reload script.

The [Hub dashboard](hub/README.md) lives in `hub/` as a separate Go module. The root `go.work` links it to local Gust source; run Hub commands from `hub/`.

## Install

Latest trunk snapshot with mise:

```sh
mise use -g ubi:dector/gust@snapshot
```

The `snapshot` release is rebuilt on every push to `trunk`.

As a Go tool:

```sh
go get -tool github.com/dector/gust@latest
go tool gust -e 'go run ./cmd/server'
```

## Usage

```sh
gust -e 'go run ./cmd/server'
gust -e 'go test ./...' -e 'go run ./cmd/server'
gust -e 'go run ./cmd/server' --e.before 'templ generate' --e.before 'sqlc generate'
gust -e 'go run ./cmd/server' --e.after 'notify-send reloaded'
gust -e 'go run ./cmd/server' -p 8080
gust -e 'go run ./cmd/server' -p 8080:5000
gust -e 'go run ./cmd/server' -p 8080:5000 -h /health
gust -e 'go run ./cmd/server' -p 8080:5000 --sleep 15m
gust -e 'go run ./cmd/server' -p 8080 -h /health -T
gust -e 'go run ./cmd/server' -p 8080:5000 -h /health -T
gust -e 'go run ./cmd/server' -p '?:?' -h /health -T
gust -e 'go run ./cmd/server' -TT
gust -e 'go run ./cmd/server' -p 8080 --exclude frontend/node_modules -v
gust -e 'go run ./cmd/server' --exclude.glob '*_templ.go'
gust -e 'go run ./cmd/server' -p 8080:5000 --optin comments
```

Flags:

- `-e <cmd>`: required, repeatable. Gust runs each command in its own
  `/bin/sh -c`, in argument order, and skips later commands if one fails.
  The last command is the supervised app.
- `--e.before <cmd>`: repeatable command to run before each rerun. Fail-fast; a
  failure aborts the rerun and leaves the running app untouched.
- `--e.after <cmd>`: repeatable command to run after each start.
- `-p <port>`: optional app port, or `app:proxy` ports. `?` asks the OS for a free port (for example `-p '?'`, `-p '?:?'`, `-p '8080:?'`). `?` starts at a path-derived port and probes for a free one, so ports stay the same across launches when available. An empty proxy slot (`-p '?:'`) disables the proxy; an empty app slot cannot be proxied because Gust cannot discover the server's default port. Without `-p`, the app chooses its own port. When an app port is set, Gust passes it to the child as `PORT` (overriding any inherited `PORT`); the app must listen on that port. The proxy port is passed as `GUST_PROXY_PORT`. Without `-p` or `-TT`, Gust leaves `PORT` unchanged. There is a small race between choosing ports and the app/proxy binding them.
- `-h <path>`: optional health endpoint. Requires an app port.
- `--sleep <duration>`: stop the app after this much idle time (for example `15m`). Off by default. Requires a proxy (`-p app:proxy` or `-TT`).
- `--green-blue`: enable [experimental green-blue restarts](#experimental-green-blue-restarts). Requires a proxy and `-h`.
- `--green-blue.timeout <duration>`: maximum time to drain the old instance (default `30s`). Requires `--green-blue`.
- `-T`: expose the reload-proxy port through Tailscale Serve when enabled; otherwise expose the app port. Requires `-p`; no argument.
- `-TT`: enables Tailscale Serve and the proxy. Uses inherited `PORT` for the app server if non-empty; otherwise selects a stable free app port. The proxy always gets a separate stable free port. Invalid `PORT` values are rejected. If `-p` is also provided, its port selection wins and `-TT` acts as `-T`.
- `--exclude <path>`: repeatable watched-path exclude.
- `--exclude.glob <glob>`: repeatable glob exclude for watched events.
- `--optin <feature>`: opt in to an optional feature; repeatable. `comments` enables browser comments and `gust ctl comments`; `sounds` enables ambient rain/thunder toggles in the panel; `dev` enables Gust self-development tools (Ctrl+click selection of any element, including Gust's own UI, and page reload after proxy reconnect). All are disabled by default. `dev` requires `comments` and a proxy.
- `-v`: verbose Gust logs.
- `GUST_INFO=1`: enable info logs initially. Press `i` to toggle them.

`--exclude` values are relative path prefixes. Use them for directories or whole subtrees, for example `--exclude frontend/node_modules`.

`--exclude.glob` values use Go filepath glob syntax and are matched against both the project-relative path and the file basename. The pattern must match the whole value. `*` does not cross `/`, so `assets/*.tmp` matches `assets/cache.tmp` but not `assets/nested/cache.tmp`. A basename glob like `*_templ.go` matches files with that name pattern in any directory.

### Convert launch commands to KDL2

```sh
gust spec import -- -e 'npm run build' -e 'npm run preview' > gust.kdl
gust spec export gust.kdl
# gust -e 'npm run build' -e 'npm run preview'
```

Import takes Gust arguments after `--`. Export validates the spec and prints a
shell-quoted command; pass `-` to read KDL from stdin. Neither command runs the
app. Repeated `exec` nodes become ordered `-e` flags. See `gust man spec` for the
file format and grouped hooks and exclusions. Only launch commands are supported.

### Stop idle apps with `--sleep`

Gust starts the app immediately. The idle countdown starts when the app is
ready and no app requests are in flight, or when the last one finishes. App
WebSockets and streams keep the app awake, but Gust's own status and reload
traffic doesn't count.

When the app stops, Gust and the proxy stay up. The next request through the
proxy wakes the app and waits for it to start. Concurrent requests share the
same startup. If waking fails or times out, the proxy returns HTTP `503`.

An explicit reload (`r` or `gust ctl rerun`) also wakes the app. File changes
and requests sent directly to the app port don't. Waking starts a fresh process,
so state stored only in memory is lost.

### Experimental green-blue restarts

```sh
gust -e 'go run ./cmd/server' -p 8080:5000 -h /health \
  --green-blue --green-blue.timeout 15s
```

Open the **proxy URL** (`http://127.0.0.1:5000` in this example), not the app
port. Gust starts the replacement on a different port and switches new requests
only after the replacement passes its health check. If the check fails, the
old instance keeps serving. Your app must listen on the `PORT` Gust provides
and support running two instances at once. Gust logs an experimental warning
when the mode is enabled.

Requests and connections already forwarded to the old instance, including app
WebSockets and SSE streams, can finish there. All new requests go to the
replacement, even from a tab that was already open. Gust stops the old instance
when the last request or connection finishes, or cancels what remains when the
drain timeout expires. Use a positive duration such as `15s` or `15m`; the
default is `30s`.

Gust delays browser auto-reload until the drain ends. If another restart is
requested during the drain, Gust queues it rather than running a third instance.

## Developing Gust's own panel

Run `ror dev:self` from the repository root. The external supervisor in
`tools/dev-self.sh` builds Gust before restarting it on source changes; if a
build fails, the running instance stays up. It serves `docs/demo` on
path-stable app and proxy ports (when available) and enables Tailscale Serve (`-T`). Gust's
keyboard controls (`r`, `s`, `i`, `D`) work through the wrapper. Press `q` or
Ctrl+C to restart Gust; press Ctrl+C again to stop the wrapper. To disable
Tailscale locally, use `DEV_SELF_TAILSCALE=0 ror dev:self`.

In comment mode, Ctrl+click selects **any** element on the page, including
all of Gust's own UI: the panel, the toolbar, comment threads, thread pins, the
popover, the breadcrumbs, the server log and the count badges. A comment made
that way captures that element's real text and HTML. A plain click still
operates the panel, and without Ctrl Gust's own nodes are not selectable. A pin
on Gust's own UI is anchored on a stable id (the thread id, the log section
name) instead of the text on screen, so it survives a thread changing state or
the log scrolling. Because a Ctrl comment on the panel captures the log and
existing comment text, keep `-T` dev mode for trusted viewers only.
After the supervisor restarts Gust, the browser reloads on reconnection.
Comment data persists across Gust restarts. Before editing Gust source, have the
agent record the received batch context; seen unfinished comments are recoverable
with `comments --pending` and remain grouped by `batchId`.

## Tailscale exposure

Install and sign in to Tailscale, then use `-T -p <app port>` or
`-T -p <app port>:<proxy port>`. Gust starts a foreground `tailscale serve`
when startup reaches the proxy setup, before app readiness checks. It targets
`127.0.0.1:<proxy port>` when the reload proxy is enabled, including its
WebSocket traffic; otherwise it targets `127.0.0.1:<app port>`. Gust logs
the HTTPS URL when Serve reports it and warns if exposure fails or exits. An
exposure failure does not stop the local app; a later successful app restart
retries it.

The HTTPS port is deterministic for the project directory (independent of the
local app or proxy port), in the high range 49152–65535. If it is already
configured in Tailscale, Gust probes up to 64 successive ports without
overwriting existing Serve settings. The
same foreground session stays open through app restarts, and Gust closes it on
shutdown. Occupancy can change the selected port between Gust invocations.
Tailscale Serve's status check is not atomic with startup: another process
configuring the same port at the same time can still race it.

## Tasks

With repeated `-e`, each command starts in the project directory with the app's
port environment. Shell state such as `cd` and exported variables does not carry
over. Only the last `-e` is checked for readiness. Earlier commands must finish
successfully before the app or any `--e.after` command can start.

`--e.before` and `--e.after` wrap `-e` with codegen or asset steps. Before
commands run first, while the old app is still serving. If any before command
fails, Gust aborts the rerun and keeps the old app running. After commands run
once the app is up. Unlike `--e.before`, the `-e` sequence normally runs after
the old app stops; in green-blue mode it runs as part of staging the replacement.
Before and after hooks suppress filesystem reloads while they run. If `-e`
commands write generated files, exclude those paths or use `--e.before` to avoid
reload loops. See `docs/before-after.md` for details.

When stdin is a terminal, press `r` to rerun, `s` to pause/resume auto-reload from file watching, `i` to toggle info logs, `D` to toggle browser debug outlines (proxy mode), and `q` or Ctrl-C to quit. Info logs are disabled by default and show the file or directory that triggered a reload. Manual `r` reruns still work while auto-reload is paused. Resuming runs one reload if file changes were missed. Gust also prints its Unix socket path on startup. Agents can send `{"action":"status"}` or `{"action":"rerun"}` as one JSON request per connection.

## Find running instances

Run `gust ctl probe` (or `go tool gust ctl probe`) from any directory to find running
Gust instances for your user. It scans the shared control-socket directory and
prints each responsive instance's workdir, state, local URL (proxy URL when
available), and Tailscale URL when exposure is active. Instances without `-p`
appear with an unknown local URL. Unreachable/stale sockets are ignored, not
deleted.

Go programs can discover the same instances with `github.com/dector/gust/pkg/probe`:

```go
instances, err := probe.Scan(ctx)
if err != nil {
    return err
}
for _, instance := range instances {
    fmt.Println(instance.Root, instance.State, instance.SocketPath)
}
```

`Scan` returns structured results sorted by workdir. Stale sockets are skipped.
Each instance includes its app/proxy ports and Tailscale URL when available.
Multiple instances in one workdir have distinct sockets and all appear in probe;
the CLI prints their socket paths when their workdirs match.
`gust ctl` without `-S` targets the primary (workdir-derived) socket; use
`-S <SocketPath>` to target another instance. If the primary exits, use `-S`
to reach a remaining instance until a new primary starts.

## Control

Agents and scripts control a running Gust instance with `gust ctl` (or
`go tool gust ctl` when installed as a Go tool):

```sh
gust ctl status   # state, ports, version, auto-reload, last exit
gust ctl probe    # all running instances, local and Tailscale URLs
gust ctl pause    # pause filesystem auto-reload
gust ctl rerun    # reload now (works while paused)
gust ctl resume   # resume auto-reload
gust ctl logs     # output captured from the last failed exit
gust ctl comments                     # list all unfinished threads
                                      # (created, submitted, seen, review)
gust ctl comments --filter all        # include resolved (done) threads
gust ctl comments --filter done,review  # only these states
gust ctl comments --wait              # wait for oldest submitted comment batch
gust ctl comments --wait --one        # claim one comment at a time from oldest batch
gust ctl comments --wait --peek       # view oldest batch without marking comments seen
gust ctl comments --wait --one --peek # view its oldest submitted comment without claiming it
gust ctl comments --pending           # recover seen unfinished comments
gust ctl comments reply <id> <text>   # agent reply on a seen thread
gust ctl comments reply <id> <text> --human  # human reply; reopens a review
                                      # thread as submitted for the agent
gust ctl comments review <id> <text>  # agent reply + mark thread review
gust ctl comments done <id>           # resolve a thread (human only)
gust ctl help
```

Other `ctl` commands find the primary instance through the socket derived from the current directory (`/tmp/gust-<uid>/<hash>.sock`). Use `-S <socket>` to target an explicit socket; `probe` instead scans all sockets and does not accept `-S`. Commands print compact text and exit `0` on success, `1` when the instance cannot be reached or the request fails, and `2` on usage errors.

Comment commands print YAML-like output by default; pass `--json` to any `gust ctl comments` command for stable JSON. Gust must be launched with `--optin comments`. Without that opt-in, comment socket commands return `comments_disabled`, browser comment API paths return 404, and the injected widget contains only reload/status controls. Opt-in works without proxy mode too, allowing ctl comment workflows without browser submission. `comments --wait` blocks until the oldest submitted batch arrives and atomically marks its comments seen; add `--peek` (also with `--one`) to inspect submitted comments without marking them seen; `comments seen <id>` claims one submitted thread without waiting for a batch; `comments watch [--since <cursor>]` blocks until any thread changes and prints the full snapshot plus a cursor without claiming anything. `comments` lists all unfinished threads (created, submitted, seen, and review), and `comments --filter <states>` limits the list to the given states (`all`, or a comma-separated list of `created`, `submitted`, `seen`, `review`, `done`); `all` includes resolved threads. `comments --pending` lists only seen-but-unfinished threads for recovery after an interrupted agent. The agent posts a reply with `comments reply`, or posts a reply and marks the thread review with `comments review`; only the human resolves a thread with `comments done`. Add `--human` to `comments reply` to record the reply as a human reply: a human reply to a review thread reopens it as submitted and creates a fresh batch for the agent inbox. Comment data persists in a per-project state file and survives restarts. In proxy mode, the injected browser panel lets viewers select page elements, add comments, and inspect thread history. Ctrl+Enter saves a comment. With no text selected, Ctrl+C (Cmd+C on macOS) enters single-comment mode immediately; press it again within 350 ms to upgrade to batch mode, or press it after that window to turn single-comment mode off. A single-comment session otherwise exits after it is saved or when Escape is pressed; selected text and editable fields copy normally. Comment mode stays active after a reload in the same tab (an open editor returns to selection mode; unsaved text is not retained). In batch mode a single Ctrl+C turns it off; Ctrl+B no longer does anything. Blue accents indicate batch mode. It controls collection only: turning it off neither submits nor discards the unsent batch, and turning it back on resumes the same batch. New comments saved in batch mode join it; existing drafts do not join automatically. The editor offers Exclude from batch, Save draft, and Send now; excluded comments remain standalone drafts, and Send now submits only that comment. Ctrl+Enter saves. A persistent “N comments in draft · Send” control submits only eligible batch members and remains available with batch mode off. Existing drafts can be added only when a non-empty batch exists. Submitted comments stay grouped by batch, with progress such as “3 of 5 ready for review”; replies and human resolution remain per-thread. Drafts can be removed with the × beside each one. Resolved threads are counted at the bottom instead of shown individually. Pins distinguish created, submitted, seen, and review threads; resolved threads have no pins. Clicking a pin opens a floating thread panel beside it with the root comment, its state, its replies, a reply box, and Resolve (plus Remove draft for drafts and Locate when the comment's element is found on the current page), instead of opening the side panel; review threads with unread agent replies are highlighted, and the panel follows the pin, updates as the thread changes, and closes when it is resolved, removed, or dismissed. Escape clears an open editor or exits comment selection mode before it dismisses the floating panel. New pins track the clicked point relative to the selected element, including when it moves or resizes. Pin placement requires a confident element match, otherwise the panel reports that the location was not found. The panel displays comments from other paths as pending. Page backgrounds (body/html) can also be selected; closing the floating editor returns to selection mode. The browser does not start an agent; use the CLI commands above to receive submitted threads, reply, and mark them review.

A typical agent flow is: `gust ctl pause`, edit files, `gust ctl rerun`, then `gust ctl resume`. Pausing only stops filesystem-triggered reloads; manual and `rerun` reloads still work. Resuming runs one reload if file changes were missed while paused.

## Browser comments with Pi

Start Gust in your project with a proxy and browser comments enabled, for example:

```sh
go tool gust -e 'your app command' -p '?:?' --optin comments
```

In a separate terminal, open Pi **in the same project directory** and enter:

```text
!go tool gust skill comments run
```

If you installed Gust on `PATH` instead of as a Go tool, use `gust` in both
commands (`gust -e ...` and `!gust skill comments run`). The instructions
printed for Pi also tell each worker to use the matching invocation for all
`ctl` commands.

This prints instructions into the Pi conversation. Pi's top-level agent only
launches one blocking worker at a time; each worker receives and handles one
submitted batch as a coordinated task, considering all comment contexts together.
It plans related changes together and includes independent fixes in the same pass
when safe. It replies to each thread separately and marks each completed thread
review. The orchestrator relays results and never resolves a thread: only the human
resolves in the browser panel. When a worker finishes, Pi launches the next worker.
Submit comments from the Gust proxy's browser panel;
leave Pi running to keep listening. Stop the Pi turn to stop the workflow. No
skill installation or `--optin dev` is needed. If Gust runs from another
directory, the worker needs its socket path with `go tool gust ctl -S <socket>`
(or `gust ctl -S <socket>` when using `gust` on `PATH`).
Comments persist across restarts. If processing is interrupted, recover seen
pending comments with `comments --pending` and group them by `batchId`; do not
combine unrelated batches. A standalone submission is a one-thread batch. Keep a
single receive owner and never run concurrent listeners. Pi must support blocking subagents for this workflow.

## Other agent skills

Print the general Gust comments skill with `go tool gust skill comments`. For
an agent asked to monitor continuously without the Pi orchestrator, use
`go tool gust skill comments watch`. Redirect either output, including its YAML
frontmatter, to your agent's skill directory:

```sh
mkdir -p ~/.pi/agent/skills/gust-comments ~/.pi/agent/skills/gust-comment-watch
go tool gust skill comments > ~/.pi/agent/skills/gust-comments/SKILL.md
go tool gust skill comments watch > ~/.pi/agent/skills/gust-comment-watch/SKILL.md
```

Replace `go tool gust` with `gust` if using a binary on `PATH`. Both printed
skills also describe which invocation to use for control commands.

## Manual

Run `gust man` for a brief manual with samples. `gust man run` covers the
runner flags, `gust man ctl` covers the control commands.

```sh
gust man
gust man run
gust man ctl
```

The pages are plain text files under `docs/man/` and are embedded into the
binary with `go:embed`.

## V1 limitations

- Linux only.
- One command and one optional app/proxy pair.
- Flags only. No config file.
- No polling watcher.
- No TLS proxy, auth, CORS controls, or multi-app support.
- Browser tooling is available only through the local proxy: full-page reload and a status panel. In-memory element comments are opt-in via `--optin comments`. The panel is not an authentication boundary; anyone who can access the proxy can submit comments when enabled.
