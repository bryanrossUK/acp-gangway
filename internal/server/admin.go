package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/bryanrossuk/acp-gangway/internal/pairings"
)

// PairResponse is what the admin socket returns for POST /pair.
type PairResponse struct {
	ID          string    `json:"id"`
	Agent       string    `json:"agent"`
	Code        string    `json:"code"`
	Expires     time.Time `json:"expires"`
	Link        string    `json:"link"`
	Host        string    `json:"host"`
	Port        string    `json:"port"`
	Fingerprint string    `json:"fingerprint,omitempty"`
}

// PairingInfo is a pairing as the admin socket shows it (no hash).
type PairingInfo struct {
	ID         string    `json:"id"`
	Agent      string    `json:"agent"`
	From       string    `json:"from,omitempty"`
	PairedAt   time.Time `json:"paired_at"`
	LastSeen   time.Time `json:"last_seen,omitzero"`
	Configured bool      `json:"configured"` // false once its agent is removed from the config
}

// Info describes pairings, marking those whose agent isn't in agents.
func Info(ps []pairings.Pairing, agents []string) []PairingInfo {
	have := map[string]bool{}
	for _, a := range agents {
		have[a] = true
	}
	out := make([]PairingInfo, len(ps))
	for i, p := range ps {
		out[i] = PairingInfo{ID: p.ID, Agent: p.Agent, From: p.From, PairedAt: p.PairedAt, LastSeen: p.LastSeen, Configured: have[p.Agent]}
	}
	return out
}

// Paired is the outcome of a code being redeemed, for `pair` to report.
type Paired struct {
	Pairing string `json:"pairing"`
	Agent   string `json:"agent"`
	From    string `json:"from,omitempty"`
}

// ErrAgentRequired means pair wasn't told which agent and there's no default.
var ErrAgentRequired = errors.New("--agent is required")

// PickAgent checks the agent a pairing code is for. With no agent, the
// default (from serve -- CMD) is used if there is one.
func PickAgent(agent, def string, names []string) (string, error) {
	if agent == "" {
		if def != "" {
			return def, nil
		}
		return "", fmt.Errorf("%w: say which agent to pair with (%s)", ErrAgentRequired, agentList(names))
	}
	for _, n := range names {
		if n == agent {
			return agent, nil
		}
	}
	return "", fmt.Errorf("there's no agent called %q (%s)", agent, agentList(names))
}

func agentList(names []string) string {
	if len(names) == 0 {
		return "none are configured"
	}
	return "agents: " + strings.Join(names, ", ")
}

