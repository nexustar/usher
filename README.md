# usher

*Unified Session Hub for Extended Reach.*

Drive the Claude Code, Codex, pi, and Antigravity CLI sessions on your machine
from any browser or supported messaging app — including your phone.

<p align="center">
  <img src="docs/screenshot.png" alt="usher dashboard" width="830">
</p>

## Why usher

- **No session migration.** usher discovers native sessions in place, including
  work started from a terminal or IDE. Native transcripts remain the source of
  truth: usher keeps only lightweight metadata such as pins and titles, and
  every session remains usable through its original agent without usher.
- **Keep the native agents.** usher drives the official Claude Code and Codex
  CLIs, plus pi and Antigravity CLI (over its ACP server), instead of
  reimplementing their agent loops.
- **Work from any device.** Start a task at your desk, follow it from your phone,
  send a follow-up, or handle a permission request. The web UI installs as a
  PWA on desktop and mobile.
- **See every project together.** Discover, search, pin, archive, fork, and
  resume sessions across projects and backends from one dashboard.
- **Stay local-first.** Sessions and agent processes remain on your machine.
  Remote access is through infrastructure you control, such as Tailscale or
  Cloudflare Tunnel.
- **Simple by design, composable by default.** usher stays focused on session
  routing and works with the tools you already use — native agent CLIs,
  tunnels, editors, and messaging apps. Its implementation follows the same
  KISS principle: a static, stdlib-first Go binary with a plain-JavaScript
  frontend, no npm, and no build step.

## Quick start

You need at least one supported agent installed, signed in, and run once:
Claude Code, Codex, pi, or Antigravity CLI (`agy`). The optional terminal also
needs `tmux`.
On Windows, run usher inside
[WSL](https://learn.microsoft.com/en-us/windows/wsl/install).

Install the latest release binary and start it as a user-level service
(launchd on macOS, systemd on Linux). macOS binaries are signed and notarized.
Re-run the same command to upgrade:

```sh
curl -fsSL https://raw.githubusercontent.com/nexustar/usher/main/install.sh | bash
```

Or build from source and run it in the foreground; re-run `go install` to
upgrade:

```sh
go install github.com/nexustar/usher/cmd/usher@latest
usher serve
```

To keep a source build running in the background, adapt the example
[launchd property list](docs/io.github.nexustar.usher.plist) or
[systemd user unit](docs/usher.service); each file includes setup and
log-viewing instructions.

Open <http://127.0.0.1:7777>. Each backend is enabled automatically when its
session directory exists, and existing sessions appear without an import step.
Run `usher serve -h` for the complete option list. Restarting usher interrupts
any turn in progress.

usher listens on loopback without a password. Before using it away from the
host machine, run `usher set-password` and follow
[Remote access](docs/solutions/remote-access.md).

To uninstall what the install script set up:

```sh
usher setup --remove
launchctl bootout gui/$(id -u) ~/Library/LaunchAgents/io.github.nexustar.usher.plist  # macOS
systemctl --user disable --now usher                                                  # Linux
rm ~/.local/bin/usher
```

## Main features

- **Sessions:** discover existing sessions, create new ones, resume, fork,
  rename, pin, archive, search, switch backend or model, and use named
  session agents.
- **Live work:** stream assistant output and tool activity, interrupt turns,
  answer questions and MCP elicitations, and approve or deny native backend
  permission requests.
- **Queueing:** messages sent during a turn are queued and can be taken back
  or sent now; a session stopped by a usage limit continues after the limit
  resets.
- **Context:** render markdown, Mermaid diagrams, images, uploads, subagents,
  context usage, and compaction events from the transcript. Session details
  list the MCP servers and plugins a session has loaded, with MCP sign-in.
- **Accounts:** see subscription usage limits and sign in to agent accounts
  from Settings.
- **Remote control:** responsive PWA, Web Push notifications, and optional
  Telegram or Lark/Feishu integration.
- **Per-session tools:** one tmux shell per working directory and an optional deep
  link into an editor such as code-server.
- **Agent updates:** check agent CLI versions and run their own update commands
  from Settings, on request. Sessions of a backend whose CLI is missing stay
  readable.
- **Router:** one session holds usher's routing tools: it can list, search,
  create, and hand work to the other sessions, and shows their replies as they
  land.

## Scope

- **A GUI for the agent CLIs, not an agent platform.** usher fixes what is
  awkward in a terminal and otherwise stays close to the native experience.
- **In the UI only when it helps.** usher builds in what is better seen than
  read in a terminal, or what you change often; for the rest, use the CLI or
  ask the agent.
- **Useful under or beside other tools.** Build on usher, or use it as a raw
  session viewer next to another solution.

## Architecture

```mermaid
flowchart LR
  clients["browser · PWA · IM"]
  subgraph host["your machine"]
    usher["usher<br/>web UI · router · permissions"]
    drivers["backend protocols<br/>Claude · Codex · pi · agy"]
    logs[("native session transcripts")]
    shells["per-directory tmux shells"]
  end
  clients <-->|"HTTP · SSE"| usher
  usher <-->|"send · stream · interrupt · approve"| drivers
  drivers -->|"write turns"| logs
  usher -.->|"discover + tail"| logs
  usher <-->|"whole-text input + fixed controls"| shells
```

- Backend protocols run turns and report lifecycle, streaming, model, and
  permission events; usher normalizes those events for the UI and reads
  everything else from the transcripts.
- The router session manages sessions and routes messages. It does not answer
  substantive questions itself; the full-context coding-agent session does.
- usher does not browse the machine. File uploads, transcript image
  references, editor links, and the deliberately limited tmux shell are
  explicit paths, not a general filesystem API.

## Documentation

Solutions are task-oriented guides for combining usher with the rest of your
setup:

- [Access usher remotely](docs/solutions/remote-access.md)
- [Use usher with code-server or another editor](docs/solutions/code-server.md)
- [Run usher behind an authenticating proxy](docs/solutions/auth-proxy.md)
- [Connect Telegram, Lark, or Feishu](docs/solutions/im.md)

Reference material explains stable behavior that is not useful to repeat in
command-line help:

- [Security and trust model](docs/reference/security.md)
- [Session agents](docs/reference/agents.md)
- [Router MCP](docs/reference/router-mcp.md)
- Complete CLI options: `usher serve -h`
