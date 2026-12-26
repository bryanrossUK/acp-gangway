//go:build !linux

package server

import "net"

// checkPeer relies on the socket's 0600 mode where peer credentials aren't
// available through the standard library.
func checkPeer(net.Conn) error { return nil }
