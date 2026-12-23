// Package mc reads plaintext Minecraft Java protocol frames and tracks just
// enough of the connection state to tell which server->client packets may be
// cached: chunk data (Chunk Data and Update Light) in the play state. Every
// other packet, every state other than play, any other protocol version and
// any stream that does not parse (encryption, garbage) is never cacheable.
//
// Packet IDs are for protocol 774 (Minecraft 1.21.11), from minecraft-data.
package mc

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"errors"
	"io"

	"fcns/internal/zl"
)

// Protocol is the only protocol version whose chunks are cached.
// Protocol is the protocol version FCN-S v1.0.0-rc1 was built for (Minecraft 1.21.11).
const Protocol = 774

// Packet IDs that are the same in every supported protocol version (login state).
const (
	idHandshake        = 0x00 // handshake, c->s
	idLoginEncryption  = 0x01 // login, s->c: the stream will be encrypted
	idLoginSuccess     = 0x02 // login, s->c
	idLoginCompression = 0x03 // login, s->c
)

// versionIDs are the server->client packet IDs that differ by protocol version.
type versionIDs struct {
	chunk          int // play: Chunk Data and Update Light
	startConfigure int // play: Start Configuration
	configFinish   int // configuration: Finish Configuration
	keepAlive      int // play: Keep Alive (clientbound); -1: not known for this version, never prioritised
	ping, pong     int // play: Ping (clientbound) and Pong (serverbound), for the gateway's line probes; -1: not known
}

// supported lists the client protocol versions the tracker understands (1.20.2 to 26.1.x).
// Source: PrismarineJS minecraft-data protocol tables (packet_map_chunk, packet_start_configuration,
// packet_finish_configuration). Protocol 774 (1.21.11) is the version FCN-S v1.0.0-rc1 was written and tested for.
// Other versions reach the origin when ViaVersion on the Paper server translates for older/newer clients;
// the stream then uses the client's protocol. Anything not listed (for example 776/777) stays passthrough.
var supported = map[int]versionIDs{
	764: {0x25, 0x65, 0x02, 0x24, 51, 35}, // 1.20.2
	765: {0x25, 0x67, 0x02, 0x24, 51, 36}, // 1.20.3 / 1.20.4
	766: {0x27, 0x69, 0x03, 0x26, 53, 39}, // 1.20.5 / 1.20.6
	767: {0x27, 0x69, 0x03, 0x26, 53, 39}, // 1.21 / 1.21.1
	768: {0x28, 0x70, 0x03, 0x27, 55, 41}, // 1.21.2 / 1.21.3
	769: {0x28, 0x70, 0x03, 0x27, 55, 43}, // 1.21.4
	770: {0x27, 0x6f, 0x03, 0x26, 54, 43}, // 1.21.5
	771: {0x27, 0x6f, 0x03, 0x26, 54, 44}, // 1.21.6
	772: {0x27, 0x6f, 0x03, 0x26, 54, 44}, // 1.21.7 / 1.21.8
	773: {0x2c, 0x74, 0x03, 0x2b, 59, 44}, // 1.21.9 / 1.21.10
	774: {0x2c, 0x74, 0x03, 0x2b, 59, 44}, // 1.21.11
	775: {0x2d, 0x76, 0x03, -1, -1, -1},   // 26.1.x
}

// Supported reports whether connections speaking this client protocol are tracked.
func Supported(protocol int) bool { _, ok := supported[protocol]; return ok }

// MaxFrame bounds a frame (length prefix included): Minecraft's packet
// length is a VarInt of at most 3 bytes (2,097,151).
const MaxFrame = 2097151 + 3

var (
	ErrVarInt    = errors.New("mc: bad VarInt")
	ErrFrameSize = errors.New("mc: frame too large")
)

// ReadVarInt reads a non-negative VarInt of at most 5 bytes.
func ReadVarInt(r io.ByteReader) (int, int, error) {
	v := uint32(0)
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, i, err
		}
		v |= uint32(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			if int32(v) < 0 {
				return 0, i + 1, ErrVarInt
			}
			return int(v), i + 1, nil
		}
	}
	return 0, 5, ErrVarInt
}

func varIntAt(b []byte) (int, int, error) {
	return ReadVarInt(bytes.NewReader(b))
}

