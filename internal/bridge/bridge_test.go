package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bryanrossuk/acp-gangway/internal/testagent"
	"github.com/coder/websocket"
)

func TestMain(m *testing.M) {
	testagent.RunIfRequested()
	os.Exit(m.Run())
}

// logBuf collects slog output so tests can look for stderr lines.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *logBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

type harness struct {
	url  string
	logs *logBuf
}

func start(t *testing.T, extraEnv map[string]string, tweak func(*CommandBackend)) *harness {
	t.Helper()
	argv, env := testagent.Command()
	for k, v := range extraEnv {
		env[k] = v
	}
	logs := &logBuf{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	b := &CommandBackend{Agent: "fake", Argv: argv, Env: env, MaxMessage: 1 << 20, KillGrace: 500 * time.Millisecond, Log: log}
	if tweak != nil {
		tweak(b)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ws.SetReadLimit(int64(b.MaxMessage))
		stream, err := b.Open(r.Context(), "c1")
		if err != nil {
			ws.Close(websocket.StatusInternalError, err.Error())
			return
		}
		Serve(context.Background(), ws, stream, log)
	}))
	t.Cleanup(srv.Close)
	return &harness{url: "ws" + strings.TrimPrefix(srv.URL, "http"), logs: logs}
}

func dial(t *testing.T, h *harness) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, h.url, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(4 << 20)
	t.Cleanup(func() { c.CloseNow() })
	return c
}

func send(t *testing.T, c *websocket.Conn, s string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, []byte(s)); err != nil {
		t.Fatal(err)
	}
}

func recv(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	typ, data, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if typ != websocket.MessageText {
		t.Fatalf("frame type %v", typ)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("bad frame %q: %v", data, err)
	}
	return m
}

func meta(t *testing.T, c *websocket.Conn) map[string]any {
	send(t, c, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	m := recv(t, c)
	return m["result"].(map[string]any)["_meta"].(map[string]any)
}

func TestPipesAndMultiTurn(t *testing.T) {
	dir := t.TempDir()
	h := start(t, map[string]string{"TESTAGENT_FLAVOUR": "home"}, func(b *CommandBackend) { b.Dir = dir })
	c := dial(t, h)
	md := meta(t, c)
	if md["stdinIsPipe"] != true || md["stdoutIsPipe"] != true {
		t.Fatalf("agent stdio must be pipes, got %v", md)
	}
	if md["env"].(map[string]any)["TESTAGENT_FLAVOUR"] != "home" {
		t.Fatalf("env not passed: %v", md["env"])
	}
	if got, _ := md["cwd"].(string); !strings.HasSuffix(got, strings.TrimPrefix(dir, "/private")) {
		t.Fatalf("cwd = %v, want %v", got, dir)
	}
	send(t, c, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{}}`)
	if recv(t, c)["result"].(map[string]any)["sessionId"] != "s1" {
		t.Fatal("session/new")
	}
	// Several turns: Hermes over a socket stalled after the first reply.
	for i := 3; i < 6; i++ {
		send(t, c, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/prompt","params":{"sessionId":"s1","prompt":"turn %d"}}`, i, i))
		upd := recv(t, c)
		if upd["method"] != "session/update" || !strings.Contains(fmt.Sprint(upd["params"]), fmt.Sprintf("turn %d", i)) {
			t.Fatalf("turn %d update: %v", i, upd)
		}
		if res := recv(t, c); res["result"].(map[string]any)["stopReason"] != "end_turn" {
			t.Fatalf("turn %d result: %v", i, res)
		}
	}
}

