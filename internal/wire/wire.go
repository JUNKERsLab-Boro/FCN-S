// Package wire is the FCN-S tunnel protocol (version 2) between the gateway
// (VPS) and the origin (home). It is not compatible with FCN v2/v3/v4.
//
// One TCP connection per player connection. Handshake (pre-shared key):
//
//	gateway -> origin: "FCNS" | version u16 | gateway nonce [32] | cache epoch [16]
//	origin -> gateway: "FCNS" | version u16 | origin nonce [32] | HMAC(psk, "fcns-o" | nonces | epoch)
//	gateway -> origin: HMAC(psk, "fcns-g" | nonces | epoch)
//
// Then messages in both directions:
//
//	type u8 | payload length u32 | payload | MAC [16]
//
// MAC = first 16 bytes of HMAC-SHA256(direction key, message counter u64 |
// type | length | payload); the direction keys are derived from the psk and
// both nonces, the counter starts at 0 and counts messages in that
// direction, so a dropped, repeated, reordered or altered message fails.
// The tunnel runs inside WireGuard; this layer authenticates the peer and
// every instruction (which cached object to send), it does not encrypt.
package wire

import (
	"bufio"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Version is the newest tunnel version this build speaks. 2: BATCH,
	// multi-key STORED, deferred ACK. 3: DELTA, short references (L1 slots),
	// version negotiation (the lower of both sides is used; v1 is refused).
	Version    = 3
	MinVersion = 2
	MaxPayload = 8<<20 + 64
	macLen     = 16
)

// Message types.
const (
	TRaw    = 1 // application bytes, in order
	TRef    = 2 // origin->gateway: seq u64 | key [32] | length u32: send the cached object
	TData   = 3 // origin->gateway: seq u64 | key [32] | bytes: send and cache
	TAck    = 4 // gateway->origin: seq u64: every REF/DATA up to seq was delivered
	TWant   = 5 // gateway->origin: seq u64: the object of that REF is missing, send DATA
	TStored = 6 // gateway->origin: key [32]: now cached
	TClose  = 7 // no more application bytes from the sender
	// TBatch: origin->gateway: first seq u64 | items, in stream order; an
	// item is 0x01 | length uvarint | bytes (application bytes, like RAW) or
	// 0x02 | key [32] | length uvarint (a REF; the batch's REFs take
	// consecutive sequence numbers from first seq). Saves the per-message
	// header and MAC on the many small packets between chunks.
	TBatch = 8
	// TDelta (v3), origin->gateway: seq u64 | key [32] | base key [32] | mode u8
	// | delta: the object with that key is the base object (which the gateway
	// holds) changed by the delta (see package delta). Mode DeltaFrame applies
	// the delta to the base frame's bytes; mode DeltaPacket to the base
	// frame's uncompressed packet, and the result is compressed again the way
	// Paper does (libdeflate level 6) to give the exact frame. Like a REF it takes the next
	// sequence number, stays held at the origin until acknowledged and is
	// answered by WANT (then DATA) if the base is missing or the result does
	// not hash to key.
	TDelta = 9
	// TProbe (v3), origin->gateway, once when the play state starts: ping ID
	// uvarint | pong ID uvarint | compression threshold+1 u32 (0: none). It lets
	// the gateway send Ping packets to the player and recognise the Pong answers
	// (which it removes from the stream before the server sees them) to measure
	// the line.
	TProbe = 10
	// Experimental priority connection (F9A7, off unless both ends configure it).
	// TPrio: origin->gateway on the priority connection: barrier u64 | one Keep Alive frame.
	// TPrioOpen: token [16]; origin->gateway on the tunnel, then gateway->origin as the
	// first message of the priority connection.
	// TPrioEnd: origin->gateway on the tunnel: count u64 of TPrio messages that must have
	// arrived before what follows (the stream is leaving the play state or ending).
	TPrio     = 11
	TPrioOpen = 12
	TPrioEnd  = 13
)

