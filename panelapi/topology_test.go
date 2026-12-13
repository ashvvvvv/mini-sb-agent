package panelapi

import (
	"encoding/json"
	"testing"
)

func TestDecodeTopologySupportsMultipleSameProtocolNodesWithIndependentOutbounds(t *testing.T) {
	data := []byte(`{
  "nodes": [
    {"node_id":"21","node_type":"vless","outbound":{"type":"shadowsocks","server":"198.51.100.10","server_port":8388,"method":"2022-blake3-aes-128-gcm","password":"pw1"}},
    {"node_id":"22","node_type":"vless","outbound":{"type":"shadowsocks","server":"198.51.100.20","server_port":8388,"method":"aes-128-gcm","password":"pw2"}},
    {"node_id":"23","node_type":"hysteria","outbound":{"type":"direct"}}
  ]
}`)
	var topology Topology
	if err := json.Unmarshal(data, &topology); err != nil {
		t.Fatal(err)
	}
	if err := topology.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(topology.Nodes) != 3 {
		t.Fatalf("nodes=%d, want 3", len(topology.Nodes))
	}
	if got := topology.Nodes[0].InboundTag(); got != "vless-21-in" {
		t.Fatalf("inbound tag=%q", got)
	}
	if got := topology.Nodes[0].OutboundTag(); got != "node-vless-21-out" {
		t.Fatalf("outbound tag=%q", got)
	}
	if topology.Nodes[0].Outbound.Server != "198.51.100.10" || topology.Nodes[1].Outbound.Server != "198.51.100.20" {
		t.Fatalf("outbounds were not kept per node: %#v", topology.Nodes)
	}
}

func TestTopologyRejectsDuplicateNodeKeys(t *testing.T) {
	topology := Topology{Nodes: []NodeSpec{
		{NodeID: "21", NodeType: "vless", Outbound: OutboundSpec{Type: "direct"}},
		{NodeID: "21", NodeType: "vless", Outbound: OutboundSpec{Type: "direct"}},
	}}
	if err := topology.Validate(); err == nil {
		t.Fatal("expected duplicate node key validation error")
	}
}

func TestTopologyRejectsUnsupportedOutbound(t *testing.T) {
	topology := Topology{Nodes: []NodeSpec{{NodeID: "21", NodeType: "vless", Outbound: OutboundSpec{Type: "socks"}}}}
	if err := topology.Validate(); err == nil {
		t.Fatal("expected unsupported outbound validation error")
	}
	topology2 := Topology{Nodes: []NodeSpec{{NodeID: "21", NodeType: "vless", Outbound: OutboundSpec{Type: "wireguard", Server: "127.0.0.1", ServerPort: 51820}}}}
	if err := topology2.Validate(); err == nil {
		t.Fatal("expected unsupported wireguard outbound validation error")
	}
}

func TestTopologySupportsSSHNodesAndSocks5Outbounds(t *testing.T) {
	data := []byte(`{
  "nodes": [
    {"node_id":"101","node_type":"ssh","listen":"198.51.100.10","outbound":{"type":"socks5","server":"127.0.0.1","server_port":10801}},
    {"node_id":"102","node_type":"ssh-tunnel","outbound":{"type":"socks","server":"127.0.0.1","server_port":10802,"username":"u","password":"p"}},
    {"node_id":"103","node_type":"ssh","outbound":{"type":"direct"}}
  ]
}`)
	var topology Topology
	if err := json.Unmarshal(data, &topology); err != nil {
		t.Fatal(err)
	}
	if err := topology.Validate(); err != nil {
		t.Fatalf("Validate ssh topology: %v", err)
	}
	if got := topology.Nodes[0].PanelNodeType(); got != "ssh" {
		t.Fatalf("PanelNodeType = %q, want ssh", got)
	}
	if got := topology.Nodes[0].InboundTag(); got != "ssh-101-in" {
		t.Fatalf("InboundTag = %q, want ssh-101-in", got)
	}
	if got := topology.Nodes[0].OutboundTag(); got != "node-ssh-101-out" {
		t.Fatalf("OutboundTag = %q, want node-ssh-101-out", got)
	}
	if got := topology.Nodes[1].PanelNodeType(); got != "ssh" {
		t.Fatalf("ssh-tunnel PanelNodeType = %q, want ssh", got)
	}
}