func TestFrameRules(t *testing.T) {
	h := start(t, nil, nil)
	c := dial(t, h)
	// A batch gets one -32600 and isn't forwarded.
	send(t, c, ` [{"jsonrpc":"2.0","id":1,"method":"initialize"}]`)
	m := recv(t, c)
	if m["error"].(map[string]any)["code"] != float64(-32600) || m["id"] != nil {
		t.Fatalf("batch reply %v", m)
	}
	// Binary frames are ignored.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c.Write(ctx, websocket.MessageBinary, []byte(`{"jsonrpc":"2.0","id":9,"method":"session/new"}`))
	// Pretty-printed JSON with raw newlines stays one message.
	send(t, c, "{\n  \"jsonrpc\": \"2.0\",\r\n  \"id\": 7,\n  \"method\": \"session/new\"\n}")
	if m := recv(t, c); m["id"] != float64(7) {
		t.Fatalf("expected reply to id 7 only, got %v", m)
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func waitGone(t *testing.T, pid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for alive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still running after %v", pid, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDisconnectKillsAgentAndGroup(t *testing.T) {
	h := start(t, map[string]string{"TESTAGENT_GRANDCHILD": "1"}, nil)
	c := dial(t, h)
	md := meta(t, c)
	pid, gpid := int(md["pid"].(float64)), int(md["grandchildPid"].(float64))
	if gpid == 0 || !alive(pid) || !alive(gpid) {
		t.Fatalf("expected agent %d and grandchild %d running", pid, gpid)
	}
	c.Close(websocket.StatusNormalClosure, "bye")
	waitGone(t, pid, 3*time.Second)
	waitGone(t, gpid, 3*time.Second)
}

func TestSigkillAfterGrace(t *testing.T) {
	h := start(t, map[string]string{"TESTAGENT_IGNORE_TERM": "1"}, nil)
	c := dial(t, h)
	pid := int(meta(t, c)["pid"].(float64))
	c.CloseNow()
	waitGone(t, pid, 3*time.Second)
	if !strings.Contains(h.logs.String(), "ignored SIGTERM") {
		t.Fatalf("expected escalation to be logged:\n%s", h.logs)
	}
}

// A Send blocked on a full stdin pipe (an agent that stopped reading) must
// not stop Close from killing the agent: revocation and shutdown depend on it.
func TestCloseWhileSendBlocked(t *testing.T) {
	argv, env := testagent.Command()
	env["TESTAGENT_STALL"] = "1"
	b := &CommandBackend{Agent: "fake", Argv: argv, Env: env, MaxMessage: 1 << 20, KillGrace: 500 * time.Millisecond}
	stream, err := b.Open(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	sendDone := make(chan struct{})
	go func() {
		defer close(sendDone)
		msg := bytes.Repeat([]byte("x"), 8<<10)
		for stream.Send(msg) == nil {
		}
	}()
	time.Sleep(300 * time.Millisecond) // let Send fill the pipe and block
	closed := make(chan struct{})
	go func() {
		stream.Close()
		close(closed)
	}()
	for _, step := range []struct {
		name string
		ch   chan struct{}
	}{{"Close", closed}, {"Send", sendDone}} {
		select {
		case <-step.ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s is still blocked: a wedged agent deadlocks the stream", step.name)
		}
	}
}

func TestAgentExitClosesSocket(t *testing.T) {
	h := start(t, nil, nil)
	c := dial(t, h)
	send(t, c, `{"jsonrpc":"2.0","id":1,"method":"test/exit","params":{"code":3}}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Fatalf("want close 1011, got %v", err)
	}
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Reason != "agent exited" {
		t.Fatalf("reason: %v", err)
	}
}

func TestStderrIsLogged(t *testing.T) {
	h := start(t, nil, nil)
	c := dial(t, h)
	send(t, c, `{"jsonrpc":"2.0","id":1,"method":"test/stderr","params":{"text":"hello from stderr"}}`)
	recv(t, c)
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(h.logs.String(), "hello from stderr") {
		if time.Now().After(deadline) {
			t.Fatalf("stderr not logged:\n%s", h.logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(h.logs.String(), "agent=fake") || !strings.Contains(h.logs.String(), "conn=c1") {
		t.Fatal("stderr lines should be tagged with agent and connection")
	}
}

func TestMessageSizeLimits(t *testing.T) {
	h := start(t, nil, func(b *CommandBackend) { b.MaxMessage = 64 << 10 })
	c := dial(t, h)
	// Under the limit is fine, including lines longer than the read buffer.
	send(t, c, `{"jsonrpc":"2.0","id":1,"method":"test/big","params":{"size":60000}}`)
	if got := len(recv(t, c)["result"].(map[string]any)["data"].(string)); got != 60000 {
		t.Fatalf("got %d bytes", got)
	}
	// An agent message over the limit closes the connection with 1009.
	send(t, c, `{"jsonrpc":"2.0","id":2,"method":"test/big","params":{"size":70000}}`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Fatalf("want 1009, got %v", err)
	}
}