// TDelta modes.
const (
	DeltaFrame  = 0
	DeltaPacket = 1
)

// L1Slots is the size of the per-connection short-reference table (v3).
const L1Slots = 1024

// Batch item kinds.
const (
	ItemRaw = 1
	ItemRef = 2
	// ItemShortRef (v3): slot uvarint | tag [4] (the first 4 bytes of the
	// object's key, a guard against a table that is out of step: a mismatch
	// is answered with WANT, never with another object). The slot is the number the object got
	// when it was last sent in full on this connection (DATA, DELTA or a
	// full REF, counted in stream order by both sides, modulo L1Slots); the
	// batch's REFs, short or full, take consecutive sequence numbers.
	ItemShortRef = 3
	// ItemPrio (v3): like ItemRaw (one whole frame, a Keep Alive) but the
	// gateway may deliver it ahead of bulk frames still waiting for the
	// player's connection.
	ItemPrio = 4
)

// BatchItem is one decoded item of a BATCH message.
type BatchItem struct {
	Ref   bool
	Prio  bool     // raw bytes that may jump the queue (ItemPrio)
	Short bool     // Ref only: Slot names the object, Key and N are unset
	Slot  uint64   // Short only
	Tag   [4]byte  // Short only
	Seq   uint64   // Ref only
	Key   [32]byte // Ref only
	N     int      // Ref only: object length
	Data  []byte   // raw bytes (aliases the payload)
}

// AppendRawItem / AppendRefItem build a BATCH payload (after an 8-byte
// first-seq header).
func AppendRawItem(b, data []byte) []byte {
	b = append(b, ItemRaw)
	b = binary.AppendUvarint(b, uint64(len(data)))
	return append(b, data...)
}

func AppendPrioItem(b, data []byte) []byte {
	b = append(b, ItemPrio)
	b = binary.AppendUvarint(b, uint64(len(data)))
	return append(b, data...)
}

func AppendShortRefItem(b []byte, slot uint64, tag [4]byte) []byte {
	b = append(b, ItemShortRef)
	b = binary.AppendUvarint(b, slot)
	return append(b, tag[:]...)
}

func AppendRefItem(b []byte, key [32]byte, n int) []byte {
	b = append(b, ItemRef)
	b = append(b, key[:]...)
	return binary.AppendUvarint(b, uint64(n))
}

// ParseBatch decodes a BATCH payload. maxRef bounds a referenced object's
// length. Empty items, unknown kinds and truncated items are errors.
func ParseBatch(p []byte, maxRef int) ([]BatchItem, error) {
	return ParseBatchV(p, maxRef, 2)
}

// ParseBatchV is ParseBatch for tunnel version ver (short references need 3).
func ParseBatchV(p []byte, maxRef int, ver int) ([]BatchItem, error) {
	if len(p) < 8 {
		return nil, ErrProtocol
	}
	seq := binary.BigEndian.Uint64(p)
	p = p[8:]
	var items []BatchItem
	for len(p) > 0 {
		kind := p[0]
		p = p[1:]
		switch kind {
		case ItemRaw:
			n, k := binary.Uvarint(p)
			if k <= 0 || n == 0 || n > uint64(len(p)-k) {
				return nil, ErrProtocol
			}
			items = append(items, BatchItem{Data: p[k : k+int(n)]})
			p = p[k+int(n):]
		case ItemRef:
			if len(p) < 32 {
				return nil, ErrProtocol
			}
			var it BatchItem
			it.Ref, it.Seq = true, seq
			copy(it.Key[:], p)
			n, k := binary.Uvarint(p[32:])
			if k <= 0 || n == 0 || n > uint64(maxRef) {
				return nil, ErrProtocol
			}
			it.N = int(n)
			items = append(items, it)
			p = p[32+k:]
			seq++
		case ItemPrio:
			if ver < 3 {
				return nil, ErrProtocol
			}
			n, k := binary.Uvarint(p)
			if k <= 0 || n == 0 || n > uint64(len(p)-k) {
				return nil, ErrProtocol
			}
			items = append(items, BatchItem{Prio: true, Data: p[k : k+int(n)]})
			p = p[k+int(n):]
		case ItemShortRef:
			if ver < 3 {
				return nil, ErrProtocol
			}
			slot, k := binary.Uvarint(p)
			if k <= 0 || slot >= L1Slots || len(p) < k+4 {
				return nil, ErrProtocol
			}
			it := BatchItem{Ref: true, Short: true, Slot: slot, Seq: seq}
			copy(it.Tag[:], p[k:])
			items = append(items, it)
			p = p[k+4:]
			seq++
		default:
			return nil, ErrProtocol
		}
	}
	if len(items) == 0 {
		return nil, ErrProtocol
	}
	return items, nil
}

