package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bryanrossuk/acp-gangway/internal/bridge"
	"github.com/bryanrossuk/acp-gangway/internal/config"
	"github.com/bryanrossuk/acp-gangway/internal/pairings"
	"github.com/bryanrossuk/acp-gangway/internal/server"
	"github.com/bryanrossuk/acp-gangway/internal/tlsx"
	"github.com/bryanrossuk/acp-gangway/internal/ui"
)

var execLook = exec.LookPath

// relay is what serve and pair's own listener both need.
type relay struct {
	cfg         *config.Config
	paths       config.Paths
	tlsCfg      *tls.Config // nil when TLS is off
	fingerprint string      // short form; empty when TLS is off
	store       *pairings.Store
	publicHost  string
}

// loadConfig reads config.toml. A missing file is fine when allowMissing.
func loadConfig(paths config.Paths, allowMissing bool) (*config.Config, error) {
	cfg, err := config.Load(paths.Config)
	switch {
	case errors.Is(err, os.ErrNotExist) && allowMissing:
		return config.Default(), nil
	case errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("no config at %s\nRun acp-gangway init, or give a command: acp-gangway serve -- hermes acp", tilde(paths.Config))
	}
	return cfg, err
}

// prepare sets up TLS and the pairings store for cfg.
func prepare(paths config.Paths, cfg *config.Config, log *slog.Logger) (*relay, error) {
	r := &relay{cfg: cfg, paths: paths, publicHost: cfg.PublicHostOrDefault()}
	if err := paths.EnsureDir(); err != nil {
		return nil, err
	}
	if _, err := os.Stat(paths.Config); err == nil {
		if err := tighten(log, paths.Config, 0o600); err != nil {
			return nil, err
		}
	}
	switch cfg.TLS.Mode {
	case config.TLSLetsEncrypt:
		return nil, errors.New(`tls.mode = "letsencrypt" isn't supported` + "\nUse \"self-signed\", or point tls.cert and tls.key at your own files.")
	case config.TLSOff:
		log.Warn("TLS is off: traffic and tokens are unencrypted; only run like this behind your own TLS proxy")
	default:
		certPath, keyPath := paths.Cert, paths.Key
		if cfg.TLS.Cert != "" {
			certPath, keyPath = config.Expand(cfg.TLS.Cert), config.Expand(cfg.TLS.Key)
		} else {
			made, err := tlsx.EnsureSelfSigned(certPath, keyPath, append([]string{r.publicHost}, cfg.TLS.Hosts...))
			if err != nil {
				return nil, err
			}
			if made {
				log.Info("generated a self-signed certificate", "cert", tilde(certPath))
			}
			if err := tighten(log, keyPath, 0o600); err != nil {
				return nil, err
			}
		}
		cert, _, err := tlsx.Load(certPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("loading the TLS certificate: %w", err)
		}
		r.fingerprint = tlsx.ShortFingerprint(cert.Certificate[0])
		r.tlsCfg = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}
	if _, err := os.Stat(paths.Pairings); err == nil {
		if err := tighten(log, paths.Pairings, 0o600); err != nil {
			return nil, err
		}
	}
	store, err := pairings.Open(paths.Pairings)
	if err != nil {
		return nil, err
	}
	r.store = store
	return r, nil
}

