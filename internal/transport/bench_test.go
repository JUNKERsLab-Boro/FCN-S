package transport

import (
	"io"
	"net"
	"testing"
)

// One session's bulk throughput over loopback, 64 KiB writes (compare -cpuprofile runs).
func BenchmarkBulk(b *testing.B) {
	for _, cc := range []string{BBR, Reno, "tcp"} {
		b.Run(cc, func(b *testing.B) {
			var l net.Listener
			var d Dialer
			if cc == "tcp" {
				l, _ = net.Listen("tcp", "127.0.0.1:0")
				defer l.Close()
				d = &TCP{Addr: l.Addr().String()}
			} else {
				s, err := Listen("127.0.0.1:0", Options{PSK: psk, Congestion: cc})
				if err != nil {
					b.Fatal(err)
				}
				defer s.Close()
				c, err := NewClient(ClientOptions{Addr: s.Addr().String(), Options: Options{PSK: psk, Congestion: cc}})
				if err != nil {
					b.Fatal(err)
				}
				defer c.Close()
				l, d = s.Sessions(), c
			}
			const n = 64 << 10
			go func() {
				c, err := l.Accept()
				if err != nil {
					return
				}
				buf := make([]byte, n)
				for {
					if _, err := c.Write(buf); err != nil {
						return
					}
				}
			}()
			c, err := d.Dial(func(c net.Conn) error { _, err := c.Write([]byte("x")); return err })
			if err != nil {
				b.Fatal(err)
			}
			defer c.Close()
			b.SetBytes(n)
			b.ResetTimer()
			if _, err := io.CopyN(io.Discard, c, int64(b.N)*n); err != nil {
				b.Fatal(err)
			}
		})
	}
}
