// Package delta is a small binary delta codec (copy/add) used to send a
// changed chunk packet as the difference to an older packet of the same
// chunk, which both sides already hold.
//
// Format: uvarint(len(target)) | uvarint(len(base)) | ops. An op is
// uvarint(n<<1) followed by n literal bytes (ADD), or uvarint(n<<1|1)
// followed by uvarint(offset) (COPY n bytes of base from offset).
//
// Apply checks every bound, so a damaged or hostile delta can only fail; the
// caller verifies SHA-256 of the result against the object key, which is
// what makes the reconstruction exact.
package delta

import (
	"encoding/binary"
	"errors"
)

var ErrCorrupt = errors.New("delta: corrupt")

const (
	window = 12 // bytes hashed to find matches
	stride = 4  // base is indexed every stride bytes
	minRun = 16 // shortest COPY worth emitting
)

func rollBase() uint64 { return 0x9E3779B185EBCA87 }

// hashAt hashes data[i:i+window].
func hashAt(b []byte) uint64 {
	var h uint64
	for _, c := range b[:window] {
		h = h*rollBase() + uint64(c) + 1
	}
	return h
}

// Encode returns a delta that turns base into target. It never fails; if the
// two share nothing the delta is about as large as target.
func Encode(base, target []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(len(target)))
	out = binary.AppendUvarint(out, uint64(len(base)))
	if len(base) < window || len(target) < window {
		return appendAdd(out, target)
	}
	// common case, a few edited bytes in a big packet: shared start and end
	pre := 0
	for pre < len(base) && pre < len(target) && base[pre] == target[pre] {
		pre++
	}
	suf := 0
	for suf < len(base)-pre && suf < len(target)-pre && base[len(base)-1-suf] == target[len(target)-1-suf] {
		suf++
	}
	if mid := len(target) - pre - suf; mid <= len(target)/8 && pre+suf >= 2*minRun {
		if pre > 0 {
			out = binary.AppendUvarint(out, uint64(pre)<<1|1)
			out = binary.AppendUvarint(out, 0)
		}
		out = appendAdd(out, target[pre:len(target)-suf])
		if suf > 0 {
			out = binary.AppendUvarint(out, uint64(suf)<<1|1)
			out = binary.AppendUvarint(out, uint64(len(base)-suf))
		}
		return out
	}
	// same length: edits in place (a few bytes changed here and there) are found by
	// comparing the two side by side, at memory speed
	if len(base) == len(target) {
		if d, ok := alignedDelta(out, base, target); ok {
			return d
		}
	}
	// index the base: hash -> offset+1 (last writer wins), open addressing
	nslots := 1
	for nslots < 2*(len(base)/stride+1) {
		nslots <<= 1
	}
	mask := uint64(nslots - 1)
	tab := make([]int32, nslots)
	hs := make([]uint32, nslots) // high half of each slot's hash: identical windows (runs of one byte) are indexed once
	for i := 0; i+window <= len(base); i += stride {
		h := hashAt(base[i:])
		s := (h ^ h>>29) & mask
		dup := false
		for tab[s] != 0 {
			if hs[s] == uint32(h>>32) && equal(base[int(tab[s])-1:int(tab[s])-1+window], base[i:i+window]) {
				dup = true
				break
			}
			s = (s + 1) & mask
		}
		if !dup {
			tab[s], hs[s] = int32(i+1), uint32(h>>32)
		}
	}
	// pow = rollBase^(window-1) for the rolling update
	pow := uint64(1)
	for i := 0; i < window-1; i++ {
		pow *= rollBase()
	}
	lit := 0 // start of pending literal bytes
	i := 0
	var h uint64
	haveH := false
	for i+window <= len(target) {
		if !haveH {
			h, haveH = hashAt(target[i:]), true
		}
		bestLen, bestOff := 0, 0
		s := (h ^ h>>29) & mask
		for tries := 0; tab[s] != 0 && tries < 4; tries++ {
			off := int(tab[s]) - 1
			if equal(base[off:off+window], target[i:i+window]) {
				// extend forward
				n := window
				for off+n < len(base) && i+n < len(target) && base[off+n] == target[i+n] {
					n++
				}
				if n > bestLen {
					bestLen, bestOff = n, off
				}
			}
			s = (s + 1) & mask
		}
		if bestLen >= minRun {
			// extend backward into the pending literal
			for lit < i && bestOff > 0 && base[bestOff-1] == target[i-1] {
				i--
				bestOff--
				bestLen++
			}
			out = appendAdd(out, target[lit:i])
			out = binary.AppendUvarint(out, uint64(bestLen)<<1|1)
			out = binary.AppendUvarint(out, uint64(bestOff))
			i += bestLen
			lit = i
			haveH = false
			continue
		}
		// roll the hash one byte
		if i+window < len(target) {
			h = (h-(uint64(target[i])+1)*pow)*rollBase() + uint64(target[i+window]) + 1
		} else {
			haveH = false
		}
		i++
	}
	return appendAdd(out, target[lit:])
}

