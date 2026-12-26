// Package cli implements the acp-gangway command line.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bryanrossuk/acp-gangway/internal/config"
	"github.com/bryanrossuk/acp-gangway/internal/pairings"
	"github.com/bryanrossuk/acp-gangway/internal/qrterm"
	"github.com/bryanrossuk/acp-gangway/internal/server"
	"github.com/bryanrossuk/acp-gangway/internal/tlsx"
	"github.com/bryanrossuk/acp-gangway/internal/ui"
)

// Version is set at build time with -ldflags "-X …/cli.Version=…".
var Version = "dev"

const usage = `acp-gangway puts a stdio ACP agent on the network, with TLS and pairing.

On the machine with the agents:
  acp-gangway init [--force]                 write a starter config and certificate
  acp-gangway serve [flags] [-- CMD ARGS…]   run the relay
  acp-gangway pair --agent NAME [--host H]   pair a client with one agent (works
               [--qr]                        whether or not the relay is running)
  acp-gangway pairings [--from TEXT]         list pairings
  acp-gangway revoke ID                      revoke one pairing and drop its connections
  acp-gangway reload                         reread the config without dropping
                                             connections (or: kill -HUP, systemctl reload)

On a client, for tools that run local stdio agents:
  acp-gangway connect LINK [--as NAME]       pair with an agent (using the link
                                             from pair) and save it
  acp-gangway servers                        list saved agents
  acp-gangway servers remove NAME            unpair one and forget its token
  acp-gangway bridge [NAME]                  act as a local stdio agent

  acp-gangway version
  acp-gangway about [--licences]             what this is, and the licences of the
                                             code built into it

Files live in ~/.config/acp-gangway (or $XDG_CONFIG_HOME/acp-gangway, or
$ACP_GANGWAY_HOME). Run "acp-gangway <command> -h" for a command's flags.
`

// IO is where commands read and write; tests swap it.
type IO struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// Ready, if set, is called by serve (and by pair's own listener) with the
	// public address once it is listening.
	Ready func(addr string)
}

