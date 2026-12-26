package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bryanrossuk/acp-gangway/internal/client"
	"github.com/bryanrossuk/acp-gangway/internal/testagent"
	"github.com/bryanrossuk/acp-gangway/internal/tlsx"
	"github.com/coder/websocket"
)

func TestMain(m *testing.M) {
	testagent.RunIfRequested()
	os.Exit(m.Run())
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// home gives the test its own config folder and admin socket.
func home(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ACP_GANGWAY_HOME", dir)
	t.Setenv("XDG_RUNTIME_DIR", "")
	// macOS caps socket paths at 104 bytes and $TMPDIR can be long.
	base := os.TempDir()
	if len(base) > 40 {
		base = "/tmp"
	}
	sockDir, err := os.MkdirTemp(base, "agw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	t.Setenv("ACP_GANGWAY_SOCKET", filepath.Join(sockDir, "admin.sock"))
	return dir
}

func run(t *testing.T, args ...string) (string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Run(context.Background(), args, IO{Stdout: &out, Stderr: &errb})
	return out.String() + errb.String(), code
}

type relayProc struct {
	addr string
	logs *syncBuf
	stop func() int
}

func startServe(t *testing.T, args ...string) *relayProc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	logs := &syncBuf{}
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, append([]string{"serve", "--listen", "127.0.0.1:0"}, args...), IO{Stdout: logs, Stderr: logs, Ready: func(a string) { ready <- a }})
	}()
	r := &relayProc{logs: logs}
	select {
	case r.addr = <-ready:
	case code := <-done:
		cancel()
		t.Fatalf("serve exited with %d:\n%s", code, logs)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatalf("serve didn't start:\n%s", logs)
	}
	var once sync.Once
	exit := -1
	r.stop = func() int {
		once.Do(func() {
			cancel()
			select {
			case exit = <-done:
			case <-time.After(15 * time.Second):
				t.Errorf("serve didn't stop:\n%s", logs)
			}
		})
		return exit
	}
	t.Cleanup(func() { r.stop() })
	return r
}

func writeConfig(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	argv, env := testagent.Command()
	env["TESTAGENT_GRANDCHILD"] = "1"
	q := func(ss []string) string {
		b, _ := json.Marshal(ss)
		return string(b)
	}
	var envs []string
	for k, v := range env {
		envs = append(envs, fmt.Sprintf("%s = %q", k, v))
	}
	cfg := fmt.Sprintf(`
public_host = "127.0.0.1"
name = "testrelay"

[agents.fake]
command = %s
cwd = %q
env = { %s }

[agents.other]
command = ["/bin/cat"]
`, q(argv), filepath.Join(dir, "work"), strings.Join(envs, ", "))
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

var linkRE = regexp.MustCompile(`acp-gangway://\S+`)

// pairLink asks the running relay for a code for agent (none: the default)
// without waiting for it to be redeemed (the test redeems it itself).
func pairLink(t *testing.T, agent string, extra ...string) string {
	t.Helper()
	args := []string{"pair", "--no-wait"}
	if agent != "" {
		args = append(args, "--agent", agent)
	}
	out, code := run(t, append(args, extra...)...)
	if code != 0 {
		t.Fatalf("pair failed (%d): %s", code, out)
	}
	// Plain output (not a terminal): the link comes first, on its own line.
	link := linkRE.FindString(out)
	if link == "" || !strings.HasPrefix(out, link+"\n") || strings.Contains(out, "█") {
		t.Fatalf("plain pair output should start with the link and have no QR code:\n%s", out)
	}
	return link
}

func wsSend(t *testing.T, c *websocket.Conn, s string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, []byte(s)); err != nil {
		t.Fatal(err)
	}
}

func wsRecv(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, data, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("frame %q: %v", data, err)
	}
	return m
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitGone(t *testing.T, pids ...int) {
	t.Helper()
	for _, id := range pids {
		waitFor(t, fmt.Sprintf("process %d to stop", id), func() bool { return syscall.Kill(id, 0) != nil })
	}
}

