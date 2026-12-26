# acp-gangway

Run an [Agent Client Protocol](https://agentclientprotocol.com) (ACP) agent on one machine and use it from another, safely.

Most ACP agents (Hermes, Claude Code's ACP adapter, and others) speak JSON-RPC over stdio, so they can only be used on the machine they run on. acp-gangway is a small relay that puts them on the network over WebSocket, with:

- **built-in TLS**: a self-signed certificate by default, which clients trust by pinning its fingerprint when they pair, so there's no CA or reverse proxy to set up;
- **one-time pairing**: a short-lived code, shown as a link or QR code, that a client swaps for its own token;
- **a token per pairing** that you can list and revoke on its own.

The same binary is also a client, so tools that can only start a local stdio agent can use a remote one.

```bash
acp-gangway serve -- hermes acp    # on the agent's machine
acp-gangway pair                   # in another terminal: prints a pairing link
```

## Contents

- [Install](#install)
- [Quick start](#quick-start)
- [Several agents](#several-agents)
- [Managing pairings](#managing-pairings)
- [TLS](#tls)
- [Running as a service](#running-as-a-service)
- [Using a remote agent from any ACP tool](#using-a-remote-agent-from-any-acp-tool)
- [Writing a client](#writing-a-client)
- [Security](#security)

## Install

acp-gangway is a single static binary for Linux and macOS. Build it with Go 1.27.3 or later:

```bash
git clone https://github.com/bryanrossuk/acp-gangway.git
cd acp-gangway
go build -o bin/acp-gangway ./cmd/acp-gangway
```

Copy `bin/acp-gangway` somewhere on your `PATH`, such as `~/.local/bin/`. To build for a Linux machine from elsewhere:

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bin/acp-gangway-linux-amd64 ./cmd/acp-gangway
```

Use `GOARCH=arm64` for ARM machines. If you don't have Go, see [CONTRIBUTING.md](CONTRIBUTING.md) for a script that fetches a pinned toolchain into the repository.

## Quick start

On the machine where the agent runs:

```bash
acp-gangway serve -- hermes acp
```

This runs the relay on port 7443 with one agent, named after the command (`hermes`; use `--name` to choose another). On first run it creates `~/.config/acp-gangway/` and generates a self-signed certificate there.

In a second terminal, ask for a pairing link:

```bash
acp-gangway pair
```

It prints:

- the command to run on the client: `acp-gangway connect acp-gangway://…`;
- the link on its own, for apps that pair by themselves;
- the one-time code, and the certificate's fingerprint.

Add `--qr` to show the link as a QR code too. The link works once and expires after 5 minutes. `pair` waits until a client has used it, then reports the new pairing.

The host in the link is this machine's main IP address. If clients should use another name or address, pass `--host` (or set `public_host` in the config). If the relay isn't running, `pair` briefly serves the pairing itself on the relay's port, so you can pair before starting the relay.

A **pairing** is one client with one agent. To use another agent, or the same agent from another device, pair again: a laptop and a phone using the same agent have a pairing each.

## Several agents

To run more than one agent, write a config:

```bash
acp-gangway init       # writes ~/.config/acp-gangway/config.toml and a certificate
$EDITOR ~/.config/acp-gangway/config.toml
acp-gangway serve
```

`init` adds a `hermes` agent if `hermes` is on your `PATH`. Each agent is an `[agents.<name>]` block with a `command` and an optional `cwd` and `env`:

```toml
[agents.hermes-home]
command = ["hermes", "acp"]
cwd = "~"

[agents.claude]
command = ["npx", "--yes", "@agentclientprotocol/claude-agent-acp@0.97.0"]
cwd = "~/code"
```

`command` is an argument list and is never run through a shell. Each connection gets its own agent process, which is stopped when the connection closes. [example.config.toml](example.config.toml) lists every setting.

With more than one agent, say which one a pairing is for:

```bash
acp-gangway pair --agent hermes-home
```

The agent's name is what clients see, and what the client saves it as, so choose names you'll recognise from the other end.

### Changing the config

Apply edits without a restart:

```bash
acp-gangway reload    # or: kill -HUP the relay, or systemctl --user reload acp-gangway
```

- Added agents can be paired straight away.
- Changed agents use their new settings from their next connection.
- Removed agents refuse new connections.
- Connections that are already open keep the agent they have.

The relay then logs the agents available. If the new config has an error, the relay keeps the old one and says why. Changes to `listen`, `name`, `public_host`, `max_message_bytes` or `[tls]` need a restart, and `reload` tells you so.

An agent's name is its identity. If you rename or remove an agent, its pairings show as "not configured" and are refused. If you reuse a name for a different agent, the existing pairings reach the new one.

## Managing pairings

```bash
acp-gangway pairings                  # ID, agent, from, paired, last seen
acp-gangway pairings --from macbook   # filter by the client's label (or --agent NAME)
acp-gangway revoke 7k2q               # revoke one pairing and drop its open connections
```

Each pairing gets a short ID from the relay. The "from" column is a label the client sends about itself, usually its host name. It's there to help you recognise the client, and doesn't need to be unique.

Revoking removes one pairing. If a device is lost, list its pairings with `pairings --from <label>` and revoke each one.

These commands, and `pair` and `reload`, talk to the running relay over a local socket, so run them as the same user as the relay. If the relay isn't running, `pairings` and `revoke` edit the pairings file directly.

## TLS

Set in the `[tls]` section of the config:

- `mode = "self-signed"` (the default) generates `server.key` and `server.crt` once. Clients trust the server by pinning the certificate's fingerprint from the pairing link. If you delete these files, a new certificate is generated, and every client has to pair again.
- To use your own certificate, set `cert` and `key` to its files. Pairing pins whichever certificate is served.
- `mode = "off"` serves plain HTTP and WebSocket. Only use this behind your own TLS proxy.

## Running as a service

On Linux, [contrib/systemd/acp-gangway.service](contrib/systemd/acp-gangway.service) is a sample systemd **user** unit. It runs the relay as you, so agents use your own setup and credentials:

```bash
mkdir -p ~/.config/systemd/user
cp contrib/systemd/acp-gangway.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now acp-gangway
```

Edit the unit's `Environment=PATH=…` line first, so it includes the folders your agents are installed in.

User services stop when you log out, unless lingering is enabled for your account (this needs sudo once):

```bash
sudo loginctl enable-linger "$USER"
```

To follow the logs:

```bash
journalctl --user -u acp-gangway -f
```

After editing the config, `systemctl --user reload acp-gangway` applies it without dropping connections.

## Using a remote agent from any ACP tool

Many tools (editors, CLIs) can only start an agent as a local command that speaks ACP on stdin and stdout. For those, acp-gangway acts as the local command.

On the client machine, run the `connect` command that `pair` printed:

```bash
acp-gangway connect acp-gangway://192.168.1.50:7443/hermes-home/ABCDE-12345/YKP8gM2NCHvIFo9lcCadxQ
```

The agent is saved under its name on the relay (here `hermes-home`). If you already have an agent with that name from another relay, the new one is saved as `hermes-home-2`. Use `--as NAME` to choose a name yourself, and `--from LABEL` to change how this machine appears in the relay's `pairings` list.

Then give your tool this as its agent command:

```bash
acp-gangway bridge hermes-home
```

To the tool, it looks like a local agent: ACP on stdin and stdout, with errors on stderr. If you only have one agent saved, `acp-gangway bridge` on its own is enough.

ACP tools tell the agent which folder to work in, and a local tool will usually send a path on your machine, which may not exist on the relay's machine. `connect` prints the agent's folder there ("Agent folder"); if your tool lets you set the working folder, use that path.

`bridge` exits when stdin closes, after passing on any replies still arriving (`--linger`, 2 seconds by default). It also exits if the relay closes the connection or revokes the pairing. It doesn't reconnect by itself, because a new connection means a new agent process on the relay. Agents that support ACP's `session/load` can pick up the conversation again when the tool restarts it.

To list or remove saved agents:

```bash
acp-gangway servers                       # saved agents
acp-gangway servers remove hermes-home    # unpair on the relay and forget the token
```

Pairing again with the same agent replaces the saved entry and unpairs the old one. Saved agents and their tokens are kept in `~/.config/acp-gangway/servers.json`, readable only by you. Treat that file like an SSH key.

## Writing a client

A client only needs HTTPS and WebSocket:

1. **Parse the link** `acp-gangway://HOST:PORT/AGENT/CODE/FINGERPRINT`. The port defaults to 7443. `FINGERPRINT` is the first 16 bytes of the SHA-256 of the certificate's DER encoding, in base64url without padding, or `tls-off` when the relay has TLS off.
2. **Pair.** `POST https://HOST:PORT/pair` with `{"code":"CODE","from":"<a label for this client>"}`. Accept the TLS certificate only if its fingerprint matches, and skip hostname and CA checks: the pin is the trust. The reply is `{"server":"<relay name>","agent":"AGENT","pairing":"<ID>","token":"<token>","cwd":"<folder>"}`. Check that `agent` matches the link. `cwd` is the absolute path of the folder the agent runs in on the relay's machine. ACP's `session/new` and `session/load` need a `cwd`, and a client can't know the other machine's paths, so send this one. A `403` or `404` means the code was refused, and a `429` that there were too many failed attempts.
3. **Store** the token, the fingerprint, the agent and its `cwd` somewhere safe, and pin the fingerprint on every later connection.
4. **Connect.** Open a WebSocket to `wss://HOST:PORT/acp/AGENT` with `Authorization: Bearer <token>`. Browsers can't set that header, so they can instead offer the two subprotocols `acp` and `bearer.<token>`. Send one JSON-RPC message per text frame, and expect one per frame back.
   - `401`: the pairing has been revoked.
   - `403`: the token is for another agent.
   - `404`: the agent is no longer configured.
   - A revoked pairing's open connection closes with status `1008` and the reason `pairing revoked`.
5. **Unpair** when the user removes the agent: `DELETE https://HOST:PORT/pair` with the same `Authorization` header (`204`), so the relay doesn't keep an unused token.

[`internal/client`](internal/client/client.go) is a reference implementation in Go. [DESIGN.md](DESIGN.md) has the details.

## Security

- The relay runs agents as its own user, and anyone holding a pairing's token can use that agent with that user's access. Run the relay as a user whose access you're happy to share, and treat tokens like SSH keys.
- Pinning the fingerprint from the pairing link protects the first connection, as long as the link reaches the client over a channel you trust, such as your own terminal or a QR code on your own screen.
- Pairing codes are short-lived, single-use, kept only in memory and rate-limited. Tokens are random and stored on the relay only as hashes.

To report a vulnerability, please contact the maintainer privately rather than opening a public issue.

## Licence

[Apache-2.0](LICENSE). `acp-gangway about` lists the third-party code built into the binary, and `acp-gangway about --licences` prints its copyright notices and licences.
