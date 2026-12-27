package relay

import (
	"encoding/binary"
	"math"
	"sync"
	"time"
)

// ---------- probes: Ping to the player, Pong back ----------

// probeMagic marks the IDs of the Ping packets the gateway sends: the high
// bits are fixed, the low 20 bits count up. A Pong with such an ID is ours;
// every other Pong (the server's own) passes through untouched.
const probeMagic = 0x46000000

func isProbeID(id uint32) bool { return id&0xFFF00000 == probeMagic }

// serverFilter reads the player->server byte stream as frames and removes the
// Pong answers to the gateway's probes (the server never sent those Pings and
// must not see the answers). It starts counting frames at the first byte of
// the connection, so it is always on a frame boundary; until armed it only
// counts. Anything it cannot parse switches it off for good (pass-through).
type serverFilter struct {
	mu        sync.Mutex
	armed     bool
	pong      int
	threshold int // -1: no compression
	off       bool
	hdr       []byte // length varint bytes of the frame being started
	left      int    // body bytes still to pass through
	small     []byte // header+body of a short frame held until complete
	want      int    // body length of the held frame
}

func (f *serverFilter) arm(pong, threshold int) {
	f.mu.Lock()
	f.armed, f.pong, f.threshold = true, pong, threshold
	f.mu.Unlock()
}

// Filter returns in without the probe Pongs; onPong gets each probe ID seen.
func (f *serverFilter) Filter(in []byte, onPong func(id uint32)) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.off {
		return in
	}
	out := make([]byte, 0, len(in))
	for len(in) > 0 {
		switch {
		case f.left > 0: // inside a frame that is passed through
			n := min(f.left, len(in))
			out = append(out, in[:n]...)
			f.left -= n
			in = in[n:]
		case f.want > 0: // collecting a short frame
			n := min(f.want-(len(f.small)-len(f.hdr)), len(in))
			f.small = append(f.small, in[:n]...)
			in = in[n:]
			if len(f.small)-len(f.hdr) == f.want {
				if id, ok := f.probeIn(f.small[len(f.hdr):]); ok {
					onPong(id)
				} else {
					out = append(out, f.small...)
				}
				f.small, f.want, f.hdr = f.small[:0], 0, f.hdr[:0]
			}
		default: // reading a length
			b := in[0]
			in = in[1:]
			f.hdr = append(f.hdr, b)
			if b&0x80 != 0 {
				if len(f.hdr) >= 3 { // longer than Minecraft allows: not a Minecraft stream
					f.off = true
					return append(append(out, f.hdr...), in...)
				}
				continue
			}
			l := 0
			for i, c := range f.hdr {
				l |= int(c&0x7f) << (7 * i)
			}
			if l == 0 {
				f.off = true
				return append(append(out, f.hdr...), in...)
			}
			if f.armed && l <= 16 {
				f.small, f.want = append(f.small[:0], f.hdr...), l
			} else {
				out = append(out, f.hdr...)
				f.hdr = f.hdr[:0]
				f.left = l
			}
		}
	}
	return out
}

// probeIn reports whether body is a probe Pong (and its ID).
func (f *serverFilter) probeIn(body []byte) (uint32, bool) {
	if f.threshold >= 0 { // compressed protocol: a short packet starts with data length 0
		if len(body) < 1 || body[0] != 0 {
			return 0, false
		}
		body = body[1:]
	}
	if len(body) != 5 || int(body[0]) != f.pong {
		return 0, false
	}
	id := binary.BigEndian.Uint32(body[1:])
	return id, isProbeID(id)
}

// pingFrame builds the Ping packet for probe n.
func pingFrame(ping, threshold int, n uint32) []byte {
	var body []byte
	if threshold >= 0 {
		body = append(body, 0)
	}
	body = append(body, byte(ping))
	body = binary.BigEndian.AppendUint32(body, probeMagic|n&0xFFFFF)
	return append([]byte{byte(len(body))}, body...)
}

// ---------- the controller ----------

