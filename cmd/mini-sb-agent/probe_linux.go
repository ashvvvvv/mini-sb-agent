//go:build linux

package main

import (
	"context"
	"net"
	"syscall"
)

// Inspect the listener directly, including in containers without procfs.
func socketReady(ctx context.Context, socket any, addr net.Addr) bool {
	conn, ok := socket.(syscall.Conn)
	if !ok || ctx.Err() != nil {
		return false
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	ready := false
	err = raw.Control(func(fd uintptr) {
		if addr.Network() == "tcp" {
			accepting, err := syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN)
			ready = err == nil && accepting == 1
		} else {
			_, err := syscall.Getsockname(int(fd))
			ready = err == nil
		}
	})
	return err == nil && ready
}
