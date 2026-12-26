// Package testagent is a scripted stdio ACP agent for tests. A test binary
// calls RunIfRequested from TestMain; Command then re-executes that binary as
// the agent, so no separate build step is needed.
//
// It understands just enough JSON-RPC to answer:
//
//	initialize      -> result with _meta {stdinIsPipe, stdoutIsPipe, pid, grandchildPid, cwd, env}
//	session/new     -> {"sessionId":"s1"}
//	session/prompt  -> a session/update notification echoing the prompt, then {"stopReason":"end_turn"}
//	test/big        -> a result whose "data" is params.size bytes long
//	test/stderr     -> writes params.text to stderr, then an empty result
//	test/exit       -> exits with params.code without replying
//
// Environment: TESTAGENT_GRANDCHILD=1 starts a long sleep child (to check
// process-group cleanup); TESTAGENT_IGNORE_TERM=1 ignores SIGTERM and
// keeps running after stdin closes; TESTAGENT_STALL=1 never reads stdin
// (an agent whose stdin pipe fills up).
package testagent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const envRun = "ACP_GANGWAY_TESTAGENT"

// RunIfRequested runs the agent and exits if this process was started by
// Command. Call it first thing in TestMain.
func RunIfRequested() {
	if os.Getenv(envRun) != "1" {
		return
	}
	os.Exit(run())
}

// Command returns the argv and extra environment that start the agent.
func Command() (argv []string, env map[string]string) {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	return []string{exe, "-test.run=^$"}, map[string]string{envRun: "1"}
}

type msg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
}

func isPipe(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeNamedPipe != 0
}

func run() int {
	if os.Getenv("TESTAGENT_IGNORE_TERM") == "1" {
		signal.Ignore(syscall.SIGTERM)
	}
	if os.Getenv("TESTAGENT_STALL") == "1" {
		time.Sleep(time.Hour) // never reads stdin; SIGTERM ends it
	}
	grandchild := 0
	if os.Getenv("TESTAGENT_GRANDCHILD") == "1" {
		c := exec.Command("sleep", "300")
		if err := c.Start(); err == nil {
			grandchild = c.Process.Pid
		}
	}
	out := bufio.NewWriter(os.Stdout)
	send := func(m msg) {
		m.JSONRPC = "2.0"
		b, _ := json.Marshal(m)
		out.Write(b)
		out.WriteByte('\n')
		out.Flush()
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 64<<20)
	for in.Scan() {
		var m msg
		if err := json.Unmarshal(in.Bytes(), &m); err != nil {
			fmt.Fprintf(os.Stderr, "testagent: bad line %q: %v\n", in.Text(), err)
			continue
		}
		var p map[string]any
		json.Unmarshal(m.Params, &p)
		switch m.Method {
		case "initialize":
			cwd, _ := os.Getwd()
			env := map[string]string{}
			for _, kv := range os.Environ() {
				if strings.HasPrefix(kv, "TESTAGENT_") {
					k, v, _ := strings.Cut(kv, "=")
					env[k] = v
				}
			}
			send(msg{ID: m.ID, Result: map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{},
				"_meta": map[string]any{
					"stdinIsPipe":   isPipe(os.Stdin),
					"stdoutIsPipe":  isPipe(os.Stdout),
					"pid":           os.Getpid(),
					"grandchildPid": grandchild,
					"cwd":           cwd,
					"env":           env,
				},
			}})
		case "session/new":
			send(msg{ID: m.ID, Result: map[string]any{"sessionId": "s1"}})
		case "session/prompt":
			send(msg{Method: "session/update", Params: mustJSON(map[string]any{
				"sessionId": "s1",
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": fmt.Sprint("echo: ", p["prompt"])},
				},
			})})
			send(msg{ID: m.ID, Result: map[string]any{"stopReason": "end_turn"}})
		case "test/big":
			n, _ := p["size"].(float64)
			send(msg{ID: m.ID, Result: map[string]any{"data": strings.Repeat("x", int(n))}})
		case "test/stderr":
			fmt.Fprintln(os.Stderr, p["text"])
			send(msg{ID: m.ID, Result: map[string]any{}})
		case "test/exit":
			code, _ := p["code"].(float64)
			return int(code)
		default:
			if len(m.ID) > 0 {
				b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
				out.Write(append(b, '\n'))
				out.Flush()
			}
		}
	}
	if os.Getenv("TESTAGENT_IGNORE_TERM") == "1" {
		for { // a stubborn agent: only SIGKILL ends it
			time.Sleep(time.Hour)
		}
	}
	return 0
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