// startAgent dials and initialises, returning the connection and the
// agent's pid and grandchild pid.
func startAgent(t *testing.T, p client.Paired) (*websocket.Conn, int, int) {
	t.Helper()
	c, _, err := p.Dial(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	wsSend(t, c, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	md := wsRecv(t, c)["result"].(map[string]any)["_meta"].(map[string]any)
	return c, int(md["pid"].(float64)), int(md["grandchildPid"].(float64))
}

func closedWith(t *testing.T, c *websocket.Conn, code websocket.StatusCode, reason string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != code || ce.Reason != reason {
		t.Fatalf("want close %d %q, got %v", code, reason, err)
	}
}

func TestEndToEnd(t *testing.T) {
	dir := home(t)
	writeConfig(t, dir)
	r := startServe(t)
	ctx := context.Background()

	// Files and modes.
	if got := mode(t, os.Getenv("ACP_GANGWAY_SOCKET")); got != 0o600 {
		t.Errorf("admin socket mode %v", got)
	}
	for path, want := range map[string]os.FileMode{
		dir:           0o700,
		"config.toml": 0o600, // tightened from 0644
		"server.key":  0o600,
		"server.crt":  0o644,
	} {
		if path != dir {
			path = filepath.Join(dir, path)
		}
		if got := mode(t, path); got != want {
			t.Errorf("%s: mode %v, want %v", path, got, want)
		}
	}

	// pair needs to know the agent (there are two), and it must exist.
	if out, code := run(t, "pair", "--no-wait"); code == 0 || !strings.Contains(out, "--agent is required") || !strings.Contains(out, "fake, other") {
		t.Fatalf("pair without --agent (%d): %s", code, out)
	}
	if out, code := run(t, "pair", "--no-wait", "--agent", "nope"); code == 0 || !strings.Contains(out, `no agent called "nope"`) {
		t.Fatalf("pair with an unknown agent (%d): %s", code, out)
	}

	link := pairLink(t, "fake")
	cert, _, err := tlsx.Load(filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key"))
	if err != nil {
		t.Fatal(err)
	}
	fp := tlsx.ShortFingerprint(cert.Certificate[0])
	if !regexp.MustCompile(`^acp-gangway://127\.0\.0\.1:\d+/fake/[0-9A-Z]{5}-[0-9A-Z]{5}/` + regexp.QuoteMeta(fp) + `$`).MatchString(link) {
		t.Fatalf("link %s should be host:port/AGENT/CODE/FINGERPRINT", link)
	}
	p, err := client.Pair(ctx, link, "Sam's MacBook")
	if err != nil {
		t.Fatal(err)
	}
	if p.Agent != "fake" || p.Server != "testrelay" || len(p.Pairing) != 4 {
		t.Fatalf("pair result %+v", p)
	}
	// The pairing reply says where the agent runs, for session/new's cwd.
	if p.Cwd != filepath.Join(dir, "work") {
		t.Fatalf("pair cwd %q, want the agent's cwd", p.Cwd)
	}
	if mode(t, filepath.Join(dir, "pairings.json")) != 0o600 {
		t.Fatal("pairings.json should be 0600")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "pairings.json")); bytes.Contains(data, []byte(p.Token)) {
		t.Fatal("pairings.json contains the raw token")
	}

	// Codes are single-use. With no code pending, /pair isn't even there.
	if _, err := client.Pair(ctx, link, "x"); !errors.Is(err, client.ErrCodeRefused) {
		t.Fatalf("second use of a code: %v", err)
	}
	// A wrong code, while one is pending: the log says why, the client doesn't.
	pending := pairLink(t, "other")
	parts := strings.Split(pending, "/") // acp-gangway: "" host:port AGENT CODE FP
	parts[4] = "AAAAA-AAAAA"
	wrong := strings.Join(parts, "/")
	if _, err := client.Pair(ctx, wrong, "x"); !errors.Is(err, client.ErrCodeRefused) {
		t.Fatalf("wrong code: %v", err)
	}
	if !strings.Contains(r.logs.String(), "pairing code is unknown") {
		t.Fatalf("the relay log should give the real reason:\n%s", r.logs)
	}
	// A wrong pin is refused before anything is sent.
	bad := strings.Replace(pending, "/"+fp, "/AAAAAAAAAAAAAAAAAAAAAA", 1)
	if _, err := client.Pair(ctx, bad, "x"); err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Fatalf("wrong pin: %v", err)
	}
	// The same client pairs with the other agent: a second pairing.
	p2, err := client.Pair(ctx, pending, "Sam's MacBook")
	if err != nil || p2.Agent != "other" || p2.Pairing == p.Pairing {
		t.Fatalf("second pairing %+v %v", p2, err)
	}
	// With no cwd set, the agent runs in the relay's own folder.
	if wd, _ := os.Getwd(); p2.Cwd != wd {
		t.Fatalf("pair cwd %q for an agent without cwd, want %q", p2.Cwd, wd)
	}

	// Unauthenticated, wrong-agent and unknown-agent requests.
	anon := client.Paired{BaseURL: p.BaseURL, Fingerprint: p.Fingerprint, Token: "agw_nope", Agent: "fake"}
	if _, resp, err := anon.Dial(ctx, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous dial: %v", err)
	}
	if _, resp, err := p.DialAgent(ctx, "other", nil); err == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a pairing for fake reached other: %v", err)
	}
	if _, resp, err := p.DialAgent(ctx, "missing", nil); err == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unknown agent: %v", err)
	}
	pinned := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsx.PinnedConfig(fp)}}
	req, _ := http.NewRequest("GET", "https://"+r.addr+"/acp", nil)
	req.Header.Set("Authorization", "Bearer "+p.Token)
	if resp, err := pinned.Do(req); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /acp should be gone: %v %v", resp, err)
	}

	// Bridge a session through the header and the subprotocol paths.
	for _, sub := range []bool{false, true} {
		c, resp, err := p.Dial(ctx, &client.DialOptions{UseSubprotocol: sub})
		if err != nil {
			t.Fatalf("dial (subprotocol=%v): %v", sub, err)
		}
		if c.Subprotocol() != "acp" || resp.Header.Get("Acp-Connection-Id") == "" {
			t.Fatalf("subprotocol %q, connection id %q", c.Subprotocol(), resp.Header.Get("Acp-Connection-Id"))
		}
		wsSend(t, c, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
		if md := wsRecv(t, c)["result"].(map[string]any)["_meta"].(map[string]any); md["stdinIsPipe"] != true {
			t.Fatalf("stdin should be a pipe: %v", md)
		}
		wsSend(t, c, `{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"s1","prompt":"hi"}}`)
		wsRecv(t, c)
		if res := wsRecv(t, c); res["id"] != float64(2) {
			t.Fatalf("prompt result %v", res)
		}
		c.Close(websocket.StatusNormalClosure, "")
	}

	// pairings lists both, with IDs, agents, labels and last-seen times;
	// --agent and --from filter them.
	out, code := run(t, "pairings")
	if code != 0 || !strings.Contains(out, p.Pairing+"  ") || !strings.Contains(out, p2.Pairing+"  ") || !strings.Contains(out, "Sam's MacBook") {
		t.Fatalf("pairings (%d):\n%s", code, out)
	}
	if out, _ := run(t, "pairings", "--agent", "other"); strings.Contains(out, p.Pairing) || !strings.Contains(out, p2.Pairing) {
		t.Fatalf("pairings --agent other:\n%s", out)
	}
	if out, _ := run(t, "pairings", "--from", "macbook"); !strings.Contains(out, p.Pairing) {
		t.Fatalf("pairings --from:\n%s", out)
	}
	if out, _ := run(t, "pairings", "--from", "phone"); !strings.Contains(out, "No pairings match") {
		t.Fatalf("pairings --from phone:\n%s", out)
	}

	// Revoking is one pairing: it drops that pairing's live connection with
	// 1008 and stops its agent, and leaves the other pairing alone.
	c, pid, gpid := startAgent(t, p)
	if out, code := run(t, "revoke", p.Pairing); code != 0 || !strings.Contains(out, "Revoked "+p.Pairing+" (fake from Sam's MacBook)") {
		t.Fatalf("revoke (%d): %s", code, out)
	}
	closedWith(t, c, websocket.StatusPolicyViolation, "pairing revoked")
	waitGone(t, pid, gpid)
	if _, resp, err := p.Dial(ctx, nil); err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked token still works: %v", err)
	}
	if out, code := run(t, "revoke", p.Pairing); code == 0 || !strings.Contains(out, "no pairing with the ID") {
		t.Fatalf("revoke twice (%d): %s", code, out)
	}
	if c, _, err := p2.Dial(ctx, nil); err != nil {
		t.Fatalf("revoking one pairing affected another: %v", err)
	} else {
		c.Close(websocket.StatusNormalClosure, "")
	}

	// A client can unpair itself; its live connection goes too.
	p3, err := client.Pair(ctx, pairLink(t, "fake"), "phone")
	if err != nil {
		t.Fatal(err)
	}
	c, pid, _ = startAgent(t, p3)
	if err := p3.Unpair(ctx); err != nil {
		t.Fatal(err)
	}
	closedWith(t, c, websocket.StatusPolicyViolation, "pairing revoked")
	waitGone(t, pid)
	if err := p3.Unpair(ctx); !errors.Is(err, client.ErrNotPaired) {
		t.Fatalf("unpair twice: %v", err)
	}
	if !strings.Contains(r.logs.String(), "client unpaired itself") {
		t.Fatalf("unpair should be logged:\n%s", r.logs)
	}

	// Reload: add an agent, change one and remove one, without dropping a
	// live connection.
	p4, err := client.Pair(ctx, pairLink(t, "fake"), "desktop")
	if err != nil {
		t.Fatal(err)
	}
	live, livePid, _ := startAgent(t, p4)
	cfg, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	next := strings.Replace(string(cfg), "[agents.other]\ncommand = [\"/bin/cat\"]\n", "[agents.third]\ncommand = [\"/bin/cat\"]\n", 1)
	next = strings.Replace(next, `TESTAGENT_GRANDCHILD = "1"`, `TESTAGENT_GRANDCHILD = "1", EXTRA = "x"`, 1)
	if next == string(cfg) || !strings.Contains(next, "EXTRA") {
		t.Fatalf("test config edit didn't apply:\n%s", cfg)
	}
	os.WriteFile(filepath.Join(dir, "config.toml"), []byte(next), 0o600)
	out, code = run(t, "reload")
	if code != 0 || !strings.Contains(out, "added: third") || !strings.Contains(out, "changed: fake") || !strings.Contains(out, "removed: other") || !strings.Contains(out, "agents: fake, third") {
		t.Fatalf("reload (%d): %s", code, out)
	}
	wsSend(t, live, `{"jsonrpc":"2.0","id":9,"method":"session/new","params":{}}`)
	if res := wsRecv(t, live); res["id"] != float64(9) {
		t.Fatalf("live connection after reload: %v", res)
	}
	if syscall.Kill(livePid, 0) != nil {
		t.Fatal("reload stopped a live agent")
	}
	live.Close(websocket.StatusNormalClosure, "")
	// The removed agent's pairing stays listed but can't connect.
	if out, _ := run(t, "pairings"); !strings.Contains(out, "other (not configured)") {
		t.Fatalf("pairings after removing other:\n%s", out)
	}
	if _, resp, err := p2.Dial(ctx, nil); err == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("dial to a removed agent: %v", err)
	}
	if _, err := client.Pair(ctx, pairLink(t, "third"), "x"); err != nil {
		t.Fatalf("pairing with an added agent: %v", err)
	}
	// A bad config is refused and the old one kept.
	os.WriteFile(filepath.Join(dir, "config.toml"), []byte("nonsense = ["), 0o600)
	if out, code := run(t, "reload"); code == 0 || !strings.Contains(out, "kept its old config") {
		t.Fatalf("bad reload (%d): %s", code, out)
	}
	// SIGHUP reloads too.
	os.WriteFile(filepath.Join(dir, "config.toml"), cfg, 0o600)
	syscall.Kill(os.Getpid(), syscall.SIGHUP)
	waitFor(t, "SIGHUP reload", func() bool { return strings.Contains(r.logs.String(), "removed=[third]") })
	waitFor(t, "agents listed after reload", func() bool { return strings.Contains(r.logs.String(), `msg="agents available" agents="fake, other"`) })

	// Tokens never reach the log.
	for _, tok := range []string{p.Token, p2.Token, p3.Token, p4.Token} {
		if strings.Contains(r.logs.String(), tok) {
			t.Fatal("token appears in the relay log")
		}
	}

	if code := r.stop(); code != 0 {
		t.Fatalf("serve exit %d:\n%s", code, r.logs)
	}
	if _, err := os.Stat(os.Getenv("ACP_GANGWAY_SOCKET")); !os.IsNotExist(err) {
		t.Fatal("admin socket left behind")
	}
	// Offline commands work on pairings.json directly; pair --no-wait and
	// reload need the relay.
	if out, code := run(t, "pairings"); code != 0 || !strings.Contains(out, p2.Pairing) {
		t.Fatalf("offline pairings (%d): %s", code, out)
	}
	if out, code := run(t, "revoke", p2.Pairing); code != 0 {
		t.Fatalf("offline revoke (%d): %s", code, out)
	}
	if out, code := run(t, "pairings"); code != 0 || strings.Contains(out, p2.Pairing) {
		t.Fatalf("after offline revoke (%d): %s", code, out)
	}
	if out, code := run(t, "pair", "--no-wait", "--agent", "fake"); code == 0 || !strings.Contains(out, "isn't running") {
		t.Fatalf("offline pair --no-wait (%d): %s", code, out)
	}
	if out, code := run(t, "reload"); code == 0 || !strings.Contains(out, "isn't running") {
		t.Fatalf("offline reload (%d): %s", code, out)
	}
}

