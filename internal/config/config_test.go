package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadAgentsAndDefaults(t *testing.T) {
	c, err := Load(write(t, `
[agents.hermes-home]
command = ["hermes", "acp"]
cwd = "~"
env = { HERMES_HOME = "~/.hermes" }

[agents.claude]
command = ["npx", "x"]
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != DefaultListen || c.TLS.Mode != TLSSelfSigned || c.MaxMessageBytes != DefaultMaxMessageBytes {
		t.Fatalf("defaults not applied: %+v", c)
	}
	if got := strings.Join(c.AgentNames(), ","); got != "claude,hermes-home" {
		t.Fatalf("agents = %s", got)
	}
	if c.Agents["hermes-home"].Env["HERMES_HOME"] != "~/.hermes" {
		t.Fatalf("env not parsed: %+v", c.Agents["hermes-home"])
	}
}

func TestLoadRejects(t *testing.T) {
	cases := map[string]string{
		"unknown key":    "listn = \":1\"\n",
		"bad mode":       "[tls]\nmode = \"magic\"\n",
		"empty command":  "[agents.a]\ncommand = []\n",
		"bad name":       "[agents.\"a/b\"]\ncommand = [\"x\"]\n",
		"cert sans key":  "[tls]\ncert = \"/x\"\n",
		"le no hostname": "[tls]\nmode = \"letsencrypt\"\n",
	}
	for name, body := range cases {
		if _, err := Load(write(t, body)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestStarterParses(t *testing.T) {
	for _, withHermes := range []bool{false, true} {
		c := &Config{}
		if _, err := toml.Decode(Starter(withHermes, "10.0.0.5"), c); err != nil {
			t.Fatalf("starter(%v) does not parse: %v", withHermes, err)
		}
		c.applyDefaults()
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.Agents["hermes"]; ok != withHermes {
			t.Fatalf("starter(%v): hermes agent present = %v", withHermes, ok)
		}
	}
}

func TestPaths(t *testing.T) {
	p := PathsIn("/c", "")
	if p.Socket != "/c/admin.sock" {
		t.Fatal(p.Socket)
	}
	if p = PathsIn("/c", "/run/user/1000"); p.Socket != "/run/user/1000/acp-gangway.sock" {
		t.Fatal(p.Socket)
	}
}

func TestHostHelpers(t *testing.T) {
	if !ValidAgentName(DefaultName()) {
		t.Fatalf("default name %q", DefaultName())
	}
	if !LoopbackOnly("127.0.1.1") || !LoopbackOnly("localhost") || LoopbackOnly("10.0.0.1") {
		t.Fatal("loopback detection")
	}
	if ip := PrimaryIP(); ip == "127.0.0.1" {
		t.Fatalf("primary IP must not be loopback, got %s", ip)
	}
}
