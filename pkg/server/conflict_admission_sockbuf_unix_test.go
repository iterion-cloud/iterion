//go:build unix

package server

import "syscall"

// setRecvBuffer sets the receive buffer (SO_RCVBUF) of the socket whose
// descriptor a syscall.RawConn hands its Control callback.
func setRecvBuffer(fd uintptr, size int) error {
	return syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, size)
}