var (
	magic       = []byte("FCNS")
	ErrAuth     = errors.New("wire: authentication failed")
	ErrProtocol = errors.New("wire: protocol error")
	ErrTooLarge = errors.New("wire: message too large")
)

// HandshakeTimeout is the default limit for a whole handshake.
const HandshakeTimeout = 10 * time.Second

// Keys of one connection.
type Keys struct {
	Send, Recv []byte
	Version    int // negotiated tunnel version
}

func mac(key []byte, parts ...[]byte) []byte {
	m := hmac.New(sha256.New, key)
	for _, p := range parts {
		m.Write(p)
	}
	return m.Sum(nil)
}

func derive(psk, nG, nO, epoch []byte, ver int) (g2o, o2g, tagO, tagG []byte) {
	if ver >= 3 { // bind the negotiated version, so it cannot be downgraded in flight
		epoch = append(append([]byte(nil), epoch...), byte(ver))
	}
	g2o = mac(psk, []byte("fcns-g2o"), nG, nO, epoch)
	o2g = mac(psk, []byte("fcns-o2g"), nG, nO, epoch)
	tagO = mac(psk, []byte("fcns-o"), nG, nO, epoch)
	tagG = mac(psk, []byte("fcns-g"), nG, nO, epoch)
	return
}

func hello(ver int, nonce, tail []byte) []byte {
	b := append([]byte(nil), magic...)
	b = binary.BigEndian.AppendUint16(b, uint16(ver))
	b = append(b, nonce...)
	return append(b, tail...)
}

func readHello(r io.Reader, tailLen int) (ver int, nonce, tail []byte, err error) {
	b := make([]byte, 4+2+32+tailLen)
	if _, err := io.ReadFull(r, b); err != nil {
		return 0, nil, nil, err
	}
	if string(b[:4]) != string(magic) {
		return 0, nil, nil, fmt.Errorf("%w: not an FCN-S peer", ErrProtocol)
	}
	v := int(binary.BigEndian.Uint16(b[4:]))
	if v < MinVersion {
		return 0, nil, nil, fmt.Errorf("%w: peer speaks version %d, the oldest supported is %d", ErrProtocol, v, MinVersion)
	}
	return v, b[6:38], b[38:], nil
}

// ClientHandshake runs the gateway side. epoch identifies the gateway's
// cache (a new cache gets a new epoch).
func ClientHandshake(c net.Conn, psk []byte, epoch [16]byte, timeout time.Duration) (Keys, error) {
	return ClientHandshakeV(c, psk, epoch, timeout, Version)
}

