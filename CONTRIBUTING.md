# Contributing to acp-gangway

Thanks for your interest. Bug reports, fixes and improvements are welcome. Please read [DESIGN.md](DESIGN.md) first: it explains how the relay works, and what it deliberately doesn't do.

## Setting up

You need Go 1.27.3 or later:

```bash
go build -o bin/acp-gangway ./cmd/acp-gangway
go test -race ./...
```

If you'd rather not install Go system-wide, `scripts/bootstrap-go.sh` downloads a pinned toolchain into `.cache/go` (git-ignored) and checks its SHA-256. `scripts/go` then runs it with a project-local module cache and build cache, so nothing outside the repository changes:

```bash
scripts/bootstrap-go.sh                                # macOS on Apple silicon
scripts/bootstrap-go.sh 1.27.3 <sha256 from go.dev/dl>  # any other platform
scripts/go test -race ./...
```

## Tests

- **Run the whole suite with the race detector** before sending a change: `go test -race ./...`. It takes a few seconds.
- **The tests bind ports on 127.0.0.1 and create Unix sockets** in temporary folders. A sandbox that blocks either will make them fail.
- **No real agent is needed.** `internal/testagent` is a scripted stdio agent that the test binary runs as a child process. It covers real pipes, multi-turn conversations, agents that ignore SIGTERM or stop reading stdin, and process-group clean-up. If a change needs new agent behaviour, add a mode to it.
- **Testing a real agent is opt-in.** Set `ACP_GANGWAY_REAL_AGENT` to the agent's command as a JSON array. The test pairs with the agent through the relay and checks `initialize` and `session/new`:

  ```bash
  ACP_GANGWAY_REAL_AGENT='["npx","--yes","@agentclientprotocol/claude-agent-acp@0.97.0"]' \
    go test -run TestRealAgent -v ./internal/cli/
  ```

- **The tests never use real secrets.** They generate throwaway tokens and certificates at run time, in temporary folders.

Where it's practical, write the test first. For a bug fix, add a test that fails without the fix.

## Principles

These shape most review comments, so it helps to know them up front.

- **The relay never parses ACP.** It copies frames to lines and back, with the few transport-level checks listed in DESIGN.md. Anything that needs ACP knowledge belongs to the agent or the client.
- **The relay is agent-agnostic.** It treats every agent as "a command that speaks ACP on stdio". Please don't add behaviour for one particular agent.
- **Security over convenience.** Pairing stays closed unless someone asked for it. Tokens are stored only as hashes. Refusals give nothing away to the client, while the relay's log gives the real reason. Tokens and codes are never logged.
- **Output is for people first.** Commands print readable output in a terminal and plain, stable output otherwise. An error says what went wrong and what to do about it.
- **The standard library comes first.** acp-gangway has three dependencies, each because the standard library has no equivalent:
  - `github.com/coder/websocket`, for the WebSocket server and client;
  - `github.com/BurntSushi/toml`, for the config;
  - `rsc.io/qr`, for the pairing QR code.

  Please discuss a new dependency in an issue before adding it. A new module also needs its licence file copied into `internal/about/notices/` and listed in `internal/about/about.go`, so `acp-gangway about --licences` carries its notice; a test checks this.
- **Pin exact versions** of the toolchain, modules and anything named in docs or examples, with no version ranges or `latest`.
- **Keep files private.** Anything holding a token or key is written atomically with mode 0600, in a 0700 folder.

## Sending a change

1. For anything bigger than a small fix, open an issue first, so we can agree on the approach.
2. Work on a branch, and keep each pull request to one change.
3. Run `gofmt`, `go vet ./...` and `go test -race ./...`.
4. If the change affects behaviour, update the [README](README.md) (for users) or [DESIGN.md](DESIGN.md) (for how it works).
5. In the pull request, say what you changed, why, and how you checked it, including anything you couldn't test, such as a platform you don't have.

Documentation and messages are written in British English.

## Reporting security issues

Please don't open a public issue for a vulnerability. Contact the maintainer privately, with steps to reproduce if you can.

## Licence

acp-gangway is licensed under [Apache-2.0](LICENSE). By contributing, you agree that your contributions are licensed under the same terms.
