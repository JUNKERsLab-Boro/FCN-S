package mc

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"testing"
)

func appendVarInt(b []byte, v int) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b = append(b, c|0x80)
			continue
		}
		return append(b, c)
	}
}

// frame builds a length-prefixed frame: uncompressed (compressed=false) or with a data length (threshold 256).
func frame(compressed bool, id int, payload []byte) []byte {
	body := appendVarInt(nil, id)
	body = append(body, payload...)
	if compressed {
		if len(body) < 256 {
			body = append([]byte{0}, body...) // data length 0: sent uncompressed
		} else {
			var z bytes.Buffer
			w := zlib.NewWriter(&z)
			w.Write(body)
			w.Close()
			body = append(appendVarInt(nil, len(body)), z.Bytes()...)
		}
	}
	return append(appendVarInt(nil, len(body)), body...)
}

func handshake(proto, next int) []byte {
	b := appendVarInt(nil, proto)
	addr := "mc.example"
	b = appendVarInt(b, len(addr))
	b = append(b, addr...)
	b = binary.BigEndian.AppendUint16(b, 25565)
	b = appendVarInt(b, next)
	return frame(false, idHandshake, b)
}

func chunkPayload() []byte {
	p := make([]byte, 600)
	for i := range p {
		p[i] = byte(i * 7)
	}
	return p
}

// A full login -> configuration -> play walk for every supported protocol version.
func TestEverySupportedVersionTracksChunksOnly(t *testing.T) {
	for proto, ids := range supported {
		for _, compressed := range []bool{false, true} {
			tr := NewTracker(handshake(proto, 2))
			if tr.Off() {
				t.Fatalf("protocol %d: tracker off: %s", proto, tr.Reason)
			}
			if compressed {
				if tr.Frame(frame(false, idLoginCompression, appendVarInt(nil, 256))) {
					t.Fatalf("protocol %d: set compression cacheable", proto)
				}
			}
			if tr.Frame(frame(compressed, idLoginSuccess, make([]byte, 20))) {
				t.Fatalf("protocol %d: login success cacheable", proto)
			}
			// a packet that shares the chunk ID in the configuration state must not be cached
			if tr.Frame(frame(compressed, ids.chunk, chunkPayload())) {
				t.Fatalf("protocol %d: configuration-state packet cached", proto)
			}
			if tr.Frame(frame(compressed, ids.configFinish, nil)) {
				t.Fatalf("protocol %d: finish configuration cacheable", proto)
			}
			if !tr.Frame(frame(compressed, ids.chunk, chunkPayload())) {
				t.Fatalf("protocol %d compressed=%v: chunk frame not cacheable", proto, compressed)
			}
			other := ids.chunk + 1
			if other == ids.startConfigure {
				other++
			}
			if tr.Frame(frame(compressed, other, chunkPayload())) {
				t.Fatalf("protocol %d: non-chunk play packet cached", proto)
			}
			if tr.Frame(frame(compressed, ids.startConfigure, nil)) { // back to configuration
				t.Fatalf("protocol %d: start configuration cacheable", proto)
			}
			if tr.Frame(frame(compressed, ids.chunk, chunkPayload())) {
				t.Fatalf("protocol %d: chunk ID cached while back in configuration", proto)
			}
		}
	}
}

func TestUnsupportedAndStatusAreAlwaysPassthrough(t *testing.T) {
	for _, proto := range []int{47, 763, 776, 777, 0} {
		if tr := NewTracker(handshake(proto, 2)); !tr.Off() || tr.Reason == "" {
			t.Fatalf("protocol %d should be passthrough with a reason", proto)
		}
	}
	if tr := NewTracker(handshake(774, 1)); !tr.Off() {
		t.Fatal("status ping must be passthrough")
	}
	if tr := NewTracker(nil); !tr.Off() {
		t.Fatal("no handshake must be passthrough")
	}
	if !Supported(774) || Supported(776) {
		t.Fatal("Supported() wrong")
	}
}

// The table must keep the values FCN-S v1.0.0-rc1 shipped with for protocol 774.
func TestProtocol774UnchangedFromRC1(t *testing.T) {
	if supported[Protocol] != (versionIDs{0x2c, 0x74, 0x03, 0x2b, 59, 44}) {
		t.Fatalf("774 IDs changed: %+v", supported[Protocol])
	}
}

