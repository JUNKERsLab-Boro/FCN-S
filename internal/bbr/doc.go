// Package bbr is the BBR congestion controller of Hysteria 2 for quic-go,
// copied from github.com/apernet/hysteria/core/v2 v2.14.1
// (internal/congestion/bbr and common/pacer.go, MIT, see LICENSE). It cannot be
// imported from there (internal package). Changes: one package, own imports.
package bbr
