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
)

// Protocol is the only protocol version whose chunks are cached.
const Protocol = 774

// Packet IDs (protocol 774).
const (
	idHandshake          = 0x00 // handshake, c->s
	idLoginEncryption    = 0x01 // login, s->c: the stream will be encrypted
	idLoginSuccess       = 0x02 // login, s->c
	idLoginCompression   = 0x03 // login, s->c
	idConfigFinish       = 0x03 // configuration, s->c
	idPlayChunk          = 0x2c // play, s->c: Chunk Data and Update Light
	idPlayStartConfigure = 0x74 // play, s->c
)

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
	st         state
	compressed bool
	zr         io.ReadCloser
	head       [8]byte
	Reason     string // why caching was turned off, if it was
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
	case proto != Protocol:
		t.Reason = "protocol version not supported for caching"
	default:
		t.st = stLogin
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
		id, _, err := varIntAt(body)
		return id, err
	}
	dataLen, m, err := varIntAt(body)
	if err != nil {
		return 0, err
	}
	if dataLen == 0 {
		id, _, err := varIntAt(body[m:])
		return id, err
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
	id, _, err := varIntAt(t.head[:k])
	return id, err
}

// Frame inspects one server->client frame (in order) and reports whether it
// may be cached. It never modifies the frame.
func (t *Tracker) Frame(frame []byte) bool {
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
		case idLoginSuccess:
			t.st = stConfig
		}
		return false
	case stConfig:
		if id == idConfigFinish {
			t.st = stPlay
		}
		return false
	case stPlay:
		switch id {
		case idPlayStartConfigure:
			t.st = stConfig
			return false
		case idPlayChunk:
			return true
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