// ReadFrame reads one frame (length prefix and body) and returns it whole.
func ReadFrame(r *bufio.Reader) ([]byte, error) {
	var pre [5]byte
	n := 0
	length := uint32(0)
	for {
		b, err := r.ReadByte()
		if err != nil {
			if n > 0 && err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		pre[n] = b
		length |= uint32(b&0x7f) << (7 * n)
		n++
		if b&0x80 == 0 {
			break
		}
		if n == 3 { // longer than Minecraft allows
			return nil, ErrFrameSize
		}
	}
	if length == 0 || int(length)+n > MaxFrame {
		return nil, ErrFrameSize
	}
	f := make([]byte, n+int(length))
	copy(f, pre[:n])
	if _, err := io.ReadFull(r, f[n:]); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return f, nil
}

// Handshake parses the first client->server frame.
func Handshake(frame []byte) (protocol, next int, err error) {
	_, n, err := varIntAt(frame)
	if err != nil {
		return 0, 0, err
	}
	r := bytes.NewReader(frame[n:])
	id, _, err := ReadVarInt(r)
	if err != nil || id != idHandshake {
		return 0, 0, errors.New("mc: not a handshake")
	}
	if protocol, _, err = ReadVarInt(r); err != nil {
		return 0, 0, err
	}
	addrLen, _, err := ReadVarInt(r)
	if err != nil || addrLen > 255*4 || addrLen > r.Len() {
		return 0, 0, errors.New("mc: bad handshake address")
	}
	r.Seek(int64(addrLen)+2, io.SeekCurrent) // address and port
	if next, _, err = ReadVarInt(r); err != nil {
		return 0, 0, err
	}
	return protocol, next, nil
}

type state int

const (
	stLogin state = iota
	stConfig
	stPlay
	stOff // passthrough for good: status, other versions, encryption, parse errors
)

// Tracker follows the server->client stream of one connection.
type Tracker struct {
	st          state
	compressed  bool
	threshold   int // compression threshold (when compressed)
	ids         versionIDs
	zr          io.ReadCloser
	head        [24]byte
	pkt         []byte // the last compressed frame's whole packet, if it was inflated (libdeflate builds); valid until the next Frame
	buf         []byte // storage for pkt
	headN       int    // bytes of the last packet's (inflated) start kept in head
	Reason      string // why caching was turned off, if it was
	lastChunk   bool   // last Frame() saw Chunk Data (diagnostics)
	lastKeep    bool   // last Frame() saw a play Keep Alive
	enteredPlay bool   // last Frame() was the one that started the play state
}

// NewTracker starts from the client's handshake frame. Only a login to
// protocol 774 is tracked; anything else is passthrough from the start.
func NewTracker(handshake []byte) *Tracker {
	t := &Tracker{st: stOff}
	proto, next, err := Handshake(handshake)
	switch {
	case err != nil:
		t.Reason = "handshake: " + err.Error()
	case next != 2 && next != 3:
		t.Reason = "not a login (status ping)"
	default:
		ids, ok := supported[proto]
		if !ok {
			t.Reason = "protocol version not supported for caching"
			break
		}
		t.ids, t.st = ids, stLogin
	}
	return t
}

// Off reports whether this stream is passthrough for good.
func (t *Tracker) Off() bool { return t.st == stOff }

func (t *Tracker) off(why string) bool {
	t.st, t.Reason = stOff, why
	return false
}

// packetID returns the packet ID inside a frame, inflating only the first
// bytes when the frame is compressed.
func (t *Tracker) packetID(frame []byte) (int, error) {
	_, n, err := varIntAt(frame)
	if err != nil {
		return 0, err
	}
	body := frame[n:]
	if !t.compressed {
		t.headN = copy(t.head[:], body)
		id, _, err := varIntAt(body)
		return id, err
	}
	dataLen, m, err := varIntAt(body)
	if err != nil {
		return 0, err
	}
	if dataLen == 0 {
		t.headN = copy(t.head[:], body[m:])
		id, _, err := varIntAt(body[m:])
		return id, err
	}
	t.pkt = nil
	if zl.Available() && dataLen >= 64 && dataLen <= 8<<20 {
		// libdeflate inflates a whole chunk packet faster than the standard library
		// decodes the first few bytes of it, and the packet is wanted later anyway
		if out, err := zl.InflateInto(t.buf, body[m:], dataLen); err == nil {
			t.buf, t.pkt = out, out
			t.headN = copy(t.head[:], out)
			id, _, err := varIntAt(out)
			return id, err
		}
	}
	src := bytes.NewReader(body[m:])
	if t.zr == nil {
		if t.zr, err = zlib.NewReader(src); err != nil {
			return 0, err
		}
	} else if err := t.zr.(zlib.Resetter).Reset(src, nil); err != nil {
		return 0, err
	}
	k, err := io.ReadAtLeast(t.zr, t.head[:], 1)
	if err != nil && k == 0 {
		return 0, err
	}
	// a short read is fine for the ID, but the coordinates need more
	if k < len(t.head) {
		if more, _ := io.ReadFull(t.zr, t.head[k:]); more > 0 {
			k += more
		}
	}
	t.headN = k
	id, _, err := varIntAt(t.head[:k])
	return id, err
}

// Frame inspects one server->client frame (in order) and reports whether it
// may be cached. It never modifies the frame.
func (t *Tracker) Frame(frame []byte) bool {
	t.lastChunk = false
	t.lastKeep = false
	t.enteredPlay = false
	t.pkt = nil
	if t.st == stOff {
		return false
	}
	id, err := t.packetID(frame)
	if err != nil {
		return t.off("unparsable frame")
	}
	switch t.st {
	case stLogin:
		switch id {
		case idLoginEncryption:
			return t.off("encrypted connection")
		case idLoginCompression:
			th, err := compressionThreshold(frame)
			if err != nil {
				return t.off("bad Set Compression")
			}
			t.compressed = th >= 0 // a negative threshold turns compression off
			t.threshold = th
		case idLoginSuccess:
			t.st = stConfig
		}
		return false
	case stConfig:
		if id == t.ids.configFinish {
			t.st = stPlay
			t.enteredPlay = true
		}
		return false
	case stPlay:
		switch id {
		case t.ids.startConfigure:
			t.st = stConfig
			return false
		case t.ids.chunk:
			t.lastChunk = true
			return true
		case t.ids.keepAlive:
			t.lastKeep = t.ids.keepAlive >= 0
		}
	}
	return false
}

// compressionThreshold reads Set Compression's threshold (sent uncompressed).
func compressionThreshold(frame []byte) (int, error) {
	_, n, err := varIntAt(frame)
	if err != nil {
		return 0, err
	}
	r := bytes.NewReader(frame[n:])
	if _, _, err := ReadVarInt(r); err != nil { // packet ID
		return 0, err
	}
	v := uint32(0)
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		v |= uint32(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return int(int32(v)), nil // VarInt is signed here
		}
	}
	return 0, ErrVarInt
}

