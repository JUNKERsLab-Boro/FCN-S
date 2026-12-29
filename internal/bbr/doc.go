// Package bbr is the BBR congestion controller of Hysteria 2 for quic-go. It is
// not FCN-S's own work: it is copied from github.com/apernet/hysteria, tag
// core/v2.14.1 (core/internal/congestion/bbr and common/pacer.go), because Go
// does not allow importing an internal package.
//
// Where the code comes from, and its licences:
//
//	Hysteria 2      all files                          MIT           LICENSE
//	Chromium QUIC   bbr_sender, bandwidth_sampler,     BSD-3-Clause  LICENSE.chromium
//	                packet_number_indexed_queue,
//	                windowed_filter (C++, ported to Go)
//	quic-go         bandwidth, clock, pacer,           MIT           LICENSE.quic-go
//	                ringbuffer
//
// Hysteria names neither Chromium nor quic-go in these files; the origin was
// found by comparing the text (see THIRD_PARTY.md).
//
// Changes made here: one package instead of two; cmp.Ordered and a written-out
// constraint instead of golang.org/x/exp; the test without testify. The
// algorithm and its parameters are unchanged.
package bbr