// pairInBackground runs `pair` (which waits for the device) and returns its
// link once printed, plus a channel with its exit code and output.
func pairInBackground(t *testing.T, args ...string) (string, chan string, chan int) {
	t.Helper()
	outR, outW := io.Pipe()
	errb := &syncBuf{}
	done := make(chan int, 1)
	ready := make(chan string, 1)
	go func() {
		code := Run(context.Background(), append([]string{"pair"}, args...), IO{Stdout: outW, Stderr: errb, Ready: func(a string) { ready <- a }})
		outW.Close()
		done <- code
	}()
	rest := make(chan string, 1)
	sc := bufio.NewScanner(outR)
	if !sc.Scan() {
		t.Fatalf("pair printed nothing (stderr: %s)", errb)
	}
	link := sc.Text()
	go func() {
		var b strings.Builder
		for sc.Scan() {
			b.WriteString(sc.Text() + "\n")
		}
		rest <- b.String() + errb.String()
	}()
	return link, rest, done
}

func TestPairWaitsWithRunningRelay(t *testing.T) {
	dir := home(t)
	writeConfig(t, dir)
	startServe(t)
	link, rest, done := pairInBackground(t, "--agent", "fake")
	p, err := client.Pair(context.Background(), link, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 0 {
		t.Fatalf("pair exit %d: %s", code, <-rest)
	}
	if out := <-rest; !strings.Contains(out, "Paired "+p.Pairing+" with fake (from laptop)") {
		t.Fatalf("pair should report the pairing:\n%s", out)
	}
}

func TestPairWithoutRelay(t *testing.T) {
	dir := home(t)
	writeConfig(t, dir)
	cfg, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	os.WriteFile(filepath.Join(dir, "config.toml"), append([]byte("listen = \"127.0.0.1:0\"\n"), cfg...), 0o600)
	if out, code := run(t, "pair"); code == 0 || !strings.Contains(out, "--agent is required") {
		t.Fatalf("standalone pair without --agent (%d): %s", code, out)
	}
	link, rest, done := pairInBackground(t, "--agent", "other")
	p, err := client.Pair(context.Background(), link, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if wd, _ := os.Getwd(); p.Agent != "other" || p.Server != "testrelay" || p.Cwd != wd {
		t.Fatalf("standalone pairing result %+v", p)
	}
	if code := <-done; code != 0 {
		t.Fatalf("pair exit %d: %s", code, <-rest)
	}
	out := <-rest
	if !strings.Contains(out, "Paired "+p.Pairing+" with other") {
		t.Fatalf("pair output:\n%s", out)
	}
	// The pairing is saved, and a relay started later accepts its token.
	r := startServe(t)
	later := p
	later.BaseURL = "https://" + r.addr
	c, _, err := later.Dial(context.Background(), nil)
	if err != nil {
		t.Fatalf("token from standalone pairing should work with the relay: %v", err)
	}
	c.Close(websocket.StatusNormalClosure, "")
	if out, _ := run(t, "pairings"); !strings.Contains(out, p.Pairing) {
		t.Fatalf("pairings after standalone pairing:\n%s", out)
	}
}

func TestServeShortcutWithoutConfig(t *testing.T) {
	home(t)
	argv, env := testagent.Command()
	for k, v := range env {
		t.Setenv(k+"_FOR_CHILD", v) // keep this process from becoming the agent
	}
	// The child needs the marker; the relay passes its own environment on.
	t.Setenv("ACP_GANGWAY_TESTAGENT", "1")
	startServe(t, append([]string{"--name", "quick", "--"}, argv...)...)
	t.Setenv("ACP_GANGWAY_TESTAGENT", "")
	// With serve -- CMD there's one agent, so pair needs no --agent.
	p, err := client.Pair(context.Background(), pairLink(t, "", "--host", "127.0.0.1"), "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if p.Agent != "quick" {
		t.Fatalf("agent %q", p.Agent)
	}
}

func TestServeNeedsConfigOrCommand(t *testing.T) {
	home(t)
	if out, code := run(t, "serve"); code == 0 || !strings.Contains(out, "acp-gangway init") {
		t.Fatalf("serve with nothing (%d): %s", code, out)
	}
}

func TestInit(t *testing.T) {
	dir := home(t)
	t.Setenv("PATH", t.TempDir()) // no hermes
	out, code := run(t, "init")
	if code != 0 || !strings.Contains(out, "acp-gangway serve") {
		t.Fatalf("init (%d): %s", code, out)
	}
	if mode(t, filepath.Join(dir, "config.toml")) != 0o600 || mode(t, dir) != 0o700 || mode(t, filepath.Join(dir, "server.key")) != 0o600 {
		t.Fatal("init file modes")
	}
	if !strings.Contains(out, "fingerprint: ") || !strings.Contains(out, "server.crt") {
		t.Fatalf("init should report the certificate and its fingerprint:\n%s", out)
	}
	if _, code := run(t, "init"); code == 0 {
		t.Fatal("init overwrote an existing config")
	}
	// With hermes on the PATH, it's added.
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "hermes"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", bin)
	if out, code := run(t, "init", "--force"); code != 0 || !strings.Contains(out, "Found hermes") {
		t.Fatalf("init --force (%d): %s", code, out)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "config.toml"))
	if !strings.Contains(string(data), "\n[agents.hermes]") {
		t.Fatal("hermes agent not written")
	}
}

func TestAbout(t *testing.T) {
	out, code := run(t, "about")
	for _, want := range []string{"acp-gangway", "https://github.com/bryanrossuk/acp-gangway", "Apache-2.0", "github.com/coder/websocket", "ISC", "acp-gangway about --licences"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("about (%d) should mention %q:\n%s", code, want, out)
		}
	}
	// The full notices carry each licence's text, which is what the
	// licences ask to accompany the binary.
	for _, flag := range []string{"--licences", "--licenses"} {
		out, code := run(t, "about", flag)
		for _, want := range []string{"Copyright (c) 2013 TOML authors", "Copyright (c) 2025 Coder", "Copyright 2009 The Go Authors", "Redistributions in binary form"} {
			if code != 0 || !strings.Contains(out, want) {
				t.Fatalf("about %s (%d) should include %q", flag, code, want)
			}
		}
	}
}
