//go:build !linux

package main

import (
	"context"
	"errors"
	"net"
	"runtime"
	"syscall"
	"time"
)

func socketReady(ctx context.Context, _ any, addr net.Addr) bool {
	if ctx.Err() != nil {
		return false
	}
	if addr.Network() == "udp" {
		var lc net.ListenConfig
		conn, err := lc.ListenPacket(ctx, "udp", addr.String())
		if err == nil {
			conn.Close()
			return false
		}
		// Winsock returns WSAEADDRINUSE, distinct from Go's EADDRINUSE.
		return errors.Is(err, syscall.EADDRINUSE) || (runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(10048)))
	}
	host, port, _ := net.SplitHostPort(addr.String())
	if ip := net.ParseIP(host); ip.IsUnspecified() {
		host = "::1"
		if ip.To4() != nil {
			host = "127.0.0.1"
		}
	}
	d := net.Dialer{Timeout: 150 * time.Millisecond}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
