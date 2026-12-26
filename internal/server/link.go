package server

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/bryanrossuk/acp-gangway/internal/config"
	"github.com/bryanrossuk/acp-gangway/internal/tlsx"
)

// LinkScheme is the URL scheme of pairing links.
const LinkScheme = "acp-gangway"

// DefaultPort is assumed when a link leaves the port out.
const DefaultPort = "7443"

// Link is the content of a pairing link:
//
//	acp-gangway://host:port/AGENT/CODE/FINGERPRINT
//
// FINGERPRINT is the 22-character short fingerprint, or "tls-off" when TLS
// is off. With no "?" or "&" the link needs no quoting in a shell. A link
// pairs with exactly one agent.
type Link struct {
	Host        string
	Port        string
	Agent       string
	Code        string
	Fingerprint string
	TLSOff      bool
}

// tlsOffMarker stands in for the fingerprint when TLS is off.
const tlsOffMarker = "tls-off"

func (l Link) String() string {
	fp := l.Fingerprint
	if l.TLSOff {
		fp = tlsOffMarker
	}
	return LinkScheme + "://" + net.JoinHostPort(l.Host, l.Port) + "/" + url.PathEscape(l.Agent) + "/" + url.PathEscape(l.Code) + "/" + fp
}

// BaseURL is where the client sends POST /pair: https://host:port (http
// when TLS is off).
func (l Link) BaseURL() string {
	scheme := "https"
	if l.TLSOff {
		scheme = "http"
	}
	return scheme + "://" + net.JoinHostPort(l.Host, l.Port)
}

// ParseLink reads a pairing link.
func ParseLink(s string) (Link, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil {
		return Link{}, fmt.Errorf("not a pairing link: %w", err)
	}
	if u.Scheme != LinkScheme {
		return Link{}, fmt.Errorf("not an %s:// pairing link", LinkScheme)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if u.RawQuery != "" || len(parts) != 3 {
		return Link{}, fmt.Errorf("not a pairing link (expected %s://host:port/AGENT/CODE/FINGERPRINT): was it cut short when copying?", LinkScheme)
	}
	l := Link{Host: u.Hostname(), Port: u.Port(), Agent: parts[0], Code: parts[1]}
	if parts[2] == tlsOffMarker {
		l.TLSOff = true
	} else {
		l.Fingerprint = parts[2]
	}
	if l.Port == "" {
		l.Port = DefaultPort
	}
	if l.Host == "" || l.Code == "" || !config.ValidAgentName(l.Agent) {
		return Link{}, errors.New("the pairing link is incomplete (it needs a host, an agent and a code); was it cut short when copying?")
	}
	if !l.TLSOff && !tlsx.ValidFingerprint(l.Fingerprint) {
		return Link{}, errors.New("the pairing link has no valid fingerprint; was it cut short when copying?")
	}
	return l, nil
}
