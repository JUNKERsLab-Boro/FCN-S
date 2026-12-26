// Package transport carries the gateway's sessions to the origin: over TCP (one
// connection per session) or over QUIC (streams on one connection per session,
// or on a few shared ones). Both ends are net.Conn / net.Listener, so the
// tunnel protocol above (package wire: handshake, authentication, ordering)
// is the same on either.
package transport

import (
	"net"
	"time"
)

// Dialer opens sessions to the origin. handshake runs the tunnel's own handshake
// on the new connection; Dial returns only connections on which it succeeded.
// If it fails on one transport a Dialer may run it again on another.
type Dialer interface {
	Dial(handshake func(net.Conn) error) (net.Conn, error)
}

// ControlOpener is implemented by dialed connections that can carry a second,
// prioritized stream next to the session's own.
type ControlOpener interface{ OpenControl() (net.Conn, error) }

// ControlWanter is implemented by accepted connections whose gateway will open
// a control stream when asked to (wire.TPrioOpen).
type ControlWanter interface{ WantsControl() bool }

// TCP dials one TCP connection per session.
type TCP struct {
	Addr    string
	Timeout time.Duration // default 5 s
}

// Reachable reports whether the origin accepts TCP connections.
func (t *TCP) Reachable(d time.Duration) bool {
	c, err := net.DialTimeout("tcp", t.Addr, d)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func (t *TCP) Dial(handshake func(net.Conn) error) (net.Conn, error) {
	d := t.Timeout
	if d <= 0 {
		d = 5 * time.Second
	}
	c, err := net.DialTimeout("tcp", t.Addr, d)
	if err != nil {
		return nil, err
	}
	if err := handshake(c); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Secured reports whether c authenticates and encrypts every byte itself (TLS inside QUIC,
// bound to the pre-shared key on both sides), so that a second MAC on top adds nothing.
func Secured(c net.Conn) bool { _, ok := c.(interface{ secured() }); return ok }