func TestEncryptionTurnsTrackingOffForGood(t *testing.T) {
	tr := NewTracker(handshake(767, 2))
	tr.Frame(frame(false, idLoginEncryption, make([]byte, 10)))
	if !tr.Off() {
		t.Fatal("encryption request must switch tracking off")
	}
}

func TestChunkPos(t *testing.T) {
	for proto, ids := range supported {
		for _, compressed := range []bool{false, true} {
			tr := NewTracker(handshake(proto, 2))
			if compressed {
				tr.Frame(frame(false, idLoginCompression, appendVarInt(nil, 256)))
			}
			tr.Frame(frame(compressed, idLoginSuccess, make([]byte, 20)))
			tr.Frame(frame(compressed, ids.configFinish, nil))
			for _, c := range [][2]int32{{0, 0}, {-3, 70000}, {-2147483648, 2147483647}, {12, -1}} {
				p := chunkPayload()
				binary.BigEndian.PutUint32(p, uint32(c[0]))
				binary.BigEndian.PutUint32(p[4:], uint32(c[1]))
				if !tr.Frame(frame(compressed, ids.chunk, p)) {
					t.Fatalf("protocol %d: chunk not cacheable", proto)
				}
				x, z, ok := tr.ChunkPos()
				if !ok || x != c[0] || z != c[1] {
					t.Fatalf("protocol %d compressed=%v: pos %d,%d ok=%v want %v", proto, compressed, x, z, ok, c)
				}
			}
			// a non-chunk packet has no position
			tr.Frame(frame(compressed, 0x01, chunkPayload()))
			if _, _, ok := tr.ChunkPos(); ok {
				t.Fatalf("protocol %d: position for a non-chunk packet", proto)
			}
		}
	}
}

func TestKeepAliveDetected(t *testing.T) {
	for proto, ids := range supported {
		for _, compressed := range []bool{false, true} {
			tr := NewTracker(handshake(proto, 2))
			if compressed {
				tr.Frame(frame(false, idLoginCompression, appendVarInt(nil, 256)))
			}
			tr.Frame(frame(compressed, idLoginSuccess, make([]byte, 20)))
			// in the configuration state the same ID is some other packet
			tr.Frame(frame(compressed, max(ids.keepAlive, 0)&0x7f, make([]byte, 8)))
			if tr.IsKeepAlive() {
				t.Fatalf("protocol %d: configuration packet taken for a keep alive", proto)
			}
			tr.Frame(frame(compressed, ids.configFinish, nil))
			kid := ids.keepAlive
			if kid < 0 {
				kid = 0x7e // a version whose Keep Alive ID is not known: any packet
			}
			tr.Frame(frame(compressed, kid, make([]byte, 8)))
			if want := ids.keepAlive >= 0; tr.IsKeepAlive() != want {
				t.Fatalf("protocol %d compressed=%v: keep alive detected=%v want %v", proto, compressed, tr.IsKeepAlive(), want)
			}
			tr.Frame(frame(compressed, ids.chunk, chunkPayload()))
			if tr.IsKeepAlive() {
				t.Fatalf("protocol %d: chunk taken for a keep alive", proto)
			}
		}
	}
}

func TestProbeInfo(t *testing.T) {
	for proto, ids := range supported {
		tr := NewTracker(handshake(proto, 2))
		tr.Frame(frame(false, idLoginCompression, appendVarInt(nil, 256)))
		tr.Frame(frame(true, idLoginSuccess, make([]byte, 20)))
		if tr.EnteredPlay() {
			t.Fatalf("protocol %d: play too early", proto)
		}
		tr.Frame(frame(true, ids.configFinish, nil))
		if !tr.EnteredPlay() {
			t.Fatalf("protocol %d: play not noticed", proto)
		}
		ping, pong, th, ok := tr.Probe()
		if ok != (ids.ping >= 0) || (ok && (ping != ids.ping || pong != ids.pong || th != 256)) {
			t.Fatalf("protocol %d: probe %d %d %d %v", proto, ping, pong, th, ok)
		}
		tr.Frame(frame(true, ids.chunk, chunkPayload()))
		if tr.EnteredPlay() {
			t.Fatalf("protocol %d: EnteredPlay stuck", proto)
		}
	}
}