// Frame2IsChunk reports whether the last Frame() call was Chunk Data (diagnostics).
func (t *Tracker) Frame2IsChunk() bool { return t.lastChunk }

// ChunkPos returns the chunk coordinates of the Chunk Data packet that the
// last Frame() call reported (the packet starts with its chunk X and Z as
// big-endian int32s). ok is false for any other packet.
func (t *Tracker) ChunkPos() (x, z int32, ok bool) {
	if !t.lastChunk {
		return 0, 0, false
	}
	_, n, err := varIntAt(t.head[:t.headN])
	if err != nil || t.headN < n+8 {
		return 0, 0, false
	}
	b := t.head[n : n+8]
	x = int32(uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]))
	z = int32(uint32(b[4])<<24 | uint32(b[5])<<16 | uint32(b[6])<<8 | uint32(b[7]))
	return x, z, true
}

// Unpack returns the packet bytes (ID and fields) of a frame in the
// compressed protocol whose body is a zlib stream (data length > 0). ok is
// false for anything else, including a stream that is not exactly the
// announced length.
func Unpack(frame []byte) (pkt []byte, ok bool) {
	l, n, err := varIntAt(frame)
	if err != nil || l <= 0 || n+l != len(frame) {
		return nil, false
	}
	body := frame[n:]
	dl, m, err := varIntAt(body)
	if err != nil || dl <= 0 || dl > 8<<20 {
		return nil, false
	}
	pkt, err = zl.Inflate(body[m:], dl)
	return pkt, err == nil
}

// Pack builds the compressed-protocol frame of a packet the way Paper does
// (libdeflate level 6), or fails if that is not built in. Pack(Unpack(f)) is
// f when f came from such a compressor.
func Pack(pkt []byte) ([]byte, error) {
	z, err := zl.Compress(pkt)
	if err != nil {
		return nil, err
	}
	body := putVarInt(nil, len(pkt))
	body = append(body, z...)
	return append(putVarInt(nil, len(body)), body...), nil
}

func putVarInt(b []byte, v int) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

// IsKeepAlive reports whether the last Frame() call was a play-state Keep
// Alive: a tiny packet the client must answer in time (Paper disconnects
// after 30 s), which may safely be delivered ahead of queued bulk packets.
func (t *Tracker) IsKeepAlive() bool { return t.lastKeep }

// Packet returns the uncompressed packet (ID and fields) of the last Frame()
// call when it was inflated as a whole, else nil. It is overwritten by the next
// Frame call.
func (t *Tracker) Packet() []byte { return t.pkt }

// InPlay reports whether the stream is in the play state.
func (t *Tracker) InPlay() bool { return t.st == stPlay }

// EnteredPlay reports whether the last Frame() call was Finish Configuration,
// after which the stream is in the play state.
func (t *Tracker) EnteredPlay() bool { return t.enteredPlay }

// Probe describes the packets the gateway may use to measure the player's line:
// the clientbound Ping and serverbound Pong IDs of this protocol version and the
// compression threshold (-1: none). ok is false if the version has none known.
func (t *Tracker) Probe() (ping, pong, threshold int, ok bool) {
	if t.ids.ping < 0 || t.ids.pong < 0 {
		return 0, 0, 0, false
	}
	th := -1
	if t.compressed {
		th = t.threshold
	}
	return t.ids.ping, t.ids.pong, th, true
}
