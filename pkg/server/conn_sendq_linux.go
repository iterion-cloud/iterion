//go:build linux

package server

import (
	"net"

	"golang.org/x/sys/unix"
)

// tcpStateClose is the kernel's TCP_CLOSE (include/net/tcp_states.h; x/sys
// names it BPF_TCP_CLOSE): the state a socket enters when its peer resets
// it.
const tcpStateClose = unix.BPF_TCP_CLOSE

// socketSendQueue is the number of bytes c's kernel send queue holds that
// the peer may still acknowledge — the bytes written that the peer has not
// acknowledged (SIOCOUTQ). A connection the peer reset (TCP_CLOSE) holds
// none: SIOCOUTQ there still counts the bytes no peer will read. ok is false
// when the queue cannot be read (a closed socket).
func socketSendQueue(c *net.TCPConn) (n int, ok bool) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, false
	}
	var ierr error
	if err := raw.Control(func(fd uintptr) {
		if info, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO); err == nil && info.State == tcpStateClose {
			n = 0
			return
		}
		n, ierr = unix.IoctlGetInt(int(fd), unix.SIOCOUTQ)
	}); err != nil || ierr != nil {
		return 0, false
	}
	return n, true
}
