package server

import "syscall"

// setRecvBuffer sets the receive buffer (SO_RCVBUF) of the socket whose
// handle a syscall.RawConn hands its Control callback.
func setRecvBuffer(fd uintptr, size int) error {
	return syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, size)
}