// ClientHandshakeV is ClientHandshake offering at most tunnel version maxVer.
func ClientHandshakeV(c net.Conn, psk []byte, epoch [16]byte, timeout time.Duration, maxVer int) (Keys, error) {
	c.SetDeadline(time.Now().Add(timeout))
	defer c.SetDeadline(time.Time{})
	nG := make([]byte, 32)
	rand.Read(nG)
	if _, err := c.Write(hello(maxVer, nG, epoch[:])); err != nil {
		return Keys{}, err
	}
	ver, nO, tag, err := readHello(c, 32)
	if err != nil {
		return Keys{}, err
	}
	if ver > maxVer {
		return Keys{}, fmt.Errorf("%w: peer chose version %d, offered at most %d", ErrProtocol, ver, maxVer)
	}
	g2o, o2g, tagO, tagG := derive(psk, nG, nO, epoch[:], ver)
	if !hmac.Equal(tag, tagO) {
		return Keys{}, ErrAuth
	}
	if _, err := c.Write(tagG); err != nil {
		return Keys{}, err
	}
	return Keys{Send: g2o, Recv: o2g, Version: ver}, nil
}

// ServerHandshake runs the origin side and returns the gateway's epoch.
func ServerHandshake(c net.Conn, psk []byte, timeout time.Duration) (Keys, [16]byte, error) {
	return ServerHandshakeV(c, psk, timeout, Version)
}

// ServerHandshakeV is ServerHandshake speaking at most tunnel version maxVer.
func ServerHandshakeV(c net.Conn, psk []byte, timeout time.Duration, maxVer int) (Keys, [16]byte, error) {
	var epoch [16]byte
	c.SetDeadline(time.Now().Add(timeout))
	defer c.SetDeadline(time.Time{})
	gv, nG, ep, err := readHello(c, 16)
	if err != nil {
		return Keys{}, epoch, err
	}
	ver := min(gv, maxVer)
	copy(epoch[:], ep)
	nO := make([]byte, 32)
	rand.Read(nO)
	g2o, o2g, tagO, tagG := derive(psk, nG, nO, epoch[:], ver)
	if _, err := c.Write(hello(ver, nO, tagO)); err != nil {
		return Keys{}, epoch, err
	}
	got := make([]byte, 32)
	if _, err := io.ReadFull(c, got); err != nil {
		return Keys{}, epoch, err
	}
	if !hmac.Equal(got, tagG) {
		return Keys{}, epoch, ErrAuth
	}
	return Keys{Send: o2g, Recv: g2o, Version: ver}, epoch, nil
}

// Writer sends authenticated messages; safe for concurrent use.
type Writer struct {
	mu  sync.Mutex
	w   *bufio.Writer
	key []byte
	n   uint64
	err error
	// Count, if set, accumulates the bytes written per message type,
	// header and MAC included (measurement only).
	Count *[TypeCount]atomic.Uint64
}

// TypeCount bounds message type numbers (for counters).
const TypeCount = 16

// Overhead is the framing cost of one message: type, length and MAC.
const Overhead = 5 + macLen

// NewWriter returns a writer that authenticates every message with key. A nil key leaves
// the MAC out: only for a connection that authenticates its bytes itself (QUIC); the
// other side must do the same.
func NewWriter(w io.Writer, key []byte) *Writer {
	return &Writer{w: bufio.NewWriterSize(w, 64<<10), key: key}
}

// Send writes one message whose payload is the concatenation of parts, and
// flushes it.
func (w *Writer) Send(typ byte, parts ...[]byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	if n > MaxPayload {
		return ErrTooLarge
	}
	var h [5]byte
	h[0] = typ
	binary.BigEndian.PutUint32(h[1:], uint32(n))
	var ctr [8]byte
	binary.BigEndian.PutUint64(ctr[:], w.n)
	w.w.Write(h[:])
	for _, p := range parts {
		w.w.Write(p)
	}
	if w.key != nil {
		w.w.Write(mac(w.key, append([][]byte{ctr[:], h[:]}, parts...)...)[:macLen])
	}
	w.n++
	if w.Count != nil && int(typ) < TypeCount {
		w.Count[typ].Add(uint64(Overhead + n))
	}
	if w.err = w.w.Flush(); w.err != nil {
		return w.err
	}
	return nil
}

// Reader reads and checks messages; not safe for concurrent use.
type Reader struct {
	r   *bufio.Reader
	key []byte
	n   uint64
}

