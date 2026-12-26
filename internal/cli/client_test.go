package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bryanrossuk/acp-gangway/internal/config"
	"github.com/bryanrossuk/acp-gangway/internal/remote"
)

// bridgeProc runs `bridge` in-process with piped stdin and stdout.
type bridgeProc struct {
	in   *io.PipeWriter
	out  *bufio.Reader
	errb *syncBuf
	done chan int
}

func startBridge(t *testing.T, target string) *bridgeProc {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	b := &bridgeProc{in: inW, out: bufio.NewReader(outR), errb: &syncBuf{}, done: make(chan int, 1)}
	go func() {
		code := Run(context.Background(), []string{"bridge", target}, IO{Stdin: inR, Stdout: outW, Stderr: b.errb})
		outW.Close()
		b.done <- code
	}()
	t.Cleanup(func() { inW.Close() })
	return b
}

func (b *bridgeProc) send(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(b.in, line+"\n"); err != nil {
		t.Fatalf("stdin: %v (stderr: %s)", err, b.errb)
	}
}

func (b *bridgeProc) recv(t *testing.T) map[string]any {
	t.Helper()
	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() { l, err := b.out.ReadString('\n'); ch <- res{l, err} }()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("stdout: %v (stderr: %s)", r.err, b.errb)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(r.line), &m); err != nil {
			t.Fatalf("stdout line %q is not JSON: %v", r.line, err)
		}
		return m
	case <-time.After(10 * time.Second):
		t.Fatalf("no output (stderr: %s)", b.errb)
	}
	return nil
}

func (b *bridgeProc) wait(t *testing.T) int {
	t.Helper()
	// Drain stdout so the bridge never blocks writing.
	go io.Copy(io.Discard, b.out)
	select {
	case code := <-b.done:
		return code
	case <-time.After(15 * time.Second):
		t.Fatalf("bridge didn't exit (stderr: %s)", b.errb)
	}
	return -1
}

