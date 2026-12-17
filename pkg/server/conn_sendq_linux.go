//go:build linux

package server

import (
	"net"

	"golang.org/x/sys/unix"
)

// socketSendQueue is the number of bytes c's kernel send queue holds — the
// bytes written that the peer has not acknowledged (SIOCOUTQ). ok is false
// when the queue cannot be read (a closed socket).
func socketSendQueue(c *net.TCPConn) (n int, ok bool) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, false
	}
	var ierr error
	if err := raw.Control(func(fd uintptr) {
		n, ierr = unix.IoctlGetInt(int(fd), unix.SIOCOUTQ)
	}); err != nil || ierr != nil {
		return 0, false
	}
	return n, true
}
