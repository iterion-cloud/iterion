//go:build !linux

package server

import "net"

// socketSendQueue reads no kernel send queue on this platform: ok is
// always false, and a listing's write ends with its last flush.
func socketSendQueue(*net.TCPConn) (n int, ok bool) {
	return 0, false
}
