package relay

import (
	"io"
	"net"
	"sync"
	"testing"
)

// tagProxy takes the 8-byte tag off each connection, records it and forwards the rest.
func tagProxy(t *testing.T, addr string, mu *sync.Mutex, tags *[]string) net.Listener {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer a.Close()
				tag := make([]byte, 8)
				if _, err := io.ReadFull(a, tag); err != nil {
					return
				}
				mu.Lock()
				*tags = append(*tags, string(tag))
				mu.Unlock()
				b, err := net.Dial("tcp", addr)
				if err != nil {
					return
				}
				defer b.Close()
				go func() { io.Copy(a, b); a.Close() }()
				io.Copy(b, a)
			}()
		}
	}()
	return ln
}

// With MuxTag the two connections of a session start with the same tag, sessions differ.
func TestPrioMuxTag(t *testing.T) {
	r := prioRig(t)
	var mu sync.Mutex
	var main, prio []string
	r.stopGateway()
	realPrio, realMain := r.prioLn, r.originLn
	r.prioLn, r.originLn = tagProxy(t, realPrio.Addr().String(), &mu, &prio), tagProxy(t, realMain.Addr().String(), &mu, &main)
	r.muxTag = true
	r.startGateway()
	defer func() { r.prioLn, r.originLn = realPrio, realMain }()
	r.srv.setScript(many(3, 250e6))
	r.login()
	r.login()
	mu.Lock()
	defer mu.Unlock()
	if len(main) != 2 || len(prio) != 2 || main[0] != prio[0] || main[1] != prio[1] || main[0] == main[1] {
		t.Fatalf("tags: tunnel %x, priority %x", main, prio)
	}
}
