package config

import (
	"fmt"
	"strings"
)

// Starter returns the commented config that `acp-gangway init` writes. With
// withHermes it includes a working hermes agent; publicHost, if known, is
// written as the host for pairing links.
func Starter(withHermes bool, publicHost string) string {
	var b strings.Builder
	b.WriteString(`# acp-gangway configuration (see example.config.toml in the source for more).
# No secrets go here: pairing tokens are kept, hashed, in pairings.json.

# Address and port to listen on.
listen = ":7443"

# This relay's name, shown to clients (connect saves the server under it).
# Defaults to the short hostname.
# name = "my-server"

# Host name or IP that clients use to reach this machine; it goes into pairing
# links. Defaults to this machine's main IP address.
`)
	if publicHost != "" {
		fmt.Fprintf(&b, "public_host = %q   # detected; change it if clients use another address\n", publicHost)
	} else {
		b.WriteString("# public_host = \"192.168.1.50\"\n")
	}
	b.WriteString(`
[tls]
# "self-signed" (default) generates server.key/server.crt on first run and
# clients pin its fingerprint when they pair. "off" is plain HTTP/WS, only
# for use behind your own TLS proxy.
mode = "self-signed"
# cert = "/path/to/fullchain.pem"
# key  = "/path/to/privkey.pem"

# Agents: each pairing is for one agent (acp-gangway pair --agent NAME), and
# its client connects to wss://<host>:7443/acp/<name>. command is an argv
# array, never run through a shell. cwd and env are optional. After editing,
# acp-gangway reload applies changes without dropping connections.
`)
	if withHermes {
		b.WriteString(`
[agents.hermes]
command = ["hermes", "acp"]
cwd = "~"
`)
	} else {
		b.WriteString(`
# [agents.hermes]
# command = ["hermes", "acp"]
# cwd = "~"
`)
	}
	b.WriteString(`
# [agents.claude]
# command = ["npx", "--yes", "@agentclientprotocol/claude-agent-acp@0.97.0"]
# cwd = "~/code"
`)
	return b.String()
}
