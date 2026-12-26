// Package server is the relay's public HTTP side (WebSocket bridge and
// pairing) and its admin socket.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/bryanrossuk/acp-gangway/internal/bridge"
	"github.com/bryanrossuk/acp-gangway/internal/pairings"
	"github.com/coder/websocket"
)

// Server serves /healthz, /acp/{agent} and /pair.
type Server struct {
	// Backends are the agents at start-up; SetBackends replaces them on a
	// reload.
	Backends   map[string]bridge.Backend
	Store      *pairings.Store
	MaxMessage int64
	Log        *slog.Logger

	// Pairing-link details, filled in by the caller once the listener is up.
	Fingerprint string // short form (tlsx.ShortFingerprint); empty when TLS is off
	PublicHost  string
	Port        string
	Name        string // friendly relay name, returned by /pair

	// PairOnly serves just /healthz and /pair: the temporary listener that
	// `acp-gangway pair` runs when the relay itself isn't running.
	PairOnly bool

	// DefaultAgent is the agent `pair` uses when it isn't given --agent. It
	// is set only for `serve -- CMD`, where there is exactly one agent.
	DefaultAgent string

	// Reload, if set, rereads the config; the admin socket's POST /reload
	// calls it.
	Reload func() (ReloadResult, error)

	once     sync.Once
	base     context.Context
	stop     context.CancelFunc
	mu       sync.Mutex
	conns    map[string]map[*live]struct{} // pairing ID -> open connections
	wg       sync.WaitGroup
	agentsMu sync.RWMutex
}

// ReloadResult says what a reload changed.
type ReloadResult struct {
	Added   []string `json:"added"`
	Changed []string `json:"changed"`
	Removed []string `json:"removed"`
	// Restart lists settings that changed but only take effect on a restart.
	Restart []string `json:"restart"`
	// Agents lists every agent available after the reload.
	Agents []string `json:"agents"`
}

type live struct {
	cancel context.CancelFunc
	reason *bridge.CloseReason
}

func (s *Server) init() {
	s.once.Do(func() {
		s.base, s.stop = context.WithCancel(context.Background())
		s.conns = map[string]map[*live]struct{}{}
		if s.Log == nil {
			s.Log = slog.Default()
		}
	})
}

// Handler returns the public HTTP handler.
func (s *Server) Handler() http.Handler {
	s.init()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST /pair", s.pair)
	if !s.PairOnly {
		mux.HandleFunc("DELETE /pair", s.authed(s.unpair))
		mux.HandleFunc("GET /acp/{agent}", s.authed(s.bridge))
	}
	return mux
}

// bearer finds the token in the Authorization header, or in a "bearer.<token>"
// WebSocket subprotocol for browser clients.
func bearer(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		if scheme, tok, ok := strings.Cut(h, " "); ok && strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(tok)
		}
		return ""
	}
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(v, ",") {
			if tok, ok := strings.CutPrefix(strings.TrimSpace(p), "bearer."); ok {
				return tok
			}
		}
	}
	return ""
}

type authedHandler func(w http.ResponseWriter, r *http.Request, p pairings.Pairing)