func TestConnectAndBridge(t *testing.T) {
	relayDir := home(t)
	writeConfig(t, relayDir)
	startServe(t)
	link := pairLink(t, "fake")

	// From here on we're the client machine, with its own config folder.
	clientDir := t.TempDir()
	t.Setenv("ACP_GANGWAY_HOME", clientDir)
	relay := func(args ...string) (string, int) {
		t.Helper()
		t.Setenv("ACP_GANGWAY_HOME", relayDir)
		defer t.Setenv("ACP_GANGWAY_HOME", clientDir)
		return run(t, args...)
	}

	out, code := run(t, "connect", "--as", "vm", "--from", "laptop", link)
	if code != 0 || !strings.Contains(out, "acp-gangway bridge vm\n") || !strings.Contains(out, "paired with fake on testrelay") {
		t.Fatalf("connect (%d): %s", code, out)
	}
	if mode(t, filepath.Join(clientDir, "servers.json")) != 0o600 {
		t.Fatal("servers.json should be 0600")
	}
	// A name clash is refused before the single-use code is spent.
	link2, _ := relay("pair", "--no-wait", "--agent", "other")
	link2 = linkRE.FindString(link2)
	if out, code := run(t, "connect", "--as", "vm", link2); code == 0 || !strings.Contains(out, "already saved") {
		t.Fatalf("clash (%d): %s", code, out)
	}
	if out, code := run(t, "connect", "--as", "vm-other", "--from", "laptop", link2); code != 0 {
		t.Fatalf("code should still be usable after the refusal (%d): %s", code, out)
	}

	out, code = run(t, "servers")
	if code != 0 || !regexp.MustCompile(`(?m)^vm +127\.0\.0\.1:\d+ +fake `).MatchString(out) || !regexp.MustCompile(`(?m)^vm-other +\S+ +other `).MatchString(out) {
		t.Fatalf("servers (%d): %s", code, out)
	}
	if out, _ := relay("pairings", "--from", "laptop"); strings.Count(out, "laptop") != 2 {
		t.Fatalf("the relay should list both pairings from laptop:\n%s", out)
	}

	// A full conversation through bridge, then a clean exit on stdin EOF.
	b := startBridge(t, "vm")
	b.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	if md := b.recv(t)["result"].(map[string]any)["_meta"].(map[string]any); md["stdinIsPipe"] != true {
		t.Fatalf("agent meta %v", md)
	}
	b.send(t, "") // blank lines are skipped
	b.send(t, `{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"s1","prompt":"over the bridge"}}`)
	if upd := b.recv(t); !strings.Contains(mustMarshal(upd), "over the bridge") {
		t.Fatalf("update %v", upd)
	}
	if res := b.recv(t); res["id"] != float64(2) {
		t.Fatalf("result %v", res)
	}
	b.in.Close()
	if code := b.wait(t); code != 0 {
		t.Fatalf("bridge exit %d: %s", code, b.errb)
	}

	// Piped use: stdin closes straight after the request, and the reply
	// still comes out before the bridge exits.
	b = startBridge(t, "vm")
	b.send(t, `{"jsonrpc":"2.0","id":5,"method":"session/new","params":{}}`)
	b.in.Close()
	if res := b.recv(t); res["id"] != float64(5) {
		t.Fatalf("piped reply %v", res)
	}
	if code := b.wait(t); code != 0 {
		t.Fatalf("piped bridge exit %d: %s", code, b.errb)
	}

	// The old SERVER/AGENT form gets a pointer to the new one; with two
	// saved, the name is needed.
	if out, code := run(t, "bridge", "vm/fake"); code == 0 || !strings.Contains(out, "not SERVER/AGENT") {
		t.Fatalf("old form (%d): %s", code, out)
	}
	if out, code := run(t, "bridge"); code == 0 || !strings.Contains(out, "say which saved agent") {
		t.Fatalf("ambiguous (%d): %s", code, out)
	}
	if out, code := run(t, "bridge", "nope"); code == 0 || !strings.Contains(out, `nothing saved called "nope"`) {
		t.Fatalf("unknown name (%d): %s", code, out)
	}

	// servers remove unpairs on the relay as well as forgetting the token.
	if out, code := run(t, "servers", "remove", "vm-other"); code != 0 || !strings.Contains(out, "Unpaired") {
		t.Fatalf("remove (%d): %s", code, out)
	}
	if out, _ := relay("pairings", "--agent", "other"); !strings.Contains(out, "No pairings match") {
		t.Fatalf("the relay should have forgotten the removed pairing:\n%s", out)
	}

	// Revocation mid-session ends the bridge with a clear message, and the
	// next attempt says the token was refused. With one entry left, the name
	// can be omitted.
	b = startBridge(t, "")
	b.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	b.recv(t)
	list, _ := relay("pairings", "--agent", "fake")
	id := regexp.MustCompile(`(?m)^([0-9a-z]{4}) `).FindStringSubmatch(list)
	if id == nil {
		t.Fatalf("no pairing ID in:\n%s", list)
	}
	if out, code := relay("revoke", id[1]); code != 0 {
		t.Fatalf("revoke: %s", out)
	}
	if code := b.wait(t); code != 1 || !strings.Contains(b.errb.String(), "pairing was revoked") {
		t.Fatalf("after revoke: exit %d, stderr %s", code, b.errb)
	}
	if out, code := run(t, "bridge", "vm"); code == 0 || !strings.Contains(out, "refused vm's token") {
		t.Fatalf("revoked token (%d): %s", code, out)
	}

	if out, code := run(t, "servers", "remove", "vm"); code != 0 || !strings.Contains(out, "already revoked") {
		t.Fatalf("remove a revoked one (%d): %s", code, out)
	}
	if out, _ := run(t, "servers"); !strings.Contains(out, "Nothing saved") {
		t.Fatalf("servers after remove: %s", out)
	}
	if data, _ := os.ReadFile(filepath.Join(clientDir, "servers.json")); bytes.Contains(data, []byte("agw_")) {
		t.Fatal("removed entry's token left in servers.json")
	}
}

