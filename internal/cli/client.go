package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/bryanrossuk/acp-gangway/internal/bridge"
	"github.com/bryanrossuk/acp-gangway/internal/client"
	"github.com/bryanrossuk/acp-gangway/internal/config"
	"github.com/bryanrossuk/acp-gangway/internal/remote"
	"github.com/bryanrossuk/acp-gangway/internal/server"
	"github.com/bryanrossuk/acp-gangway/internal/tlsx"
	"github.com/bryanrossuk/acp-gangway/internal/ui"
	"github.com/coder/websocket"
)

func cmdConnect(ctx context.Context, args []string, io IO) error {
	fs := newFlags("connect", io)
	as := fs.String("as", "", "name to save this agent under (default: the agent's name on the relay)")
	from := fs.String("from", config.ShortHostname(), "how this machine is labelled in the relay's list of pairings")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("usage: acp-gangway connect acp-gangway://host:port/AGENT/CODE/FINGERPRINT [--as NAME]\nRun acp-gangway pair --agent NAME on the relay to get the link.")
	}
	link := fs.Arg(0)
	l, err := server.ParseLink(link)
	if err != nil {
		return err
	}
	out := ui.New(io.Stdout)
	paths, err := config.DefaultPaths()
	if err != nil {
		return err
	}
	if err := paths.EnsureDir(); err != nil {
		return err
	}
	store := remote.Open(paths)
	if _, err := store.List(); err != nil {
		return err // an unreadable or old servers.json: say so before the code is spent
	}
	// With --as, refuse a clash before the single-use code is spent.
	if *as != "" {
		if !config.ValidAgentName(*as) {
			return fmt.Errorf("name %q: use letters, digits, '.', '_' or '-'", *as)
		}
		if _, err := store.Get(*as); err == nil {
			return fmt.Errorf("%q is already saved\nUse another --as, or remove it first: acp-gangway servers remove %s", *as, *as)
		}
	}
	if l.TLSOff {
		out.Warn("this relay has TLS off; only use it behind your own TLS proxy")
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p, err := client.Pair(pctx, link, *from)
	if err != nil {
		return explainNet(err, l.Host, l.Port)
	}

	name, old := *as, (*remote.Server)(nil)
	if name == "" {
		name, old, err = defaultServerName(store, p)
		if err != nil {
			return err
		}
	}
	sv := remote.Server{Name: name, URL: p.BaseURL, Fingerprint: p.Fingerprint, Agent: p.Agent, Pairing: p.Pairing, Cwd: p.Cwd, Added: time.Now().UTC().Truncate(time.Second)}
	if err := store.Add(sv, p.Token, old != nil); err != nil {
		return err
	}
	if old != nil {
		// Pairing again with the same agent replaces the saved entry; don't
		// leave the old pairing behind on the relay.
		uctx, ucancel := context.WithTimeout(ctx, 10*time.Second)
		uerr := client.Paired{BaseURL: old.URL, Fingerprint: old.Fingerprint, Token: old.Token}.Unpair(uctx)
		ucancel()
		if uerr != nil && !errors.Is(uerr, client.ErrNotPaired) {
			out.Warn("couldn't unpair the replaced pairing %s on the relay, so it's still listed there.\nOn the relay, run: acp-gangway revoke %s", old.Pairing, old.Pairing)
		}
	}
	relayName := orNone(p.Server, l.Host)
	if !out.TTY {
		out.Line("paired with %s on %s (%s) as pairing %s; saved as %q", p.Agent, relayName, hostPort(p.BaseURL), p.Pairing, name)
		if p.Cwd != "" {
			out.Line("agent folder: %s", p.Cwd)
		}
		out.Line("acp-gangway bridge %s", name)
		return nil
	}
	out.OK("Paired with %s on %s", p.Agent, relayName)
	out.Blank()
	out.Fields(
		ui.Field{Label: "Saved as", Value: name},
		ui.Field{Label: "Address", Value: hostPort(p.BaseURL)},
		ui.Field{Label: "Agent", Value: p.Agent},
		ui.Field{Label: "Pairing", Value: p.Pairing},
		ui.Field{Label: "Agent folder", Value: p.Cwd},
	)
	out.Blank()
	out.Line("To use it from a tool that runs local ACP agents, give it this command:")
	out.Cmd("acp-gangway bridge " + name)
	return nil
}