// rateControl sets one player's downstream rate from the probes. The round
// trip of a probe grows by the time the data ahead of it waits in the queues on
// the way (the proxy, nginx, the kernel, the line's buffer). Keep that extra
// time near a small target. Two signals act fast even when those queues are
// deep: the spacing of consecutive probe answers against the bytes written
// between the probes is the rate the path really drains at, and a probe that
// has not come back after an unusually long time is already evidence of a
// queue. Speed up only while the pacer is really sending at the current rate (a
// rate nobody uses proves nothing). On a line that never queues the rate climbs
// to the ceiling and pacing switches off.
type rateControl struct {
	mu       sync.Mutex
	rate     float64 // bytes/s the pacer may send; 0: unlimited
	min, max float64
	target   time.Duration

	minRTT  [3]time.Duration // minimum per 10 s bucket (a window of about 30 s)
	bucketT time.Time
	srtt    time.Duration
	undo    float64 // the rate before decreases that may only have been a stall (0: none)
	undoAt  time.Time
	lastDec time.Time
	lastUpd time.Time
	sent0   uint64
	// the previous answer, for the drain rate
	prevRecv    time.Time
	prevWritten uint64
	slowStart   bool    // doubling until the first sign of a queue
	drain       float64 // smoothed drain rate seen while a queue stood (bytes/s), 0: unknown
	line        float64 // the drain rate, kept after the queue is gone (lineAt: when last measured)
	lineAt      time.Time
	tune        rateTune

	Updates, Decreases, Increases uint64
	TickDecreases, Undone         uint64 // decreases caused by a probe that stayed unanswered
}

// rateTune are the knobs compared by TestAdaptiveSweep.
type rateTune struct {
	floor float64       // never cut below this share of the measured line rate (0: off)
	hold  time.Duration // no increase this long after a decrease
	gap   time.Duration // at least this long between decreases
	up    float64       // increase per answer outside slow start
}

// floor 0.85: without it decreases piled up while the old queue was still there and a 40 KB/s
// line swung down to the 20 KiB/s minimum (TestAdaptiveSweep, F9A8).
var defaultTune = rateTune{floor: 0.85, gap: 250 * time.Millisecond, up: 1.12}

// cut applies the floor to a decreased rate.
func (c *rateControl) cut(now time.Time, r float64) float64 {
	if c.line > 0 && now.Sub(c.lineAt) < 10*time.Second {
		r = math.Max(r, c.tune.floor*c.line)
	}
	return math.Max(c.min, r)
}

func newRateControl(initial, min, max float64) *rateControl {
	return &rateControl{rate: initial, min: min, max: max, target: 40 * time.Millisecond, slowStart: true, tune: defaultTune}
}

func (c *rateControl) minimum() time.Duration {
	m := time.Duration(0)
	for _, v := range c.minRTT {
		if v > 0 && (m == 0 || v < m) {
			m = v
		}
	}
	return m
}

// Rate returns the current limit (0: none).
func (c *rateControl) Rate() float64 { c.mu.Lock(); defer c.mu.Unlock(); return c.rate }

// Tick is called periodically with the age of the oldest probe still unanswered
// (0 if none): a very old one means a deep queue even before any answer comes.
func (c *rateControl) Tick(now time.Time, oldest time.Duration, written uint64) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	limit := 600 * time.Millisecond // no round trip seen yet: anything this slow is a queue
	if m := c.minimum(); m > 0 {
		limit = m + 8*c.target
	}
	if oldest > limit && now.Sub(c.lastDec) > c.tune.gap {
		c.lastDec = now
		c.slowStart = false
		c.Decreases++
		c.TickDecreases++
		base := c.rate
		if base == 0 {
			base = math.Max(c.min, float64(written-c.sent0)/math.Max(now.Sub(c.lastUpd).Seconds(), 0.25))
		}
		// a probe this late is either a queue or a lost segment being resent. The next
		// answers tell: a stall ends with answers arriving together, a queue with
		// answers still spaced as the probes were. Remember the rate to give back.
		if c.undo == 0 {
			c.undo, c.undoAt = base, now
		}
		c.rate = math.Min(base, c.cut(now, base*0.7))
	}
	return c.rate
}