func equal(a, b []byte) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func appendAdd(out, lit []byte) []byte {
	if len(lit) == 0 {
		return out
	}
	out = binary.AppendUvarint(out, uint64(len(lit))<<1)
	return append(out, lit...)
}

// Apply rebuilds the target from base and d. maxOut bounds the result.
func Apply(base, d []byte, maxOut int) ([]byte, error) {
	tl, n := binary.Uvarint(d)
	if n <= 0 || tl > uint64(maxOut) {
		return nil, ErrCorrupt
	}
	d = d[n:]
	bl, n := binary.Uvarint(d)
	if n <= 0 || bl != uint64(len(base)) {
		return nil, ErrCorrupt
	}
	d = d[n:]
	out := make([]byte, 0, tl)
	for len(d) > 0 {
		v, n := binary.Uvarint(d)
		if n <= 0 {
			return nil, ErrCorrupt
		}
		d = d[n:]
		ln := v >> 1
		if ln == 0 || ln > tl-uint64(len(out)) {
			return nil, ErrCorrupt
		}
		if v&1 == 0 {
			if ln > uint64(len(d)) {
				return nil, ErrCorrupt
			}
			out = append(out, d[:ln]...)
			d = d[ln:]
			continue
		}
		off, n := binary.Uvarint(d)
		if n <= 0 || off > uint64(len(base)) || ln > uint64(len(base))-off {
			return nil, ErrCorrupt
		}
		d = d[n:]
		out = append(out, base[off:off+ln]...)
	}
	if uint64(len(out)) != tl {
		return nil, ErrCorrupt
	}
	return out, nil
}

// TargetLen returns the length of the object d rebuilds (without applying it).
func TargetLen(d []byte) (int, bool) {
	tl, n := binary.Uvarint(d)
	if n <= 0 || tl > 1<<30 {
		return 0, false
	}
	return int(tl), true
}

// alignedDelta encodes target as base with some stretches replaced, for
// equal-length inputs. It gives up (ok false) if that would not be small.
func alignedDelta(out, base, target []byte) ([]byte, bool) {
	n := len(target)
	start := len(out)
	i := 0
	lit := 0
	for i < n {
		if base[i] == target[i] {
			i++
			continue
		}
		// a difference at i: extend the changed stretch until minRun equal bytes follow
		j := i + 1
		for j < n {
			if base[j] != target[j] {
				j++
				continue
			}
			k := j
			for k < n && k-j < minRun && base[k] == target[k] {
				k++
			}
			if k-j >= minRun || k == n {
				break
			}
			j = k
		}
		// bytes lit..i are equal: copy them, then the changed stretch i..j as literal
		if i > lit {
			out = binary.AppendUvarint(out, uint64(i-lit)<<1|1)
			out = binary.AppendUvarint(out, uint64(lit))
		}
		out = appendAdd(out, target[i:j])
		lit = j
		i = j
		if len(out)-start > n/4 {
			return nil, false
		}
	}
	if lit < n {
		out = binary.AppendUvarint(out, uint64(n-lit)<<1|1)
		out = binary.AppendUvarint(out, uint64(lit))
	}
	return out, true
}
