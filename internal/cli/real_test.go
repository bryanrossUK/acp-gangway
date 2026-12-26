package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bryanrossuk/acp-gangway/internal/client"
	"github.com/coder/websocket"
)

// TestRealAgent bridges a real ACP agent through serve and pairing. It only
// runs when ACP_GANGWAY_REAL_AGENT holds the agent's argv as a JSON array, e.g.
//
//	ACP_GANGWAY_REAL_AGENT='["node","/path/claude-agent-acp/dist/index.js"]' \
//	  scripts/go test -run TestRealAgent -v ./internal/cli/
//
// It checks initialize (which needs no agent login) and then tries
// session/new, reporting rather than failing if the agent wants a login.
func TestRealAgent(t *testing.T) {
	spec := os.Getenv("ACP_GANGWAY_REAL_AGENT")
	if spec == "" {
		t.Skip("set ACP_GANGWAY_REAL_AGENT to a JSON argv to run")
	}
	var argv []string
	if err := json.Unmarshal([]byte(spec), &argv); err != nil || len(argv) == 0 {
		t.Fatalf("ACP_GANGWAY_REAL_AGENT must be a JSON array: %v", err)
	}
	dir := home(t)
	b, _ := json.Marshal(argv)
	cfg := fmt.Sprintf("public_host = \"127.0.0.1\"\n\n[agents.real]\ncommand = %s\ncwd = %q\n", b, t.TempDir())
	os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600)
	startServe(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p, err := client.Pair(ctx, pairLink(t, "real"), "real-agent-test")
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := p.Dial(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	c.SetReadLimit(16 << 20)

	call := func(id int, method, params string) map[string]any {
		t.Helper()
		if err := c.Write(ctx, websocket.MessageText, fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, id, method, params)); err != nil {
			t.Fatal(err)
		}
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("%s: %v", method, err)
			}
			var m map[string]any
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatalf("non-JSON frame from agent: %q", data)
			}
			if m["id"] == float64(id) {
				return m
			}
			t.Logf("%s: other message: %.200s", method, data)
		}
	}

	init := call(1, "initialize", `{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":false,"writeTextFile":false},"terminal":false}}`)
	res, ok := init["result"].(map[string]any)
	if !ok {
		t.Fatalf("initialize failed: %v", init)
	}
	if res["protocolVersion"] == nil || res["agentCapabilities"] == nil {
		t.Fatalf("initialize result lacks protocolVersion/agentCapabilities: %v", res)
	}
	info, _ := json.Marshal(res["agentInfo"])
	t.Logf("initialize OK: protocolVersion=%v agentInfo=%s", res["protocolVersion"], info)

	sess := call(2, "session/new", `{"cwd":"/tmp","mcpServers":[]}`)
	if r, ok := sess["result"].(map[string]any); ok {
		t.Logf("session/new OK: sessionId=%v", r["sessionId"])
	} else {
		e, _ := json.Marshal(sess["error"])
		t.Logf("session/new returned an error (likely needs agent login): %s", e)
	}
}
