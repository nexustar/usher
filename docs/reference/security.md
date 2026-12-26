# Security and trust model

usher is a single-user tool. Web authentication protects access through its
HTTP interface; it is not a security boundary against software already running
as the same operating-system user.

## Web authentication

Set or rotate the web password from a terminal:

```sh
usher set-password
```

- The password needs at least 8 characters. A running usher picks up a new one
  on the next request, without a restart.
- `usher set-password --clear` removes the password. That needs a restart: a
  running usher keeps the old one. Without a password, a non-loopback address
  needs `--insecure` or a trusted proxy header.
- The password is stored as an Argon2id hash in `<data-dir>/auth.json`, with
  mode `0600`.
- A separate 32-byte HMAC secret is generated at `<data-dir>/secret` on first
  start and reused across restarts.
- The HttpOnly, SameSite=Lax login cookie is derived from the secret, current
  password hash and issue time, and usher stops accepting it after 30 days. It
  is also Secure when the request arrived over HTTPS, directly or per
  `X-Forwarded-Proto`. There is no server-side session table, so Sign out only
  drops the cookie from that browser.
- Changing the password changes the hash and invalidates every existing login
  cookie. This is the way to sign out other devices. Streams already open stay
  open until they reconnect.
- Login attempts run one at a time and are rate-limited globally. After five
  failures, the delay grows exponentially from one second to a maximum of 60
  seconds, so someone guessing can also keep you from signing in, though not
  sign out a browser that already is. A successful login resets the counter.

usher refuses to bind directly to a non-loopback address unless a password is
configured. A reverse proxy or tunnel connecting to loopback does not trigger
that check, so remote-access setups must set a password explicitly.

Without a password, usher only answers requests addressed to `localhost` or
an IP address; reaching it by host name (a tunnel, MagicDNS) needs a password.

### Behind an authenticating proxy

`--auth-header NAME` replaces the password with the identity a reverse proxy
(oauth2-proxy, Cloudflare Access, Tailscale Serve) attaches to each request it
has authenticated. A request carrying that header is signed in as its value;
one without it gets 401. Every state-changing request is logged with that value
as `actor`. `--logout-url` points Sign out at the proxy's logout address;
without it the entry is hidden.

Two conditions make this safe, and usher can check neither:

- The proxy sets or removes that header on every request it forwards, OPTIONS
  included, so a client cannot supply its own value.
- The proxy is the only way to reach usher's port: a loopback bind beside the
  proxy, or a network policy.

Everyone the proxy admits shares one usher: the same sessions, approval prompts
and OS user. See
[Run usher behind an authenticating proxy](../solutions/auth-proxy.md).

## Agent permissions

The web permission UI supervises agent requests; it does not protect the
authenticated user from themselves.

Native backend protocols carry permission requests between usher and managed
agents. The remaining Claude hook channel uses a Unix domain socket with mode
`0600` and never traverses the web port. Approval persistence is local to the
usher data directory.

Each session has an approval — who answers its approval requests — kept in
`sessions.json`; a session without one asks, as both CLIs do by default. Set
one on the default agent to start new sessions elsewhere:

| Approval | Claude | Codex | pi | agy |
|---|---|---|---|---|
| `ask` | you, in `default` | you | you | you |
| `auto` | its classifier, in `auto` | its `auto_review` reviewer | — | its reviewer, in `auto` |
| `full` | usher allows each one | usher allows each one | usher allows each one | usher allows each one |

An approval changes who answers, not what the agent may do: Codex's sandbox stays
what its config and flags make it. The exception is agy's `auto`, which also runs
commands in agy's sandbox and asks before one leaves it. Claude and agy switch at
once, Codex from its next turn. `bypassPermissions` is never used: Claude cannot
enter it after spawn. Where Claude's `auto` cannot check a call, it asks you.

## What usher protects against

With a password configured, usher's web authentication protects against:

- Other devices on the LAN or tailnet reaching the web port.
- A compromised tailnet peer attempting to use usher.
- Accidental direct exposure through `--addr 0.0.0.0`; startup is refused until
  a password exists.
- A neighboring container sharing the host network namespace but not the
  filesystem, because it cannot read authentication state or reach the hook
  socket.

## What usher does not protect against

Code running as the same operating-system user can read usher's authentication
files, read native agent transcripts, or invoke the agent CLIs directly. The OS
user account is therefore the trust boundary.

If you need isolation from local code, use a dedicated user, container, virtual
machine, or sandbox. An editor exposed through the same host should be treated
as shell access and protected independently.

usher also is not a filesystem security API. It has no directory-listing
endpoint; the image endpoint serves any raster image the usher user can read,
and remote images in a transcript render as links rather than load. Its
explicit exceptions — uploaded files, transcript image references, editor deep
links, and one constrained tmux shell per working directory — are convenience
features inside the same single-user trust boundary.

## Project trust

Sessions started through usher load project-local configuration as if the
working directory were trusted, without recording that as a decision:
configuration the repository itself supplies — hooks, extensions, MCP
servers, command policies — loads without a prompt, and some of it runs before
any tool call reaches the permission UI. Do not open a session in a repository
you would not run code from, or put usher in a container first.

- **Claude Code** skips its trust dialog in the non-interactive mode usher
  uses, and has no per-project opt-out.
- **Codex** threads carry a trust override that lasts for that thread only. It
  also gives an undecided project the workspace-write sandbox instead of the
  read-only one.
- **pi** workers start with `--approve`.
- **agy** (Antigravity CLI) runs `agy acp` with no trust override; its own
  permission settings decide what it asks through ACP.

Nothing is written to the agents' own trust stores, so running them in a
terminal behaves as before. A project you marked untrusted there —
`trust_level = "untrusted"` in Codex's `config.toml`, "Do not trust" in pi's
`/trust` — stays untrusted in usher. A trust flag passed through `--pi-args`,
or a `projects` override through `--codex-args`, also wins.

For deployment examples, see [Access usher remotely](../solutions/remote-access.md).