// Run executes args (without the program name) and returns the exit code.
func Run(ctx context.Context, args []string, io IO) int {
	errUI := ui.New(io.Stderr)
	if len(args) == 0 {
		fmt.Fprint(io.Stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "init":
		err = cmdInit(args[1:], io)
	case "serve":
		err = cmdServe(ctx, args[1:], io)
	case "pair":
		err = cmdPair(ctx, args[1:], io)
	case "pairings":
		err = cmdPairings(args[1:], io)
	case "revoke":
		err = cmdRevoke(args[1:], io)
	case "reload":
		err = cmdReload(args[1:], io)
	case "connect":
		err = cmdConnect(ctx, args[1:], io)
	case "servers":
		err = cmdServers(args[1:], io)
	case "bridge":
		err = cmdBridge(ctx, args[1:], io)
	case "about":
		err = cmdAbout(args[1:], io)
	case "version", "--version":
		fmt.Fprintln(io.Stdout, "acp-gangway", Version)
	case "help", "-h", "--help":
		fmt.Fprint(io.Stdout, usage)
	default:
		fmt.Fprintf(io.Stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		if errUI.TTY {
			errUI.Fail("%s", err)
		} else {
			fmt.Fprintln(io.Stderr, "acp-gangway:", oneLine(err.Error()))
		}
		return 1
	}
	return 0
}

// oneLine joins a multi-line message for plain output, ending each line
// with a full stop so the sentences don't run together.
func oneLine(msg string) string {
	lines := strings.Split(msg, "\n")
	for i, l := range lines[:len(lines)-1] {
		if l != "" && !strings.ContainsAny(l[len(l)-1:], ".!?:") {
			lines[i] = l + "."
		}
	}
	return strings.Join(lines, " ")
}

func newFlags(name string, io IO) *flag.FlagSet {
	fs := flag.NewFlagSet("acp-gangway "+name, flag.ContinueOnError)
	fs.SetOutput(io.Stderr)
	return fs
}

// tilde shortens a path under the home folder for display.
func tilde(p string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home+"/") {
		return "~" + p[len(home):]
	}
	return p
}

func cmdInit(args []string, io IO) error {
	fs := newFlags("init", io)
	force := fs.Bool("force", false, "overwrite an existing config.toml")
	if err := fs.Parse(args); err != nil {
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
	if _, err := os.Stat(paths.Config); err == nil && !*force {
		return fmt.Errorf("%s already exists\nUse --force to replace it.", tilde(paths.Config))
	}
	_, lookErr := exec.LookPath("hermes")
	withHermes := lookErr == nil
	host := config.PrimaryIP()
	if err := os.WriteFile(paths.Config, []byte(config.Starter(withHermes, host)), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(paths.Config, 0o600); err != nil {
		return err
	}
	out.OK("Wrote %s", tilde(paths.Config))
	if withHermes {
		out.OK("Found hermes on your PATH and added it as the agent %q", "hermes")
	}

	// Self-signed is the starter config's mode: make the certificate now,
	// so the fingerprint is known before the first serve.
	made, err := tlsx.EnsureSelfSigned(paths.Cert, paths.Key, []string{host})
	if err != nil {
		return err
	}
	cert, _, err := tlsx.Load(paths.Cert, paths.Key)
	if err != nil {
		return err
	}
	if made {
		out.OK("Generated a self-signed certificate")
	} else {
		out.OK("Kept the existing certificate")
	}
	out.Blank()
	out.Fields(
		ui.Field{Label: "Pairing host", Value: orNone(host, "not detected: set public_host")},
		ui.Field{Label: "Certificate", Value: tilde(paths.Cert)},
		ui.Field{Label: "Fingerprint", Value: tlsx.ShortFingerprint(cert.Certificate[0])},
	)
	out.Blank()
	if !withHermes {
		out.Line("Add an agent under [agents.<name>] in the config (there are examples in the file).")
		out.Blank()
	}
	out.Line("Next:")
	out.Cmd("acp-gangway serve")
	if withHermes {
		out.Cmd("acp-gangway pair --agent hermes")
	} else {
		out.Cmd("acp-gangway pair --agent NAME")
	}
	return nil
}

func orNone(v, none string) string {
	if v == "" {
		return none
	}
	return v
}

func cmdPair(ctx context.Context, args []string, io IO) error {
	fs := newFlags("pair", io)
	agent := fs.String("agent", "", "the agent the client will reach (required, except with serve -- CMD)")
	host := fs.String("host", "", "host name or IP the client should connect to (default: public_host, then this machine's main IP)")
	qr := fs.Bool("qr", false, "also draw the link as a QR code (for scanning from a phone or tablet)")
	noWait := fs.Bool("no-wait", false, "print the link and exit without waiting (only when the relay is running)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q\nName the agent with --agent, e.g. acp-gangway pair --agent %s", fs.Arg(0), fs.Arg(0))
	}
	paths, err := config.DefaultPaths()
	if err != nil {
		return err
	}
	out := ui.New(io.Stdout)

	admin := server.NewAdminClient(socketPath(paths))
	r, err := admin.Pair(*agent, *host)
	if errors.Is(err, server.ErrNotRunning) {
		if *noWait {
			return errors.New("the relay isn't running, so pair has to stay up until the client pairs\nDrop --no-wait, or start acp-gangway serve first.")
		}
		return pairStandalone(ctx, paths, *agent, *host, *qr, out, io)
	}
	if err != nil {
		return err
	}
	showPairing(out, r, *qr, "", !*noWait)
	if *noWait {
		return nil
	}
	return waitPaired(out, func() (server.Paired, error) { return admin.WaitPaired(ctx, r.ID) })
}

// showPairing prints the link and details for a new code.
func showPairing(out *ui.UI, r server.PairResponse, qr bool, note string, waiting bool) {
	if !out.TTY {
		// Plain: the link on a line of its own, easy to pick out in a script.
		out.Line("%s", r.Link)
		out.Fields(
			ui.Field{Label: "Agent", Value: r.Agent},
			ui.Field{Label: "Code", Value: r.Code},
			ui.Field{Label: "Expires", Value: r.Expires.UTC().Format(time.RFC3339)},
		)
		return
	}
	out.Title("Pair a client with %s", r.Agent)
	out.Blank()
	out.Line("On the client, run:")
	out.Cmd("acp-gangway connect " + r.Link)
	out.Line("%s", out.Dim("In an app that pairs by itself, paste just the link: "+r.Link))
	out.Blank()
	if qr {
		if q, err := qrterm.Render(r.Link); err == nil {
			out.Line("%s", q)
		}
	}
	fp := r.Fingerprint
	if fp == "" {
		fp = "none: TLS is off"
	}
	out.Fields(
		ui.Field{Label: "Address", Value: net.JoinHostPort(r.Host, r.Port)},
		ui.Field{Label: "Agent", Value: r.Agent},
		ui.Field{Label: "Code", Value: r.Code + "  " + out.Dim("single use, expires "+r.Expires.Local().Format("15:04:05"))},
		ui.Field{Label: "Fingerprint", Value: fp},
	)
	if config.LoopbackOnly(r.Host) {
		out.Blank()
		out.Warn("%s only reaches this machine itself, so other machines can't use this link.\nSet public_host in the config, or run pair with --host <this machine's IP>.", r.Host)
	}
	if note != "" {
		out.Blank()
		out.Line("%s", out.Dim(note))
	}
	if waiting {
		out.Blank()
		out.Line("Waiting for the client to pair… %s", out.Dim("(Ctrl-C to stop)"))
	}
}

func waitPaired(out *ui.UI, wait func() (server.Paired, error)) error {
	p, err := wait()
	if errors.Is(err, context.Canceled) {
		return errors.New("stopped before the client paired")
	}
	if err != nil {
		return fmt.Errorf("%s\nRun acp-gangway pair again for a new code.", err)
	}
	if p.From != "" {
		out.OK("Paired %s with %s (from %s)", p.Pairing, p.Agent, p.From)
	} else {
		out.OK("Paired %s with %s", p.Pairing, p.Agent)
	}
	return nil
}

// offlineStore opens pairings.json for commands run while the relay is down,
// along with the configured agent names.
func offlineStore(paths config.Paths) (*pairings.Store, []string, error) {
	st, err := pairings.Open(paths.Pairings)
	if err != nil {
		return nil, nil, err
	}
	var agents []string
	if cfg, err := loadConfig(paths, true); err == nil {
		agents = cfg.AgentNames()
	}
	return st, agents, nil
}

func cmdPairings(args []string, io IO) error {
	fs := newFlags("pairings", io)
	from := fs.String("from", "", "only pairings whose client label contains this (case doesn't matter)")
	agent := fs.String("agent", "", "only pairings with this agent")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q\nTo revoke a pairing, run acp-gangway revoke ID.", fs.Arg(0))
	}
	paths, err := config.DefaultPaths()
	if err != nil {
		return err
	}
	out := ui.New(io.Stdout)
	list, err := server.NewAdminClient(socketPath(paths)).Pairings()
	if errors.Is(err, server.ErrNotRunning) {
		var st *pairings.Store
		var agents []string
		if st, agents, err = offlineStore(paths); err == nil {
			list = server.Info(st.List(), agents)
		}
	}
	if err != nil {
		return err
	}
	var shown []server.PairingInfo
	for _, p := range list {
		if (*from == "" || strings.Contains(strings.ToLower(p.From), strings.ToLower(*from))) && (*agent == "" || p.Agent == *agent) {
			shown = append(shown, p)
		}
	}
	if len(shown) == 0 {
		if len(list) > 0 {
			out.Line("No pairings match.")
			return nil
		}
		out.Line("No pairings yet. Pair a client with an agent with:")
		out.Cmd("acp-gangway pair --agent NAME")
		return nil
	}
	tw := tabwriter.NewWriter(io.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tAGENT\tFROM\tPAIRED\tLAST SEEN")
	for _, p := range shown {
		seen := "never"
		if !p.LastSeen.IsZero() {
			seen = p.LastSeen.Local().Format(time.DateTime)
		}
		agent := p.Agent
		if !p.Configured {
			agent += " (not configured)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", p.ID, agent, orNone(p.From, "-"), p.PairedAt.Local().Format(time.DateTime), seen)
	}
	return tw.Flush()
}

func cmdRevoke(args []string, io IO) error {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: acp-gangway revoke ID\nSee the IDs with acp-gangway pairings.")
	}
	id := args[0]
	paths, err := config.DefaultPaths()
	if err != nil {
		return err
	}
	out := ui.New(io.Stdout)
	p, err := server.NewAdminClient(socketPath(paths)).Revoke(id)
	if errors.Is(err, server.ErrNotRunning) {
		// Offline: edit pairings.json directly.
		var st *pairings.Store
		if st, _, err = offlineStore(paths); err == nil {
			var rp pairings.Pairing
			rp, err = st.Revoke(id)
			p = server.Paired{Pairing: rp.ID, Agent: rp.Agent, From: rp.From}
		}
	}
	if errors.Is(err, pairings.ErrNotFound) {
		return fmt.Errorf("no pairing with the ID %q\nSee acp-gangway pairings.", id)
	}
	if err != nil {
		return err
	}
	if p.From != "" {
		out.OK("Revoked %s (%s from %s)", p.Pairing, p.Agent, p.From)
	} else {
		out.OK("Revoked %s (%s)", p.Pairing, p.Agent)
	}
	return nil
}

func cmdReload(args []string, io IO) error {
	if len(args) > 0 {
		return errors.New("usage: acp-gangway reload")
	}
	paths, err := config.DefaultPaths()
	if err != nil {
		return err
	}
	out := ui.New(io.Stdout)
	res, err := server.NewAdminClient(socketPath(paths)).Reload()
	if errors.Is(err, server.ErrNotRunning) {
		return errors.New("the relay isn't running, so there's nothing to reload\nThe config is read when acp-gangway serve starts.")
	}
	if err != nil {
		return fmt.Errorf("the relay kept its old config: %w", err)
	}
	out.OK("Reloaded the config")
	out.Fields(
		ui.Field{Label: "Added", Value: strings.Join(res.Added, ", ")},
		ui.Field{Label: "Changed", Value: strings.Join(res.Changed, ", ")},
		ui.Field{Label: "Removed", Value: strings.Join(res.Removed, ", ")},
		ui.Field{Label: "Agents", Value: orNone(strings.Join(res.Agents, ", "), "none")},
	)
	if len(res.Added)+len(res.Changed)+len(res.Removed) == 0 {
		out.Line("No agents changed.")
	}
	if len(res.Restart) > 0 {
		out.Warn("restart the relay to apply these changed settings: %s", strings.Join(res.Restart, ", "))
	}
	return nil
}

// socketPath lets $ACP_GANGWAY_SOCKET override the admin socket location.
func socketPath(p config.Paths) string {
	if s := os.Getenv("ACP_GANGWAY_SOCKET"); s != "" {
		return s
	}
	return p.Socket
}
