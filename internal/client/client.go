// Package client is the reference for what an acp-gangway client does: pair
// with a link, pin the fingerprint, then dial an agent with its token. The
// relay's tests and the connect and bridge commands use it.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bryanrossuk/acp-gangway/internal/server"
	"github.com/bryanrossuk/acp-gangway/internal/tlsx"
	"github.com/coder/websocket"
)

// Paired is what a client keeps after pairing: one agent on one relay.
type Paired struct {
	BaseURL     string // https://host:port
	Fingerprint string // pinned; empty when TLS is off
	Token       string
	Agent       string
	Pairing     string // the relay's ID for this pairing
	Server      string // the relay's friendly name, if it sent one
	Cwd         string // the agent's folder on the relay's machine, if it sent one
}

func httpClient(fp string) *http.Client {
	tr := &http.Transport{}
	if fp != "" {
		tr.TLSClientConfig = tlsx.PinnedConfig(fp)
	}
	return &http.Client{Transport: tr, Timeout: 15 * time.Second}
}

// ErrCodeRefused is the relay saying no to a pairing code. By design the
// client isn't told whether it was wrong, already used or expired.
var ErrCodeRefused = errors.New("pairing code is wrong, used or expired")

// Pair redeems a pairing link. from is this client's label for itself (for
// example the machine's name), shown in the relay's list of pairings.
func Pair(ctx context.Context, link, from string) (Paired, error) {
	l, err := server.ParseLink(link)
	if err != nil {
		return Paired{}, err
	}
	body, _ := json.Marshal(map[string]string{"code": l.Code, "from": from})
	req, err := http.NewRequestWithContext(ctx, "POST", l.BaseURL()+"/pair", bytes.NewReader(body))
	if err != nil {
		return Paired{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient(l.Fingerprint).Do(req)
	if err != nil {
		return Paired{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		return Paired{}, ErrCodeRefused
	}
	var out struct {
		Server  string `json:"server"`
		Agent   string `json:"agent"`
		Pairing string `json:"pairing"`
		Token   string `json:"token"`
		Cwd     string `json:"cwd"`
		Error   string `json:"error"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK {
		return Paired{}, fmt.Errorf("pairing refused (%s): %s", resp.Status, out.Error)
	}
	if out.Agent != l.Agent {
		return Paired{}, fmt.Errorf("the relay paired this client with %q, not %q as the link says", out.Agent, l.Agent)
	}
	return Paired{BaseURL: l.BaseURL(), Fingerprint: l.Fingerprint, Token: out.Token, Agent: out.Agent, Pairing: out.Pairing, Server: out.Server, Cwd: out.Cwd}, nil
}

// ErrNotPaired means the relay doesn't know this token: it was revoked, or
// the client already unpaired.
var ErrNotPaired = errors.New("the relay doesn't know this pairing (it may have been revoked)")

// Unpair asks the relay to forget this pairing (DELETE /pair).
func (p Paired) Unpair(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, "DELETE", p.BaseURL+"/pair", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	resp, err := httpClient(p.Fingerprint).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return ErrNotPaired
	}
	return fmt.Errorf("unpairing: %s", resp.Status)
}

// DialOptions tweak Dial.
type DialOptions struct {
	// UseSubprotocol sends the token as a "bearer.<token>" subprotocol, as a
	// browser must, instead of the Authorization header.
	UseSubprotocol bool
}

// Dial opens the WebSocket to the pairing's agent.
func (p Paired) Dial(ctx context.Context, o *DialOptions) (*websocket.Conn, *http.Response, error) {
	return p.DialAgent(ctx, p.Agent, o)
}

// DialAgent opens the WebSocket to a named agent. Only the pairing's own
// agent is allowed; the relay's tests use this to check that.
func (p Paired) DialAgent(ctx context.Context, agent string, o *DialOptions) (*websocket.Conn, *http.Response, error) {
	u, err := url.Parse(p.BaseURL)
	if err != nil {
		return nil, nil, err
	}
	u.Scheme = strings.Replace(u.Scheme, "http", "ws", 1)
	u.Path = "/acp/" + url.PathEscape(agent)
	opts := &websocket.DialOptions{HTTPClient: httpClient(p.Fingerprint)}
	if o != nil && o.UseSubprotocol {
		opts.Subprotocols = []string{"acp", "bearer." + p.Token}
	} else {
		opts.HTTPHeader = http.Header{"Authorization": {"Bearer " + p.Token}}
		opts.Subprotocols = []string{"acp"}
	}
	return websocket.Dial(ctx, u.String(), opts)
}