func mustMarshal(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestConnectDefaultName(t *testing.T) {
	relayDir := home(t)
	writeConfig(t, relayDir)
	startServe(t)
	link := pairLink(t, "fake")
	clientDir := t.TempDir()
	t.Setenv("ACP_GANGWAY_HOME", clientDir)
	// The agent's own name on the relay, without the relay's name.
	if out, code := run(t, "connect", link); code != 0 || !strings.Contains(out, `saved as "fake"`) || !strings.Contains(out, "acp-gangway bridge fake") || !strings.Contains(out, "agent folder: "+filepath.Join(relayDir, "work")) {
		t.Fatalf("connect (%d): %s", code, out)
	}
	// The agent's folder is saved too.
	if sv, err := remote.Open(config.PathsIn(clientDir, "")).Get("fake"); err != nil || sv.Cwd != filepath.Join(relayDir, "work") {
		t.Fatalf("saved cwd %q (%v)", sv.Cwd, err)
	}
	// Pairing with the same agent again replaces the entry (not
	// fake-2), and unpairs the old pairing on the relay.
	t.Setenv("ACP_GANGWAY_HOME", relayDir)
	link = pairLink(t, "fake")
	t.Setenv("ACP_GANGWAY_HOME", clientDir)
	if out, code := run(t, "connect", link); code != 0 || !strings.Contains(out, `saved as "fake"`) {
		t.Fatalf("re-pair (%d): %s", code, out)
	}
	if out, _ := run(t, "servers"); strings.Contains(out, "fake-2") {
		t.Fatalf("re-pairing the same agent should replace it:\n%s", out)
	}
	t.Setenv("ACP_GANGWAY_HOME", relayDir)
	if out, _ := run(t, "pairings"); len(regexp.MustCompile(`(?m)^[0-9a-z]{4} `).FindAllString(out, -1)) != 1 {
		t.Fatalf("the old pairing should be gone from the relay:\n%s", out)
	}
	// Another agent gets its own entry, and one with the same name on another
	// relay isn't replaced: the new one gets a suffix.
	t.Setenv("ACP_GANGWAY_HOME", clientDir)
	paths, _ := config.DefaultPaths()
	elsewhere := remote.Server{Name: "other", URL: "https://elsewhere.invalid:7443", Fingerprint: "x", Agent: "other", Pairing: "zzzz"}
	if err := remote.Open(paths).Add(elsewhere, "agw_elsewhere", false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACP_GANGWAY_HOME", relayDir)
	link = pairLink(t, "other")
	t.Setenv("ACP_GANGWAY_HOME", clientDir)
	if out, code := run(t, "connect", link); code != 0 || !strings.Contains(out, `saved as "other-2"`) {
		t.Fatalf("second agent (%d): %s", code, out)
	}
}

func TestConnectExplainsFailures(t *testing.T) {
	home(t)
	fp := "/AAAAAAAAAAAAAAAAAAAAAA"
	cases := map[string]string{
		"acp-gangway://no-such-host.invalid:7443/a/X" + fp: "can't find",
		// Plain output joins the lines as sentences.
		"acp-gangway://127.0.0.1:1/a/X" + fp:     "nothing is accepting connections at 127.0.0.1:1. Is acp-gangway",
		"acp-gangway://127.0.0.1:7443/a/X/short": "cut short",
		"acp-gangway://127.0.0.1:7443/X" + fp:    "cut short when copying",
	}
	for link, want := range cases {
		if out, code := run(t, "connect", link); code == 0 || !strings.Contains(out, want) {
			t.Errorf("%s: want %q, got (%d) %s", link, want, code, out)
		}
	}
}
