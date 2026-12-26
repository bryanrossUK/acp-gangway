# acp-gangway design

How acp-gangway works, for advanced users, client authors and contributors. For setup and day-to-day use, see the [README](README.md).

## What it is, and isn't

acp-gangway puts an [Agent Client Protocol](https://agentclientprotocol.com) (ACP) agent that speaks JSON-RPC over stdio onto the network. It runs on the agent's machine, and a client pairs with one agent once, then reaches it over TLS with its own revocable token.

Other bridges carry stdio over WebSocket, but they usually offer one shared token at most and leave TLS to a reverse proxy. acp-gangway aims for:

- built-in TLS, with a self-signed certificate by default and its fingerprint pinned through pairing;
- a token per pairing (one client with one agent) that can be listed and revoked on its own;
- setup that is as short as possible: `acp-gangway serve -- hermes acp`, then `acp-gangway pair`.

It deliberately doesn't do the following:

- **Understand ACP.** It copies messages and never rewrites, filters or inspects them, apart from the transport-level checks described below. Anything that needs ACP knowledge, such as sharing one conversation between clients, belongs to the agent or the client.
- **Serve several users.** One relay belongs to one Unix user, and every agent it starts runs as that user.
- **Manage agents.** It doesn't install, upgrade or configure them.

## Architecture

```
 client ──TLS/WebSocket──▶ relay ──stdin/stdout pipes──▶ agent process
 (pins the fingerprint,     (acp-gangway serve)           (one per connection)
  sends its token)                 ▲
                                   │ admin socket (HTTP over a Unix socket)
                         acp-gangway pair / pairings / revoke / reload
```

The relay is one process with two listeners:

- **the public listener** (`:7443` by default) for `/pair`, `/acp/<agent>` and `/healthz`;
- **the admin socket**, used by the local commands `pair`, `pairings`, `revoke` and `reload`.

Every WebSocket connection starts its own agent process, and the relay copies messages between the two until either side closes.

### Code layout

| Package | What it does |
|---|---|
| `cmd/acp-gangway` | The `main` function, which calls `internal/cli`. |
| `internal/cli` | Every command: flags, output and wiring. `serve.go` builds and runs the relay; `client.go` holds `connect`, `servers` and `bridge`. |
| `internal/server` | The public HTTP handlers (`/pair`, `/acp/{agent}`, `/healthz`), the admin socket's handlers and client, and the pairing link format. |
| `internal/bridge` | The `Backend` interface, the command backend that starts and stops agent processes, and the shared line and frame rules. |
| `internal/pairings` | `pairings.json`, one-time codes and the pairing rate limiter. |
| `internal/remote` | The client side's `servers.json`. |
| `internal/client` | A reference client: pair with a link, pin the fingerprint, dial an agent, unpair. |
| `internal/config` | `config.toml`, file locations, the starter config, and host detection. |
| `internal/tlsx` | Self-signed certificate generation, loading and fingerprints. |
| `internal/ui` | Terminal-aware output for commands, and the relay's log handler. |
| `internal/qrterm` | QR codes drawn in the terminal. |
| `internal/testagent` | A fake stdio agent used by the tests. |

## Wire protocol

This follows the WebSocket part of ACP's "Streamable HTTP & WebSocket Transport" proposal.

- **Endpoint:** `wss://<host>:<port>/acp/<agent>`. `<agent>` is a name from the relay's config, and it must be the agent the client's pairing is for. Clients never send a command to run.
- **Framing:** one JSON-RPC message per WebSocket text frame. Towards the agent, each frame becomes one line on the agent's stdin. Each line the agent writes to stdout becomes one text frame.
- **Transport-level checks:**
  - Binary frames are ignored.
  - A frame whose first non-space byte is `[` (a JSON-RPC batch) gets one error frame back (`-32600`, `id: null`) and isn't forwarded.
  - Raw CR and LF bytes in a frame are replaced with spaces before it's written, so one frame can never become two lines. In valid JSON, those bytes can only be whitespace between tokens.
- **Size limit:** a message can be at most `max_message_bytes` (16 MiB by default) in either direction. A bigger message closes the connection.
- **Authentication:** `Authorization: Bearer <token>` on the upgrade request. Browsers can't set headers on WebSocket requests, so the relay also accepts the token as a subprotocol. The client offers `acp` and `bearer.<token>`, and the relay selects `acp`, so the token is never echoed back in a response header.
- **Refusals:**
  - Missing or unknown credentials get `401` with `WWW-Authenticate: Bearer`.
  - A token for a different agent gets `403`.
  - An agent that is no longer configured gets `404`.
- **Connection ID:** the upgrade response carries `Acp-Connection-Id`, a random ID that also appears in the relay's logs.
- **Closing:**
  - If the agent exits, the relay closes the WebSocket with status `1011` ("agent exited").
  - If the pairing is revoked, its open connections close with `1008` ("pairing revoked").
- **Other endpoints:**
  - `GET /healthz` returns `ok` and needs no authentication.
  - `POST /pair` and `DELETE /pair` are described under [Pairing](#pairing).

There's no endpoint that lists agents. A client knows its one agent from its pairing.

## Agents

```toml
[agents.hermes-home]
command = ["hermes", "acp"]
cwd = "~"
env = { HERMES_HOME = "~/.hermes" }
```

- `command` is an argument list and is never run through a shell. `cwd` and `env` are optional. A leading `~` is expanded in `cwd`, in `env` values and in `command[0]`. `env` is added to the relay's own environment.
- **One process per connection.** The agent starts when the WebSocket opens and is stopped when it closes. To stop it, the relay closes its stdin, sends SIGTERM to its process group, then sends SIGKILL after 5 seconds. Each agent runs in its own process group, so wrappers such as `npx` don't leave orphans behind.
- **Ordinary pipes for stdin and stdout, never a socket.** Some agents stall after their first reply when stdin is a socket.
- **stderr** is logged line by line, tagged with the agent and connection ID, at debug level.
- **Backends.** The relay talks to a small `Backend` interface whose `Open` returns a message stream. The command backend is the only implementation. A backend for agents that already listen on a socket would fit behind the same interface without touching pairing or authentication.

Because each connection is its own agent process, two clients paired with the same agent are two separate conversations. Carrying a conversation from one client to another is up to the agent, through ACP's `session/load`, which the relay passes through like any other message. The same is true after a reconnect.

## Pairing

A **pairing** is one client with one agent on one relay. To reach three agents, a client pairs three times. Each pairing has its own token, which works only for its own agent, so access is as narrow as possible and each pairing can be revoked without touching the others.

### The flow

1. **The owner asks for a code.** On the relay's machine, the owner runs `acp-gangway pair --agent NAME`. `--agent` is required unless the relay was started with `serve -- CMD`, which has only one agent. There's deliberately no default for "the only agent", because it would stop working as soon as a second agent was added. How `pair` gets the code depends on whether the relay is running:
   - **The relay is running:** `pair` asks it for a one-time code over the admin socket.
   - **The relay isn't running:** `pair` listens on the relay's port itself, with the same certificate (generating it if needed). It serves only `/pair`, until the client has paired or the code has expired.
2. **`pair` prints the link.** It shows `acp-gangway connect <link>` to run on the client, the bare link for apps, and, with `--qr`, a QR code. The link is:

   ```
   acp-gangway://<host>:<port>/<agent>/<code>/<fingerprint>
   ```

   For example: `acp-gangway://192.168.1.50:7443/hermes-home/ABCDE-12345/YKP8gM2NCHvIFo9lcCadxQ`. With no `?` or `&`, it needs no quoting in a shell.
   - **The host** comes from `--host`, then `public_host` in the config, then the machine's primary IP address (the source address of its default route). A bare hostname often doesn't resolve from other machines, and on some distributions it resolves to a loopback address locally, so it isn't the default. `pair` and `serve` warn when the host can only be reached from the machine itself.
   - **The fingerprint** is the first 128 bits of the SHA-256 of the leaf certificate's DER encoding, in base64url without padding (22 characters). That's far out of reach of a forged certificate, and keeps the link short. With TLS off, the fingerprint is the word `tls-off`.
3. **`pair` waits** and reports, for example, `Paired 7k2q with hermes-home (from macbook)`, or that the code expired. With `--no-wait`, it prints the link and exits. This only works while the relay is running.
4. **The client connects** to `https://<host>:<port>/pair` and accepts the certificate only if its fingerprint matches the link. Hostname and CA checks don't apply, because the pin is the trust.
5. **The client redeems the code** by sending `{"code":"…","from":"macbook"}`, where `from` is a label for itself. The relay replies:

   ```json
   {"server": "hermes", "agent": "hermes-home", "pairing": "7k2q", "token": "agw_…", "cwd": "/home/hermes"}
   ```

   - `server` is the relay's friendly name: `name` in the config, which defaults to the short host name.
   - `cwd` is the folder the agent runs in, as an absolute path: the agent's `cwd` with `~` expanded, or the relay's own folder when it isn't set. ACP's `session/new` and `session/load` require a `cwd`, and a remote client can't know the paths on the relay's machine, so this gives it one to send. It reflects the config at pairing time; if the agent's `cwd` changes later, clients keep the old value until they pair again.

   The client checks that `agent` matches the link, then stores the token, the fingerprint, the agent and `cwd`, and pins the fingerprint on every later connection.

### Codes, IDs and tokens

- **Codes** are 10 characters of Crockford base32 (50 bits), shown as `XXXXX-XXXXX`.
  - Input is case-insensitive and ignores the hyphen.
  - A code is for one agent, works once, and expires after 5 minutes.
  - Codes exist only in the relay's memory, so restarting the relay voids them.
- **`/pair` only answers while a code is pending**, and returns `404` otherwise, so pairing is open only while someone has asked for it.
- **Refusals don't say why.** The client is only told that the code is wrong, used or expired (`403`), which gives nothing away to someone guessing codes. The relay's log gives the real reason: `is unknown`, `expired 34s ago`, or `was already used by pairing 7k2q (macbook) 2m ago`. To tell these apart, used and expired codes are remembered in memory for an hour, never on disk.
- **Failed attempts are rate-limited**, at 5 a minute per client IP and 30 a minute overall. An attempt over the limit gets `429` without the code being checked. Successful pairings don't count, because pairing one client with several agents in a row is normal.
- **Pairing IDs** are four lower-case Crockford characters (for example `7k2q`), unique on the relay. Users never choose names, so there's nothing to keep unique. The client's `from` label is shown next to the ID to help people recognise it. It's cleaned to printable characters and at most 64 characters, and it needn't be unique.
- **Tokens** are 32 random bytes, base64url-encoded with an `agw_` prefix. The relay stores only their SHA-256 hashes and compares them in constant time.
- **Unpairing:** a client removes its own pairing with `DELETE /pair` and its token (`204`). `acp-gangway servers remove` does this, and any client should do the same when its user removes the agent, so no unused tokens are left on the relay.

## Pairings file

`pairings.json` is managed by the relay:

```json
{
  "version": 1,
  "pairings": [
    {
      "id": "7k2q",
      "agent": "hermes-home",
      "from": "macbook",
      "token_sha256": "9a1e…",
      "paired_at": "2026-10-31T19:00:00Z",
      "last_seen": "2026-10-31T19:05:00Z"
    }
  ]
}
```

- **`acp-gangway pairings`** lists the pairings, and can filter with `--from` (a case-insensitive match on part of the label) or `--agent`. A pairing whose agent is no longer in the config shows as "not configured", and its connections are refused.
- **`acp-gangway revoke <id>`** removes exactly one pairing and closes its open connections at once.
- **`last_seen`** is kept in memory and written to disk at most once a minute per pairing, and again on shutdown.
- **Writes are atomic:** a temporary file in the same folder, then fsync, then rename.
- **When the relay isn't running,** `pairings` and `revoke` work on the file directly.

A connection is checked against the pairings twice: once when it authenticates, and again once it's being tracked. A revoke that lands between the two still closes it.

## Reloading the config

`acp-gangway reload`, SIGHUP, or `systemctl --user reload acp-gangway` rereads `config.toml` without dropping connections:

- added agents can be paired straight away;
- changed agents (command, cwd or env) use their new settings from their next connection;
- removed agents refuse new connections, and their pairings show as "not configured";
- open connections keep the agent process they already have;
- the relay logs, and `reload` prints, the agents now available.

The relay swaps its table of agents under a lock, so a connection that is starting gets either the old agent or the new one.

If the new config doesn't load, the relay keeps the old one and says why. `listen`, `name`, `public_host`, `max_message_bytes` and `[tls]` only change on a restart, and a reload warns when they differ.

An agent's name is its identity. Renaming an agent orphans its pairings, and reusing a name for a different agent points the existing pairings at the new one. This is documented rather than prevented.

## TLS

```toml
[tls]
mode = "self-signed"   # "self-signed" (default) or "off"
# cert = "/path/fullchain.pem"
# key  = "/path/privkey.pem"
# hosts = ["agents.lan"]
```

- **`self-signed`:** if `server.key` and `server.crt` are missing, the relay generates them. It uses ECDSA P-256, a 10-year validity, and subject alternative names for the host name, `localhost`, the machine's addresses and any `hosts`. A new certificate means a new fingerprint, so every client has to pair again.
- **`cert` and `key`** point at your own files, which are used as they are (for example, a certificate from your own CA). Pairing pins whichever leaf certificate is served.
- **`off`:** plain HTTP and WebSocket, for running behind your own TLS proxy. It has to be chosen explicitly, and the relay logs a warning on every start.

## Files

Everything lives in `~/.config/acp-gangway/`, or `$XDG_CONFIG_HOME/acp-gangway/`, or `$ACP_GANGWAY_HOME`. The folder is mode 0700.

| File | Mode | Written by | Notes |
|---|---|---|---|
| `config.toml` | 0600 | you | Holds no secrets. The relay never rewrites it. |
| `server.key` | 0600 | relay | Generated in self-signed mode. |
| `server.crt` | 0644 | relay | Its fingerprint is what clients pin. |
| `pairings.json` | 0600 | relay | Token hashes only. |
| `servers.json` | 0600 | client | Saved agents and their tokens, for `connect` and `bridge`. |

The relay warns about modes that are looser than this, and fixes them.

**The admin socket** is `$XDG_RUNTIME_DIR/acp-gangway.sock`, or `admin.sock` in the config folder when `XDG_RUNTIME_DIR` isn't set (as on macOS). `$ACP_GANGWAY_SOCKET` overrides both, which helps because macOS caps socket paths at 104 bytes.
- It's created with mode 0600. On Linux, the relay also checks the peer's UID (`SO_PEERCRED`) and refuses anyone but its own user.
- It speaks HTTP, which gives routing and JSON without a protocol of its own: `POST /pair`, `GET /pair/{id}/wait`, `GET /pairings`, `DELETE /pairings/{id}` and `POST /reload`.

## Commands

```
acp-gangway init [--force]
acp-gangway serve [--config F] [--listen ADDR] [--name AGENT] [--log-format F] [--verbose] [-- CMD ARGS…]
acp-gangway pair [--agent NAME] [--host HOST] [--qr] [--no-wait]
acp-gangway pairings [--from TEXT] [--agent NAME]
acp-gangway revoke ID
acp-gangway reload
acp-gangway connect LINK [--as NAME] [--from LABEL]
acp-gangway servers
acp-gangway servers remove NAME
acp-gangway bridge [NAME] [--linger D] [--verbose]
acp-gangway version
acp-gangway about [--licences]
```

- **`init`** writes a commented starter config. It adds a `hermes` agent if `hermes` is on the `PATH`, and fills in `public_host` with the detected IP address. In self-signed mode, it also generates the certificate, so the fingerprint is known before the first `serve`. It won't overwrite an existing config without `--force`.
- **`about`** prints what acp-gangway is, its project link and licence, and the third-party code built into the binary (the Go standard library and runtime, and each module in `go.mod`) with versions and licences. `about --licences` prints their copyright notices and licence texts in full. Their licences ask for these notices to accompany binary copies, and embedding them means a bare binary carries them wherever it goes. The texts live in `internal/about/notices/`, and a test fails if a module in `go.mod` has no notice there.
- **`serve -- CMD ARGS…`** is the quick start with no config. It adds an agent that runs the command, named by `--name` or after the command's base name. If a `config.toml` exists, its settings and agents are used as well.

## Output and logs

Every command adapts its output to whether it's writing to a terminal (`internal/ui`):

- **In a terminal:** readable output, with ✓, ! and ✗ marks, aligned details and next steps. It's in colour unless `NO_COLOR` is set or `TERM=dumb`. Errors are a ✗ line with a hint underneath.
- **Otherwise** (pipes, scripts, systemd): the same content, plainly, with stable prefixes (`warning:`, `error:`, `label: value`). `pair` prints the link on the first line, and errors are one line starting `acp-gangway:`.

`serve` follows the same rule for its log (`--log-format auto`):

- **In a terminal:** a start-up summary, then one short line per event, such as `21:26:06  7k2q (macbook) connected to hermes  from 192.168.1.20`.
- **Otherwise:** slog `key=value` text, which suits journald.

`--log-format pretty|text|json` overrides the choice. Agent stderr and per-connection detail (agent started and exited, connection IDs) are at debug level, so they only show with `--verbose`.

People see a relay as `host:port` everywhere. The `wss://…/acp/<agent>` endpoint is protocol detail: it's logged at debug level, and documented for client authors.

The relay never logs tokens or codes, apart from printing a code to the `pair` command that asked for it.

## Client side: connect and bridge

The same binary is also a client, so tools that can only start an ACP agent as a local stdio command can use a remote agent.

- **`connect`** redeems a pairing link as described above. It sets `from` to the machine's short host name (or `--from`), then saves the agent under a name.
  - The name defaults to the agent's name on the relay.
  - Pairing again with the same agent on the same relay (same address and certificate) replaces the saved entry and unpairs the old pairing.
  - Any other entry with the same name, such as a same-named agent on another relay, gets a `-2` suffix.
  - With `--as`, a name that's already taken is refused before the single-use code is spent.
- **Failures are explained,** with what to do:
  - a name that doesn't resolve (ask for a link with `pair --host <IP>`);
  - nothing listening;
  - a timeout;
  - a connection closed on the way (a firewall, VPN or proxy);
  - a refused code (run `pair` again);
  - and, loudly, a certificate that doesn't match the link.
- **`bridge`** connects to the saved agent with its token and pinned fingerprint. Each stdin line becomes one text frame, and each frame becomes one stdout line. Stdout carries nothing but ACP; errors and `--verbose` logs go to stderr.
- **Piped use:** when stdin reaches EOF, `bridge` keeps copying the relay's replies until the relay has been quiet for `--linger` (2 seconds by default), then closes normally. So `echo '{…}' | acp-gangway bridge` prints its reply. WebSocket has no half-close, so this is the closest equivalent.
- **There's no automatic reconnect.** Each connection gets its own agent process on the relay, so reconnecting silently would hand the tool a fresh agent mid-conversation. `bridge` exits instead:
  - with 0 when stdin closes;
  - with 1 when the relay closes or refuses the connection, giving the reason on stderr (for example, that the pairing was revoked).
- **`servers remove`** unpairs on the relay (`DELETE /pair`), then forgets the token. If the relay can't be reached, it still forgets the token, and prints the `acp-gangway revoke ID` to run on the relay.
- **`servers.json`** holds each entry's name, URL, fingerprint, agent, pairing ID, the agent's folder (`cwd`) and token. `bridge` doesn't rewrite the `cwd` a tool sends, because the relay never parses ACP; `connect` prints the folder so it can be set in the tool. It's written atomically with mode 0600. There's no OS keychain integration.

## Security model

- **Trust in the relay comes from the pairing link.** Pinning the certificate fingerprint from the link defeats a man-in-the-middle on first contact, as long as the link travels over a channel the owner trusts, such as their own terminal or a QR code on their own screen. After that, every connection pins the same fingerprint.
- **Trust in a client comes from its token.** Anyone holding a pairing's token can drive that pairing's agent, with the access of the relay's user. Tokens are high-entropy and stored only as hashes, so a leak of `pairings.json` doesn't reveal them.
- **Pairing is closed by default.** `/pair` only answers while a code is pending. Codes are short-lived, single-use, kept only in memory and rate-limited on failure.
- **Least privilege.** A token reaches one agent only. Revoking it drops that pairing's open connections at once.
- **Local administration** goes through a socket that only the relay's own user can use.
- **Resource limits:** messages have a size cap, HTTP header reads and idle keep-alive connections have timeouts, and an agent that stops reading its stdin can't block the relay from stopping it.
