package config

import (
	"net"
	"os"
	"regexp"
	"strings"
)

var notNameChar = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// ShortHostname is the machine's hostname up to the first dot.
func ShortHostname() string {
	h, _ := os.Hostname()
	h, _, _ = strings.Cut(h, ".")
	return h
}

// DefaultName is the relay's friendly name when the config doesn't give one:
// the short hostname, cleaned up to be a valid name.
func DefaultName() string {
	h := ShortHostname()
	h = strings.Trim(notNameChar.ReplaceAllString(h, "-"), "-.")
	if !ValidAgentName(h) {
		return "acp-gangway"
	}
	return h
}

// PrimaryIP guesses the address other machines on the network use to reach
// this one: the source address of the default route (found without sending
// anything), falling back to the first non-loopback IPv4 address.
func PrimaryIP() string {
	if c, err := net.Dial("udp", "192.0.2.1:9"); err == nil { // TEST-NET-1; no packet is sent
		ip := c.LocalAddr().(*net.UDPAddr).IP
		c.Close()
		if !ip.IsLoopback() && !ip.IsUnspecified() {
			return ip.String()
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() && !ipn.IP.IsLinkLocalUnicast() {
			return ipn.IP.String()
		}
	}
	return ""
}

// PublicHostOrDefault is the host to put in pairing links: public_host, or
// the primary IP, or the hostname as a last resort.
func (c *Config) PublicHostOrDefault() string {
	if c.PublicHost != "" {
		return c.PublicHost
	}
	if ip := PrimaryIP(); ip != "" {
		return ip
	}
	h, _ := os.Hostname()
	return h
}

// LoopbackOnly reports whether host is, or resolves only to, loopback
// addresses here, so other machines can't use it (e.g. Ubuntu maps its own
// hostname to 127.0.1.1).
func LoopbackOnly(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	addrs, err := net.LookupHost(host)
	if err != nil || len(addrs) == 0 {
		return false
	}
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	return true
}