func NewReader(r io.Reader, key []byte) *Reader {
	return &Reader{r: bufio.NewReaderSize(r, 64<<10), key: key}
}

// Buffered reports bytes already received but not yet returned.
func (r *Reader) Buffered() int { return r.r.Buffered() }

// Next returns the next message. The payload is freshly allocated.
func (r *Reader) Next() (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r.r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > MaxPayload {
		return 0, nil, ErrTooLarge
	}
	tail := macLen
	if r.key == nil {
		tail = 0
	}
	p := make([]byte, int(n)+tail)
	if _, err := io.ReadFull(r.r, p); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	if r.key == nil {
		return h[0], p, nil
	}
	var ctr [8]byte
	binary.BigEndian.PutUint64(ctr[:], r.n)
	want := mac(r.key, ctr[:], h[:], p[:n])[:macLen]
	if !hmac.Equal(want, p[n:]) {
		return 0, nil, ErrAuth
	}
	r.n++
	return h[0], p[:n], nil
}

// Ref / Data payload helpers.

func RefPayload(seq uint64, key [32]byte, n int) []byte {
	b := binary.BigEndian.AppendUint64(nil, seq)
	b = append(b, key[:]...)
	return binary.BigEndian.AppendUint32(b, uint32(n))
}

func ParseRef(p []byte) (seq uint64, key [32]byte, n int, err error) {
	if len(p) != 8+32+4 {
		return 0, key, 0, ErrProtocol
	}
	copy(key[:], p[8:40])
	return binary.BigEndian.Uint64(p), key, int(binary.BigEndian.Uint32(p[40:])), nil
}

func DataHeader(seq uint64, key [32]byte) []byte {
	return append(binary.BigEndian.AppendUint64(nil, seq), key[:]...)
}

func ParseData(p []byte) (seq uint64, key [32]byte, body []byte, err error) {
	if len(p) < 8+32 {
		return 0, key, nil, ErrProtocol
	}
	copy(key[:], p[8:40])
	return binary.BigEndian.Uint64(p), key, p[40:], nil
}

func SeqPayload(seq uint64) []byte { return binary.BigEndian.AppendUint64(nil, seq) }

func ParseSeq(p []byte) (uint64, error) {
	if len(p) != 8 {
		return 0, ErrProtocol
	}
	return binary.BigEndian.Uint64(p), nil
}

// DeltaHeader / ParseDelta build and read a TDelta payload (the delta bytes follow the header).
func DeltaHeader(seq uint64, key, base [32]byte, mode byte) []byte {
	b := binary.BigEndian.AppendUint64(nil, seq)
	b = append(b, key[:]...)
	b = append(b, base[:]...)
	return append(b, mode)
}

func ParseDelta(p []byte) (seq uint64, key, base [32]byte, mode byte, d []byte, err error) {
	if len(p) < 8+64+1 || p[72] > DeltaPacket {
		return 0, key, base, 0, nil, ErrProtocol
	}
	copy(key[:], p[8:40])
	copy(base[:], p[40:72])
	return binary.BigEndian.Uint64(p), key, base, p[72], p[73:], nil
}

// ProbePayload / ParseProbe build and read a TProbe payload.
func ProbePayload(ping, pong, threshold int) []byte {
	b := binary.AppendUvarint(nil, uint64(ping))
	b = binary.AppendUvarint(b, uint64(pong))
	return binary.BigEndian.AppendUint32(b, uint32(threshold+1))
}

func ParseProbe(p []byte) (ping, pong, threshold int, err error) {
	a, n := binary.Uvarint(p)
	if n <= 0 || a > 0x7f {
		return 0, 0, 0, ErrProtocol
	}
	p = p[n:]
	b, m := binary.Uvarint(p)
	if m <= 0 || b > 0x7f || len(p) != m+4 {
		return 0, 0, 0, ErrProtocol
	}
	return int(a), int(b), int(binary.BigEndian.Uint32(p[m:])) - 1, nil
}