// listen opens the public port, explaining the usual failure.
func (r *relay) listen() (net.Listener, string, error) {
	ln, err := net.Listen("tcp", r.cfg.Listen)
	if errors.Is(err, syscall.EADDRINUSE) {
		return nil, "", fmt.Errorf("%s is already in use\nIs acp-gangway (or something else) already running? Change listen in the config to use another port.", r.cfg.Listen)
	}
	if err != nil {
		return nil, "", err
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	if r.tlsCfg != nil {
		ln = tls.NewListener(ln, r.tlsCfg)
	}
	return ln, port, nil
}

func (r *relay) checkPublicHost(log *slog.Logger) {
	switch {
	case config.LoopbackOnly(r.publicHost):
		log.Warn(fmt.Sprintf("the pairing host %s only reaches this machine; set public_host in the config so other machines can connect", r.publicHost))
	case net.ParseIP(r.publicHost) == nil:
		if _, err := net.LookupHost(r.publicHost); err != nil {
			log.Warn(fmt.Sprintf("the pairing host %s doesn't resolve here; set public_host in the config, or use pair --host", r.publicHost))
		}
	}
}

func cmdServe(ctx context.Context, args []string, io IO) error {
	fs := newFlags("serve", io)
	cfgPath := fs.String("config", "", "config file (default: config.toml in the config folder)")
	listen := fs.String("listen", "", "address to listen on (overrides the config; default "+config.DefaultListen+")")
	name := fs.String("name", "", "agent name for the command after -- (default: the command's base name)")
	logFormat := fs.String("log-format", ui.LogAuto, "auto (readable in a terminal, text otherwise), pretty, text or json")
	verbose := fs.Bool("verbose", false, "debug logging, including each agent's stderr")
	if err := fs.Parse(args); err != nil {
		return err
	}
	shortcut := fs.Args()
	if len(shortcut) > 0 && !hasDashDash(args) {
		return fmt.Errorf("unexpected argument %q\nPut the agent command after --, e.g. acp-gangway serve -- hermes acp", shortcut[0])
	}
	log, pretty, err := ui.NewLogger(io.Stderr, *logFormat, *verbose)
	if err != nil {
		return err
	}

	paths, err := config.DefaultPaths()
	if err != nil {
		return err
	}
	if *cfgPath != "" {
		paths.Config = *cfgPath
	}
	cfg, err := loadConfig(paths, len(shortcut) > 0)
	if err != nil {
		return err
	}
	shortcutAgent := ""
	if len(shortcut) > 0 {
		shortcutAgent = *name
		if shortcutAgent == "" {
			shortcutAgent = filepath.Base(shortcut[0])
		}
		if !config.ValidAgentName(shortcutAgent) {
			return fmt.Errorf("agent name %q: use letters, digits, '.', '_' or '-' (set one with --name)", shortcutAgent)
		}
	}
	// finish applies the command line on top of a (re)loaded config.
	finish := func(cfg *config.Config) error {
		if shortcutAgent != "" {
			cfg.Agents[shortcutAgent] = config.Agent{Command: shortcut}
		}
		if *listen != "" {
			cfg.Listen = *listen
		}
		if len(cfg.Agents) == 0 {
			return fmt.Errorf("no agents configured in %s\nAdd an [agents.<name>] block, or give a command: acp-gangway serve -- hermes acp", tilde(paths.Config))
		}
		return nil
	}
	if err := finish(cfg); err != nil {
		return err
	}

	r, err := prepare(paths, cfg, log)
	if err != nil {
		return err
	}
	backends := buildBackends(cfg, log)
	r.checkPublicHost(log)

	ln, port, err := r.listen()
	if err != nil {
		return err
	}
	srv := &server.Server{
		Backends: backends, Store: r.store, MaxMessage: cfg.MaxMessageBytes, Log: log,
		Fingerprint: r.fingerprint, PublicHost: r.publicHost, Port: port, Name: cfg.Name,
		DefaultAgent: shortcutAgent,
	}
	var reloadMu sync.Mutex
	current := cfg
	srv.Reload = func() (server.ReloadResult, error) {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		next, err := loadConfig(paths, shortcutAgent != "")
		if err == nil {
			err = finish(next)
		}
		if err != nil {
			log.Error("reload failed; keeping the old config", "err", err)
			return server.ReloadResult{}, err
		}
		res := diffConfig(current, next)
		srv.SetBackends(buildBackends(next, log))
		current = next
		res.Agents = srv.AgentNames()
		log.Info("config reloaded", "summary", reloadSummary(res), "added", res.Added, "changed", res.Changed, "removed", res.Removed)
		log.Info("agents available", "agents", strings.Join(res.Agents, ", "))
		if len(res.Restart) > 0 {
			log.Warn("restart the relay to apply these changed settings: " + strings.Join(res.Restart, ", "))
		}
		return res, nil
	}
	adminLn, err := server.ListenAdmin(socketPath(paths))
	if err != nil {
		ln.Close()
		return err
	}
	// IdleTimeout bounds kept-alive but silent connections; WebSocket
	// connections are hijacked, so it never touches a live bridge.
	pub := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug)}
	adm := &http.Server{Handler: srv.AdminHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	errc := make(chan error, 2)
	go func() { errc <- pub.Serve(ln) }()
	go func() { errc <- adm.Serve(adminLn) }()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	scheme := "wss"
	if r.tlsCfg == nil {
		scheme = "ws"
	}
	addr := net.JoinHostPort(r.publicHost, port)
	url := fmt.Sprintf("%s://%s/acp/<agent>", scheme, addr)
	pairCmd := "acp-gangway pair --agent " + cfg.AgentNames()[0]
	if shortcutAgent != "" {
		pairCmd = "acp-gangway pair"
	}
	if pretty {
		out := ui.New(io.Stderr)
		out.Blank()
		out.Title("acp-gangway is running")
		out.Blank()
		out.Fields(
			ui.Field{Label: "Relay", Value: cfg.Name},
			ui.Field{Label: "Address", Value: addr},
			ui.Field{Label: "Agents", Value: strings.Join(cfg.AgentNames(), ", ")},
			ui.Field{Label: "Fingerprint", Value: orNone(r.fingerprint, "none: TLS is off")},
			ui.Field{Label: "Pairings", Value: fmt.Sprintf("%d", len(r.store.List()))},
		)
		out.Blank()
		out.Line("Pair a client from another terminal:")
		out.Cmd(pairCmd)
		out.Line("%s", out.Dim("Stop with Ctrl-C. Add --verbose to see each agent's own output."))
		out.Blank()
		log.Debug("WebSocket endpoint for client authors", "url", url)
	} else {
		log.Info("acp-gangway listening", "relay", cfg.Name, "addr", ln.Addr().String(), "agents", cfg.AgentNames(), "url", url, "fingerprint", r.fingerprint, "pairings", len(r.store.List()))
	}
	if io.Ready != nil {
		io.Ready(ln.Addr().String())
	}

	var serveErr error
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case serveErr = <-errc:
			break loop
		case <-hup:
			srv.Reload() // logs its own outcome
		}
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pub.Shutdown(sctx)
	adm.Shutdown(sctx)
	srv.Close()
	os.Remove(socketPath(paths))
	if err := r.store.Flush(); err != nil {
		log.Warn("saving last-seen times", "err", err)
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return serveErr
}

