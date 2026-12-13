package main

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"mini-sb-agent/panelapi"

	"github.com/sagernet/sing-box/adapter"
)

// Check the actual sockets owned by the inbounds. A busy port alone could
// belong to another service or a different address on this machine.
func probeListeners(ctx context.Context, inbounds map[string]adapter.Inbound, v panelapi.SyncResponse) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if len(inbounds) != len(v.Nodes) {
		return fmt.Errorf("incomplete inbound set")
	}
	for _, n := range v.Nodes {
		in := inbounds[n.InboundTag()]
		if in == nil || normalizeNodeMode(in.Type()) != normalizeNodeMode(n.NodeType) {
			return fmt.Errorf("missing or mismatched inbound %s", n.InboundTag())
		}
		var socket any
		var addr net.Addr
		switch p := in.(type) {
		case interface{ TCPListener() net.Listener }:
			if ln := p.TCPListener(); ln != nil {
				socket, addr = ln, ln.Addr()
			}
		case interface{ UDPConn() *net.UDPConn }:
			if conn := p.UDPConn(); conn != nil {
				socket, addr = conn, conn.LocalAddr()
			}
		}
		if addr == nil {
			return fmt.Errorf("missing listener for %s", n.InboundTag())
		}
		host, port, err := net.SplitHostPort(addr.String())
		if err != nil || port != strconv.Itoa(n.ServerPort) || !net.ParseIP(host).Equal(net.ParseIP(defaultListen(n.Listen))) {
			return fmt.Errorf("wrong listener address for %s", n.InboundTag())
		}
		for !socketReady(ctx, socket, addr) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	return ctx.Err()
}