// defaultServerName picks the saved name for a new pairing: the agent's name
// on the relay, as the relay's owner chose it. Pairing again with the same
// agent on the same relay (same address and certificate) replaces the old
// entry, which is returned with its token; anything else with the same name,
// such as a same-named agent on another relay, gets a -2, -3… suffix.
func defaultServerName(store *remote.Store, p client.Paired) (string, *remote.Server, error) {
	base := p.Agent
	list, err := store.List()
	if err != nil {
		return "", nil, err
	}
	taken := map[string]remote.Server{}
	for _, s := range list {
		taken[s.Name] = s
	}
	for i := 1; ; i++ {
		name := base
		if i > 1 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		old, ok := taken[name]
		if !ok {
			return name, nil, nil
		}
		if old.URL == p.BaseURL && old.Fingerprint == p.Fingerprint && old.Agent == p.Agent {
			full, err := store.Get(name)
			if err != nil {
				return "", nil, err
			}
			return name, &full, nil
		}
	}
}

func cmdServers(args []string, io IO) error {
	paths, err := config.DefaultPaths()
	if err != nil {
		return err
	}
	out := ui.New(io.Stdout)
	store := remote.Open(paths)
	if len(args) > 0 && args[0] == "remove" {
		if len(args) != 2 {
			return errors.New("usage: acp-gangway servers remove NAME")
		}
		name := args[1]
		sv, err := store.Get(name)
		if errors.Is(err, remote.ErrNotFound) {
			return fmt.Errorf("nothing saved called %q\nSee acp-gangway servers.", name)
		} else if err != nil {
			return err
		}
		uctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		uerr := client.Paired{BaseURL: sv.URL, Fingerprint: sv.Fingerprint, Token: sv.Token}.Unpair(uctx)
		cancel()
		if err := store.Remove(name); err != nil {
			return err
		}
		switch {
		case uerr == nil:
			out.OK("Unpaired %q from %s and forgot its token", name, hostPort(sv.URL))
		case errors.Is(uerr, client.ErrNotPaired):
			out.OK("Forgot %q (the relay had already revoked it)", name)
		default:
			out.OK("Forgot %q and its token", name)
			out.Warn("couldn't reach %s to unpair, so the pairing is still listed there.\nOn the relay, run: acp-gangway revoke %s", hostPort(sv.URL), sv.Pairing)
		}
		return nil
	}
	if len(args) > 0 {
		return fmt.Errorf("unknown servers subcommand %q", args[0])
	}
	list, err := store.List()
	if err != nil {
		return err
	}
	if len(list) == 0 {
		out.Line("Nothing saved yet. Pair with an agent using the link from acp-gangway pair:")
		out.Cmd("acp-gangway connect acp-gangway://…")
		return nil
	}
	tw := tabwriter.NewWriter(io.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tADDRESS\tAGENT\tPAIRING\tADDED")
	for _, s := range list {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", s.Name, hostPort(s.URL), s.Agent, s.Pairing, s.Added.Local().Format(time.DateTime))
	}
	return tw.Flush()
}

// hostPort is how a relay is named to people: host:port, as in serve and pair.
func hostPort(baseURL string) string {
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		return u.Host
	}
	return baseURL
}

// explainNet turns connection failures into what to do about them.
func explainNet(err error, host, port string) error {
	addr := net.JoinHostPort(host, port)
	var dnsErr *net.DNSError
	var mismatch *tlsx.MismatchError
	var netErr net.Error
	switch {
	case errors.Is(err, client.ErrCodeRefused):
		return errors.New("the relay refused the pairing code (it's wrong, already used or expired)\nOn the relay, run acp-gangway pair again and use the new link within 5 minutes.")
	case errors.As(err, &mismatch):
		return fmt.Errorf("the server at %s is not the one in the link: its certificate doesn't match the fingerprint\nDon't continue. Either the link is wrong or out of date, or something is intercepting the connection.", addr)
	case errors.As(err, &dnsErr):
		return fmt.Errorf("can't find %q on the network\nOn the relay, run pair with its IP address: acp-gangway pair --agent … --host <IP>\n(or set public_host in its config).", host)
	case errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("nothing is accepting connections at %s.\nIs acp-gangway serve (or pair) running there, and is port %s open in its firewall?", addr, port)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET):
		return fmt.Errorf("the connection to %s was closed before the relay answered\nA firewall, VPN or proxy between here and there may be blocking it.", addr)
	case errors.As(err, &netErr) && netErr.Timeout():
		return fmt.Errorf("timed out connecting to %s\nCheck the address, and that a firewall isn't dropping port %s.", addr, port)
	}
	return fmt.Errorf("connecting to %s: %w", addr, err)
}