// buildBackends turns the configured agents into bridge backends.
func buildBackends(cfg *config.Config, log *slog.Logger) map[string]bridge.Backend {
	backends := map[string]bridge.Backend{}
	for _, n := range cfg.AgentNames() {
		a := cfg.Agents[n]
		argv := append([]string{config.Expand(a.Command[0])}, a.Command[1:]...)
		env := map[string]string{}
		for k, v := range a.Env {
			env[k] = config.Expand(v)
		}
		backends[n] = &bridge.CommandBackend{
			Agent: n, Argv: argv, Dir: a.Workdir(), Env: env,
			MaxMessage: int(cfg.MaxMessageBytes), Log: log,
		}
		if _, err := execLook(argv[0]); err != nil {
			log.Warn(fmt.Sprintf("agent %s: %s isn't on the PATH, so connections to it will fail", n, argv[0]), "agent", n)
		}
	}
	return backends
}

// diffConfig says which agents a reload adds, changes and removes, and
// which other settings need a restart.
func diffConfig(old, next *config.Config) server.ReloadResult {
	var res server.ReloadResult
	for _, n := range next.AgentNames() {
		prev, ok := old.Agents[n]
		switch {
		case !ok:
			res.Added = append(res.Added, n)
		case !reflect.DeepEqual(prev, next.Agents[n]):
			res.Changed = append(res.Changed, n)
		}
	}
	for _, n := range old.AgentNames() {
		if _, ok := next.Agents[n]; !ok {
			res.Removed = append(res.Removed, n)
		}
	}
	for name, same := range map[string]bool{
		"listen":            old.Listen == next.Listen,
		"name":              old.Name == next.Name,
		"public_host":       old.PublicHostOrDefault() == next.PublicHostOrDefault(),
		"max_message_bytes": old.MaxMessageBytes == next.MaxMessageBytes,
		"tls":               reflect.DeepEqual(old.TLS, next.TLS),
	} {
		if !same {
			res.Restart = append(res.Restart, name)
		}
	}
	sort.Strings(res.Restart)
	return res
}

func reloadSummary(r server.ReloadResult) string {
	var parts []string
	for _, p := range []struct {
		label string
		names []string
	}{{"added", r.Added}, {"changed", r.Changed}, {"removed", r.Removed}} {
		if len(p.names) > 0 {
			parts = append(parts, p.label+" "+strings.Join(p.names, ", "))
		}
	}
	if len(parts) == 0 {
		return "no agents changed"
	}
	return strings.Join(parts, "; ")
}

// pairStandalone pairs a client when the relay isn't running: it listens on
// the relay's port itself, serving only /pair, until the client pairs or the
// code expires.
func pairStandalone(ctx context.Context, paths config.Paths, agent, host string, qr bool, out *ui.UI, io IO) error {
	log, _, err := ui.NewLogger(io.Stderr, ui.LogAuto, false)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(paths, true)
	if err != nil {
		return err
	}
	agent, err = server.PickAgent(agent, "", cfg.AgentNames())
	if err != nil {
		return err
	}
	r, err := prepare(paths, cfg, log)
	if err != nil {
		return err
	}
	ln, port, err := r.listen()
	if err != nil {
		return err
	}
	agents := map[string]bridge.Backend{}
	for _, n := range cfg.AgentNames() {
		// PairOnly never bridges: the backend only says where the agent runs.
		agents[n] = &bridge.CommandBackend{Agent: n, Dir: cfg.Agents[n].Workdir()}
	}
	srv := &server.Server{
		Backends: agents, Store: r.store, Log: log, PairOnly: true,
		Fingerprint: r.fingerprint, PublicHost: r.publicHost, Port: port, Name: cfg.Name,
	}
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelDebug)}
	go httpSrv.Serve(ln)
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		httpSrv.Shutdown(sctx)
		r.store.Flush()
	}()

	pc, err := r.store.NewCode(agent)
	if err != nil {
		return err
	}
	showPairing(out, srv.PairInfo(pc, host), qr,
		fmt.Sprintf("The relay isn't running, so pair is listening on port %s itself until the client pairs.", port), true)
	if io.Ready != nil {
		io.Ready(ln.Addr().String())
	}
	return waitPaired(out, func() (server.Paired, error) {
		p, err := r.store.Wait(ctx, pc.ID)
		return server.Paired{Pairing: p.ID, Agent: p.Agent, From: p.From}, err
	})
}

func hasDashDash(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return true
		}
	}
	return false
}

func tighten(log *slog.Logger, path string, mode os.FileMode) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&^mode != 0 {
		log.Warn(fmt.Sprintf("tightened the permissions on %s from %s to %s", tilde(path), fi.Mode().Perm(), mode))
	}
	return config.TightenMode(path, mode)
}