// Sample feeds one answered probe: its round trip, the pacer's cumulative bytes
// written now and when the probe was sent.
func (c *rateControl) Sample(now time.Time, rtt time.Duration, written, writtenAtSend uint64) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Updates++
	if c.bucketT.IsZero() || now.Sub(c.bucketT) > 10*time.Second {
		c.minRTT[0], c.minRTT[1], c.minRTT[2] = rtt, c.minRTT[0], c.minRTT[1]
		c.bucketT = now
	} else if rtt < c.minRTT[0] || c.minRTT[0] == 0 {
		c.minRTT[0] = rtt
	}
	if c.srtt == 0 {
		c.srtt = rtt
	} else {
		c.srtt = (c.srtt + rtt) / 2
	}
	qd := c.srtt - c.minimum()
	target := c.target
	if c.rate > 0 { // on a slow line one packet burst alone takes a while: do not call that a queue
		target += time.Duration(4096 / c.rate * float64(time.Second))
	}
	// drain rate: bytes written between the previous probe and this one, over the spacing of their answers
	if !c.prevRecv.IsZero() && now.Sub(c.prevRecv) > 20*time.Millisecond && rtt-c.minimum() > target {
		d := float64(writtenAtSend-c.prevWritten) / now.Sub(c.prevRecv).Seconds()
		if d > 0 {
			if c.drain == 0 {
				c.drain = d
			} else {
				c.drain = 0.5*c.drain + 0.5*d
			}
			c.line, c.lineAt = c.drain, now
		}
	}
	// answers that arrive together after a long silence: the stream was stalled
	// (a loss being resent), not queued. Take back the decreases made while waiting.
	bunched := !c.prevRecv.IsZero() && now.Sub(c.prevRecv) < 30*time.Millisecond
	if c.undo > 0 {
		switch {
		case bunched && rtt > c.minimum()+2*target && rtt < 2500*time.Millisecond:
			c.rate = math.Max(c.rate, c.undo)
			c.undo = 0
			c.Undone++
			c.prevRecv, c.prevWritten = now, writtenAtSend
			return c.rate
		case now.Sub(c.undoAt) > 3*time.Second:
			c.undo = 0
		}
	}
	c.prevRecv, c.prevWritten = now, writtenAtSend
	dt := now.Sub(c.lastUpd)
	sentRate := 0.0
	if !c.lastUpd.IsZero() && dt > 0 {
		sentRate = float64(written-c.sent0) / dt.Seconds()
	}
	c.lastUpd, c.sent0 = now, written
	switch {
	case qd > 2*target:
		if now.Sub(c.lastDec) > c.tune.gap {
			c.lastDec = now
			c.slowStart = false
			c.Decreases++
			was, base := c.rate, c.rate
			if base == 0 || (sentRate > 0 && sentRate < base) {
				base = math.Max(sentRate, c.min)
			}
			f := 0.85
			if qd > 10*target {
				f = 0.6
			}
			r := base * f
			if c.drain > 0 && c.drain*0.9 < r { // never above what the path was seen to drain
				r = c.drain * 0.9
			}
			// base may be the recent send rate, which can sit below the floor: the floor
			// still applies, and the limit is never raised.
			c.rate = c.cut(now, r)
			if was > 0 {
				c.rate = math.Min(was, c.rate)
			}
		}
	case qd < target:
		c.drain = 0
		sending := c.rate == 0 || sentRate >= 0.7*c.rate
		if sending && now.Sub(c.lastDec) >= c.tune.hold {
			c.Increases++
			if c.rate > 0 {
				if c.slowStart {
					c.rate *= 2
				} else {
					c.rate *= c.tune.up
				}
				if c.rate >= c.max {
					c.rate = 0 // the line never queues: no limit
				}
			}
		}
	}
	return c.rate
}