func (s *Server) authed(h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.Store.Authenticate(bearer(r))
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="acp-gangway"`)
			http.Error(w, "unauthorised: this client isn't paired (or its pairing was revoked)", http.StatusUnauthorized)
			return
		}
		h(w, r, p)
	}
}

// SetBackends replaces the agents, for a reload. Open connections keep the
// agent process they already have.
func (s *Server) SetBackends(b map[string]bridge.Backend) {
	s.agentsMu.Lock()
	defer s.agentsMu.Unlock()
	s.Backends = b
}

func (s *Server) backend(name string) (bridge.Backend, bool) {
	s.agentsMu.RLock()
	defer s.agentsMu.RUnlock()
	b, ok := s.Backends[name]
	return b, ok
}

// AgentNames lists the configured agents, sorted.
func (s *Server) AgentNames() []string {
	s.agentsMu.RLock()
	defer s.agentsMu.RUnlock()
	names := make([]string, 0, len(s.Backends))
	for n := range s.Backends {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (s *Server) bridge(w http.ResponseWriter, r *http.Request, p pairings.Pairing) {
	name := r.PathValue("agent")
	if name != p.Agent {
		http.Error(w, "forbidden: this pairing is for the agent "+p.Agent, http.StatusForbidden)
		return
	}
	backend, ok := s.backend(name)
	if !ok {
		http.Error(w, "the agent "+name+" isn't configured on this relay any more", http.StatusNotFound)
		return
	}
	connID := newID()
	w.Header().Set("Acp-Connection-Id", connID)
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{"acp"},
		// Authentication is a bearer token, never a cookie, so a cross-origin
		// page can't ride on the user's credentials; browser clients on any
		// origin are fine.
		InsecureSkipVerify: true,
	})
	if err != nil {
		return // Accept has already written the error response
	}
	ws.SetReadLimit(s.MaxMessage)
	log := s.Log.With("agent", name, "conn", connID, "pairing", p.Label())

	ctx, cancel := context.WithCancel(s.base)
	l := &live{cancel: cancel, reason: &bridge.CloseReason{}}
	ctx = bridge.WithCloseReason(ctx, l.reason)
	if !s.track(p.ID, l) {
		cancel()
		ws.Close(websocket.StatusGoingAway, "relay shutting down")
		return
	}
	defer s.untrack(p.ID, l)
	defer cancel()
	// A revoke that landed between Authenticate and track closed nothing, so
	// check the pairing again now that this connection would be seen.
	if !s.Store.Exists(p.ID) {
		ws.Close(websocket.StatusPolicyViolation, RevokedReason)
		return
	}

	stream, err := backend.Open(ctx, connID)
	if err != nil {
		log.Error("starting agent", "err", err)
		ws.Close(websocket.StatusInternalError, "agent failed to start")
		return
	}
	log.Info("client connected", "remote", r.RemoteAddr)
	bridge.Serve(ctx, ws, stream, log)
	log.Info("client disconnected")
}

func (s *Server) track(id string, l *live) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.base.Err() != nil {
		return false
	}
	if s.conns[id] == nil {
		s.conns[id] = map[*live]struct{}{}
	}
	s.conns[id][l] = struct{}{}
	s.wg.Add(1)
	return true
}

func (s *Server) untrack(id string, l *live) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns[id], l)
	if len(s.conns[id]) == 0 {
		delete(s.conns, id)
	}
	s.wg.Done()
}

// RevokedReason is the WebSocket close reason when a pairing is revoked.
const RevokedReason = "pairing revoked"

// Revoke removes a pairing and closes its open connections.
func (s *Server) Revoke(id string) (pairings.Pairing, error) {
	s.init()
	p, err := s.Store.Revoke(id)
	if err != nil {
		return p, err
	}
	s.drop(p)
	s.Log.Info("pairing revoked", "pairing", p.Label(), "agent", p.Agent)
	return p, nil
}

// drop closes a removed pairing's open connections.
func (s *Server) drop(p pairings.Pairing) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for l := range s.conns[p.ID] {
		*l.reason = bridge.CloseReason{Code: websocket.StatusPolicyViolation, Reason: RevokedReason}
		l.cancel()
	}
}

// unpair is DELETE /pair: a client removing its own pairing.
func (s *Server) unpair(w http.ResponseWriter, r *http.Request, _ pairings.Pairing) {
	p, err := s.Store.Unpair(bearer(r))
	switch {
	case errors.Is(err, pairings.ErrNotFound):
		// Revoked in the same instant: the pairing is gone either way.
		w.WriteHeader(http.StatusNoContent)
		return
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	s.drop(p)
	s.Log.Info("client unpaired itself", "pairing", p.Label(), "agent", p.Agent)
	w.WriteHeader(http.StatusNoContent)
}

// Close ends every bridged connection (stopping its agent) and waits for them.
func (s *Server) Close() {
	s.init()
	s.mu.Lock()
	s.stop()
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *Server) pair(w http.ResponseWriter, r *http.Request) {
	// Pairing is only "up" while someone has asked for a code.
	if !s.Store.Pending() {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": pairings.ErrBadCode.Error()})
		return
	}
	var req struct {
		Code string `json:"code"`
		From string `json:"from"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "body must be {\"code\": \"…\", \"from\": \"…\"}"})
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	token, p, err := s.Store.Redeem(req.Code, req.From, host)
	switch {
	case errors.Is(err, pairings.ErrRateLimited):
		w.Header().Set("Retry-After", "60")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
		return
	case errors.Is(err, pairings.ErrBadCode):
		// The log gets the real reason; the client only ever gets the
		// generic one, which helps nobody guessing codes.
		s.Log.Warn("pairing attempt refused", "remote", host, "reason", err.Error())
		writeJSON(w, http.StatusForbidden, map[string]string{"error": pairings.ErrBadCode.Error()})
		return
	case err != nil:
		s.Log.Error("pairing", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	s.Log.Info("client paired", "pairing", p.Label(), "agent", p.Agent, "remote", host)
	resp := map[string]any{
		"server":  s.Name,
		"agent":   p.Agent,
		"pairing": p.ID,
		"token":   token,
	}
	// The agent's folder, for clients to send as cwd in session/new.
	if b, ok := s.backend(p.Agent); ok {
		if wd, ok := b.(interface{ Workdir() string }); ok && wd.Workdir() != "" {
			resp["cwd"] = wd.Workdir()
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}