// cmdBridge makes a remote agent look like a local stdio agent: stdin lines
// become frames and frames become stdout lines. Stdout carries only ACP.
func cmdBridge(ctx context.Context, args []string, io IO) error {
	fs := newFlags("bridge", io)
	verbose := fs.Bool("verbose", false, "log connection details to stderr")
	maxMsg := fs.Int("max-message", config.DefaultMaxMessageBytes, "largest message in bytes, either direction")
	linger := fs.Duration("linger", 2*time.Second, "after stdin closes, keep relaying replies until the relay is quiet this long")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return errors.New("usage: acp-gangway bridge [NAME]")
	}
	level := slog.LevelWarn
	if *verbose {
		level = slog.LevelInfo
	}
	log := slog.New(slog.NewTextHandler(io.Stderr, &slog.HandlerOptions{Level: level}))

	paths, err := config.DefaultPaths()
	if err != nil {
		return err
	}
	store := remote.Open(paths)
	serverName := fs.Arg(0)
	if serverName == "" {
		list, err := store.List()
		if err != nil {
			return err
		}
		if len(list) != 1 {
			return errors.New("say which saved agent, e.g. acp-gangway bridge NAME\nSee the names with acp-gangway servers.")
		}
		serverName = list[0].Name
	}
	if strings.Contains(serverName, "/") {
		return fmt.Errorf("%q: bridge takes the saved name from acp-gangway servers (each one is a single agent), not SERVER/AGENT", serverName)
	}
	sv, err := store.Get(serverName)
	if errors.Is(err, remote.ErrNotFound) {
		return fmt.Errorf("nothing saved called %q\nSee acp-gangway servers.", serverName)
	}
	if err != nil {
		return err
	}
	p := client.Paired{BaseURL: sv.URL, Fingerprint: sv.Fingerprint, Token: sv.Token, Agent: sv.Agent}
	agent := sv.Agent

	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	ws, resp, err := p.Dial(dctx, nil)
	cancel()
	if err != nil {
		switch {
		case resp != nil && resp.StatusCode == http.StatusUnauthorized:
			return fmt.Errorf("the relay refused %s's token: the pairing may have been revoked\nPair again: run acp-gangway pair --agent %s on the relay, then acp-gangway connect <link> here.", serverName, agent)
		case resp != nil && resp.StatusCode == http.StatusNotFound:
			return fmt.Errorf("the relay at %s no longer has the agent %q\nIt may have been renamed or removed from its config.", hostPort(sv.URL), agent)
		case resp != nil:
			return fmt.Errorf("the relay at %s refused the connection: %s", hostPort(sv.URL), resp.Status)
		default:
			u, _ := url.Parse(sv.URL)
			return explainNet(err, u.Hostname(), u.Port())
		}
	}
	ws.SetReadLimit(int64(*maxMsg))
	log.Info("bridge connected", "server", serverName, "agent", agent, "conn", resp.Header.Get("Acp-Connection-Id"))

	ioCtx, stop := context.WithCancel(context.Background())
	defer stop()
	stdinDone := make(chan error, 1)
	go func() {
		rd := bufio.NewReaderSize(io.Stdin, 64<<10)
		for {
			line, err := bridge.ReadLine(rd, *maxMsg)
			line = bytes.TrimRight(line, "\r")
			if len(bytes.TrimSpace(line)) > 0 {
				if werr := ws.Write(ioCtx, websocket.MessageText, line); werr != nil {
					stdinDone <- werr
					return
				}
			}
			if err != nil {
				stdinDone <- err
				return
			}
		}
	}()
	relayDone := make(chan error, 1)
	activity := make(chan struct{}, 1)
	go func() {
		for {
			typ, data, err := ws.Read(ioCtx)
			if err != nil {
				relayDone <- err
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			data = bridge.OneLine(data)
			if _, err := io.Stdout.Write(append(data, '\n')); err != nil {
				relayDone <- err
				return
			}
			select {
			case activity <- struct{}{}:
			default:
			}
		}
	}()

	// On stdin EOF the tool has finished sending, but replies may still be on
	// their way (echo '…' | acp-gangway bridge …). WebSocket has no
	// half-close, so keep copying until the relay has been quiet for --linger.
	var idle <-chan time.Time
	for {
		select {
		case err := <-stdinDone:
			stdinDone = nil
			if errors.Is(err, bridge.ErrTooLarge) {
				ws.Close(websocket.StatusMessageTooBig, "client message too large")
				return fmt.Errorf("a message on stdin is larger than --max-message (%d bytes)", *maxMsg)
			}
			idle = time.After(*linger)
		case <-activity:
			if stdinDone == nil {
				idle = time.After(*linger)
			}
		case <-idle:
			ws.Close(websocket.StatusNormalClosure, "client finished")
			return nil
		case err := <-relayDone:
			var ce websocket.CloseError
			if errors.As(err, &ce) {
				if ce.Code == websocket.StatusNormalClosure {
					return nil
				}
				if ce.Reason == server.RevokedReason {
					return errors.New("this pairing was revoked on the relay\nPair again: run acp-gangway pair on the relay, then acp-gangway connect <link> here.")
				}
				return fmt.Errorf("the relay closed the connection: %s (%d)", ce.Reason, ce.Code)
			}
			return fmt.Errorf("connection to %s lost: %w", serverName, err)
		case <-ctx.Done():
			ws.Close(websocket.StatusNormalClosure, "client stopped")
			return nil
		}
	}
}
