package main

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"mini-sb-agent/counter"
	"mini-sb-agent/panelapi"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func TestUserRateLimitAppliesBeforeDownloadWrite(t *testing.T) {
	if !userRateLimitBuildEnabled {
		t.Skip("per-user rate limiting is disabled in this build")
	}
	users := NewUserManager(0)
	if err := users.ApplyBox(map[string]adapter.Inbound{}, []panelapi.User{{ID: 7, UUID: "uuid-7", SpeedLimit: 1}}); err != nil {
		t.Fatal(err)
	}
	h := &Hook{users: users}
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	wrapped := h.RoutedConnection(context.Background(), server, adapter.InboundContext{
		Inbound: "vless-tcp",
		User:    "uuid-7",
		Source:  M.ParseSocksaddr("127.0.0.1:12345"),
	}, nil, nil)
	if _, ok := wrapped.(*counter.RateLimitedConn); !ok {
		t.Fatalf("connection was not rate limited: %T", wrapped)
	}

	done := make(chan error, 1)
	go func() {
		_, err := io.CopyN(io.Discard, client, 2*1000*1000)
		done <- err
	}()

	start := time.Now()
	if _, err := wrapped.Write(make([]byte, 2*1000*1000)); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("download write bypassed user rate limit: elapsed=%v", elapsed)
	}
}

type fakePacketConn struct {
	reads  [][]byte
	writes [][]byte
}

func (f *fakePacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	if len(f.reads) == 0 {
		return M.Socksaddr{}, io.EOF
	}
	pkt := f.reads[0]
	f.reads = f.reads[1:]
	_, _ = buffer.Write(pkt)
	return M.ParseSocksaddr("1.1.1.1:53"), nil
}

func (f *fakePacketConn) WritePacket(buffer *buf.Buffer, _ M.Socksaddr) error {
	defer buffer.Release()
	cp := append([]byte(nil), buffer.Bytes()...)
	f.writes = append(f.writes, cp)
	return nil
}

func (f *fakePacketConn) Close() error                       { return nil }
func (f *fakePacketConn) LocalAddr() net.Addr                { return &net.UDPAddr{} }
func (f *fakePacketConn) SetDeadline(_ time.Time) error      { return nil }
func (f *fakePacketConn) SetReadDeadline(_ time.Time) error  { return nil }
func (f *fakePacketConn) SetWriteDeadline(_ time.Time) error { return nil }

var _ N.PacketConn = (*fakePacketConn)(nil)

func TestPacketConnRateLimitDoesNotBillDroppedPackets(t *testing.T) {
	if !userRateLimitBuildEnabled {
		t.Skip("per-user rate limiting is disabled in this build")
	}
	users := NewUserManager(0)
	if err := users.ApplyBox(map[string]adapter.Inbound{}, []panelapi.User{{ID: 9, UUID: "uuid-9", SpeedLimit: 1}}); err != nil {
		t.Fatal(err)
	}
	_, _, userRead, userWrite := users.DirectionalLimiters("uuid-9")

	// Accumulate ~1250 bytes of token budget (10ms at 1 Mbps = 125 KB/s), smaller than a 4000-byte packet,
	// larger than a 200-byte packet.
	time.Sleep(15 * time.Millisecond)

	inner := &fakePacketConn{
		reads: [][]byte{
			make([]byte, 16000), // exceeds current token bucket -> dropped!
			make([]byte, 200),   // fits token bucket -> accepted & billed!
		},
	}
	h := &Hook{users: users}
	wrapped := h.RoutedPacketConnection(context.Background(), inner, adapter.InboundContext{
		Inbound: "hy2-in",
		User:    "uuid-9",
		Source:  M.ParseSocksaddr("127.0.0.1:23456"),
	}, nil, nil)

	rbDrop := buf.NewPacket()
	defer rbDrop.Release()
	if _, err := wrapped.ReadPacket(rbDrop); err != nil {
		t.Fatalf("ReadPacket(drop) failed: %v", err)
	}
	if rbDrop.Len() != 0 {
		t.Fatalf("expected dropped 16KB packet to be reset to 0 bytes, got %d bytes", rbDrop.Len())
	}

	rb := buf.NewPacket()
	defer rb.Release()
	_, err := wrapped.ReadPacket(rb)
	if err != nil {
		t.Fatalf("ReadPacket(pass) failed: %v", err)
	}
	if rb.Len() != 200 {
		t.Fatalf("expected 200-byte accepted packet, got %d bytes", rb.Len())
	}

	// Downlink: 16KB packet should be dropped without billing, 200-byte packet accepted and billed.
	_ = userRead
	_ = userWrite
	wbDrop := buf.NewSize(16000)
	wbDrop.Extend(16000)
	if err := wrapped.WritePacket(wbDrop, M.ParseSocksaddr("1.1.1.1:53")); err != nil {
		t.Fatalf("WritePacket(drop) failed: %v", err)
	}
	wbPass := buf.NewSize(200)
	wbPass.Extend(200)
	if err := wrapped.WritePacket(wbPass, M.ParseSocksaddr("1.1.1.1:53")); err != nil {
		t.Fatalf("WritePacket(pass) failed: %v", err)
	}
	if len(inner.writes) != 1 || len(inner.writes[0]) != 200 {
		t.Fatalf("expected exactly 1 accepted 200B write, got %d writes", len(inner.writes))
	}

	delta := h.SnapshotDelta()
	got := delta["hy2-in"]["9"]
	if got[0] != 200 || got[1] != 200 {
		t.Fatalf("expected billed [up=200, down=200] (zero dropped packets billed), got [%d, %d]", got[0], got[1])
	}
}