// AdminHandler serves the admin socket: POST /pair, GET /pair/{id}/wait,
// GET /pairings, DELETE /pairings/{id} and POST /reload.
func (s *Server) AdminHandler() http.Handler {
	s.init()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /pair", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Agent string `json:"agent"`
			Host  string `json:"host"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		agent, err := PickAgent(req.Agent, s.DefaultAgent, s.AgentNames())
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		pc, err := s.Store.NewCode(agent)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		s.Log.Info("pairing code issued", "agent", pc.Agent, "expires", pc.Expires.Format(time.RFC3339))
		writeJSON(w, http.StatusOK, s.PairInfo(pc, req.Host))
	})
	mux.HandleFunc("GET /pair/{id}/wait", func(w http.ResponseWriter, r *http.Request) {
		p, err := s.Store.Wait(r.Context(), r.PathValue("id"))
		if err != nil {
			writeJSON(w, http.StatusGone, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, Paired{Pairing: p.ID, Agent: p.Agent, From: p.From})
	})
	mux.HandleFunc("GET /pairings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, Info(s.Store.List(), s.AgentNames()))
	})
	mux.HandleFunc("DELETE /pairings/{id}", func(w http.ResponseWriter, r *http.Request) {
		p, err := s.Revoke(r.PathValue("id"))
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, pairings.ErrNotFound) {
				status = http.StatusNotFound
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, Paired{Pairing: p.ID, Agent: p.Agent, From: p.From})
	})
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, r *http.Request) {
		if s.Reload == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "this relay can't reload"})
			return
		}
		res, err := s.Reload()
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	return mux
}

// PairInfo builds the pairing link and details for a new code. host
// overrides PublicHost when set.
func (s *Server) PairInfo(pc pairings.PairCode, host string) PairResponse {
	if host == "" {
		host = s.PublicHost
	}
	l := Link{Host: host, Port: s.Port, Agent: pc.Agent, Code: pc.Code, Fingerprint: s.Fingerprint, TLSOff: s.Fingerprint == ""}
	return PairResponse{ID: pc.ID, Agent: pc.Agent, Code: pc.Code, Expires: pc.Expires, Link: l.String(), Host: host, Port: s.Port, Fingerprint: s.Fingerprint}
}

// ListenAdmin opens the admin socket at path, mode 0600. A stale socket left
// by a crashed relay is replaced; a live one means a relay is already running.
func ListenAdmin(path string) (net.Listener, error) {
	if len(path) > 103 {
		return nil, fmt.Errorf("admin socket path is too long for the OS (%d bytes): %s; set ACP_GANGWAY_SOCKET to a shorter path", len(path), path)
	}
	if _, err := os.Lstat(path); err == nil {
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, fmt.Errorf("another acp-gangway is already running (admin socket %s)", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	// The socket is born with umask-default permissions, so keep it 0600 from
	// the first instant rather than only after the Chmod below.
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return &peerCheckListener{Listener: ln}, nil
}

// peerCheckListener drops connections from other users where the OS can tell
// us who is connecting (Linux SO_PEERCRED). File mode 0600 covers the rest.
type peerCheckListener struct{ net.Listener }

func (l *peerCheckListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := checkPeer(c); err != nil {
			c.Close()
			continue
		}
		return c, nil
	}
}

// ErrNotRunning means nothing is listening on the admin socket.
var ErrNotRunning = errors.New("acp-gangway is not running")

// AdminClient talks to a running relay over its admin socket.
type AdminClient struct {
	http *http.Client
}

func NewAdminClient(path string) *AdminClient {
	return &AdminClient{http: &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}},
	}}
}

func (a *AdminClient) do(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "http://admin"+path, rd)
	resp, err := a.http.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return ErrNotRunning
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		json.NewDecoder(resp.Body).Decode(&e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%w", pairings.ErrNotFound)
		}
		return errors.New(e.Error)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (a *AdminClient) Pair(agent, host string) (PairResponse, error) {
	var r PairResponse
	err := a.do("POST", "/pair", map[string]string{"agent": agent, "host": host}, &r)
	return r, err
}

// WaitPaired blocks until the code with this id is redeemed, or fails when it
// expires or ctx ends.
func (a *AdminClient) WaitPaired(ctx context.Context, id string) (Paired, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://admin/pair/"+url.PathEscape(id)+"/wait", nil)
	c := *a.http
	c.Timeout = 0 // waits for up to the code's lifetime
	resp, err := c.Do(req)
	if err != nil {
		return Paired{}, err
	}
	defer resp.Body.Close()
	var out struct {
		Paired
		Error string `json:"error"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK {
		return Paired{}, errors.New(out.Error)
	}
	return out.Paired, nil
}

func (a *AdminClient) Pairings() ([]PairingInfo, error) {
	var r []PairingInfo
	err := a.do("GET", "/pairings", nil, &r)
	return r, err
}

func (a *AdminClient) Revoke(id string) (Paired, error) {
	var r Paired
	err := a.do("DELETE", "/pairings/"+url.PathEscape(id), nil, &r)
	return r, err
}

func (a *AdminClient) Reload() (ReloadResult, error) {
	var r ReloadResult
	err := a.do("POST", "/reload", nil, &r)
	return r, err
}
