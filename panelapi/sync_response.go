package panelapi

import (
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"time"
)

type SyncAgent struct {
	AgentUID     string `json:"agent_uid"`
	NodeRateMbps int    `json:"node_rate_mbps"`
}

type SyncResponse struct {
	SchemaVersion  int                     `json:"schema_version"`
	TopologyRev    int64                   `json:"topology_rev"`
	TopologyDigest string                  `json:"topology_digest"`
	UsersRev       string                  `json:"users_rev"`
	SyncInterval   int                     `json:"sync_interval"`
	PushInterval   int                     `json:"push_interval"`
	Agent          SyncAgent               `json:"agent"`
	Outbounds      map[string]OutboundSpec `json:"outbounds"`
	Nodes          []SyncNode              `json:"nodes"`
	Users          []User                  `json:"users"`
}

type SyncNode struct {
	NodeID      string          `json:"node_id"`
	NodeType    string          `json:"node_type"`
	Tag         string          `json:"tag"`
	Listen      string          `json:"listen"`
	ServerPort  int             `json:"server_port,omitempty"`
	OutboundRef string          `json:"outbound_ref"`
	UserIDs     []int           `json:"user_ids"`
	VLESS       *VLESSConfig    `json:"vless,omitempty"`
	Hysteria    *HysteriaConfig `json:"hysteria,omitempty"`
	Mieru       *MieruConfig    `json:"mieru,omitempty"`
	AnyTLS      *AnyTLSConfig   `json:"anytls,omitempty"`
	SSH         *SSHConfig      `json:"ssh,omitempty"`
}

type VLESSConfig struct {
	Network    string         `json:"network"`
	Flow       string         `json:"flow"`
	Decryption string         `json:"decryption"`
	TLS        int            `json:"tls"`
	Reality    *RealityConfig `json:"reality,omitempty"`
}

type RealityConfig struct {
	ServerName  string   `json:"server_name"`
	Dest        string   `json:"dest"`
	PrivateKey  string   `json:"private_key"`
	ShortIDs    []string `json:"short_ids"`
	Mldsa65Seed string   `json:"mldsa65_seed"`
	Xver        uint64   `json:"xver"`
}

type HysteriaConfig struct {
	Version               int    `json:"version"`
	ServerName            string `json:"server_name"`
	UpMbps                int    `json:"up_mbps"`
	DownMbps              int    `json:"down_mbps"`
	IgnoreClientBandwidth bool   `json:"ignore_client_bandwidth"`
	Obfs                  string `json:"obfs"`
	ObfsPassword          string `json:"obfs_password"`
}

type MieruConfig struct {
	PortBindings   []MieruPortBinding `json:"port_bindings"`
	MTU            int                `json:"mtu"`
	TrafficPattern string             `json:"traffic_pattern"`
}

type MieruPortBinding struct {
	Port      int    `json:"port,omitempty"`
	PortRange string `json:"port_range,omitempty"`
	Protocol  string `json:"protocol"`
}

type AnyTLSConfig struct {
	ServerName    string         `json:"server_name"`
	PaddingScheme []string       `json:"padding_scheme"`
	Reality       *RealityConfig `json:"reality,omitempty"`
}

type SSHConfig struct {
	HostPrivateKeyEd25519 string `json:"host_private_key_ed25519"`
}

func (n SyncNode) spec() NodeSpec {
	return NodeSpec{NodeID: n.NodeID, NodeType: n.NodeType, Tag: n.Tag, Listen: n.Listen}
}
func (n SyncNode) InboundTag() string { return n.spec().InboundTag() }
func (n SyncNode) Key() string        { return n.spec().Key() }

func (s SyncResponse) Validate() error { _, _, err := s.resolve(); return err }
func (s SyncResponse) resolve() (Topology, map[int]User, error) {
	var t Topology
	if s.SchemaVersion != 2 || s.Nodes == nil || s.TopologyRev < 0 || s.Agent.NodeRateMbps < 0 || s.SyncInterval < 0 || s.PushInterval < 0 || int64(s.SyncInterval) > math.MaxInt64/int64(time.Second)/2 || int64(s.PushInterval) > math.MaxInt64/int64(time.Second) {
		return t, nil, fmt.Errorf("invalid sync version, revision, rate or missing nodes")
	}
	users := make(map[int]User, len(s.Users))
	for _, u := range s.Users {
		if _, ok := users[u.ID]; ok || u.ID <= 0 {
			return t, nil, fmt.Errorf("duplicate or invalid user %d", u.ID)
		}
		if u.Password == "" {
			u.Password = u.UUID
		}
		if u.Name == "" {
			u.Name = strconv.Itoa(u.ID)
		}
		users[u.ID] = u
	}
	t.Nodes = make([]NodeSpec, 0, len(s.Nodes))
	for _, n := range s.Nodes {
		spec := n.spec()
		if id, ok := spec.NumericID(); !ok || id <= 0 || strconv.Itoa(id) != n.NodeID {
			return t, nil, fmt.Errorf("invalid numeric node id")
		}
		if n.OutboundRef == "direct" {
			spec.Outbound.Type = "direct"
		} else if out, ok := s.Outbounds[n.OutboundRef]; ok && n.OutboundRef != "" {
			spec.Outbound = out
		} else {
			return t, nil, fmt.Errorf("node %s missing outbound", n.Key())
		}
		seen := make(map[int]bool, len(n.UserIDs))
		for _, id := range n.UserIDs {
			if _, ok := users[id]; !ok || seen[id] {
				return t, nil, fmt.Errorf("node %s invalid user reference %d", n.Key(), id)
			}
			seen[id] = true
		}
		t.Nodes = append(t.Nodes, spec)
	}
	return t, users, t.ValidateAllowEmpty()
}
func (s SyncResponse) ResolveUsersByInbound() (map[string][]User, error) {
	_, users, err := s.resolve()
	if err != nil {
		return nil, err
	}
	out := make(map[string][]User, len(s.Nodes))
	for _, n := range s.Nodes {
		list := make([]User, 0, len(n.UserIDs))
		for _, id := range n.UserIDs {
			list = append(list, users[id])
		}
		out[n.InboundTag()] = list
	}
	return out, nil
}
func (r *RealityConfig) settings() TLSSettings {
	if r == nil {
		return TLSSettings{}
	}
	host, port, err := net.SplitHostPort(r.Dest)
	if err != nil {
		host = strings.Trim(r.Dest, "[]")
		port = ""
	}
	tls := TLSSettings{ServerName: r.ServerName, Dest: host, ServerPort: StringInt(port), PrivateKey: r.PrivateKey, ShortIDs: r.ShortIDs, Mldsa65Seed: r.Mldsa65Seed, Xver: StringInt(strconv.FormatUint(r.Xver, 10))}
	if len(r.ShortIDs) > 0 {
		tls.ShortID = r.ShortIDs[0]
	}
	return tls
}
func (s SyncResponse) ToTopologyAndNodeConfigs() (Topology, map[string]NodeConfig, error) {
	t, _, err := s.resolve()
	if err != nil {
		return Topology{}, nil, err
	}
	configs := make(map[string]NodeConfig, len(t.Nodes))
	for _, n := range s.Nodes {
		c := NodeConfig{Protocol: normalizeNodeType(n.NodeType), ListenIP: n.Listen, ServerPort: n.ServerPort, BaseConfig: BaseConfig{PullInterval: s.SyncInterval, PushInterval: s.PushInterval}}
		switch c.Protocol {
		case "vless":
			if v := n.VLESS; v != nil {
				c.FlowDefined = true
				c.Flow = v.Flow
				c.Decryption = &v.Decryption
				c.Network = v.Network
				c.TLS = v.TLS
				c.TLSSettings = v.Reality.settings()
			}
		case "hysteria":
			if h := n.Hysteria; h != nil {
				c.Version = h.Version
				c.ServerName = h.ServerName
				c.UpMbps = h.UpMbps
				c.DownMbps = h.DownMbps
				c.Obfs = h.Obfs
				c.ObfsPassword = h.ObfsPassword
				c.IgnoreClientBandwidth = h.IgnoreClientBandwidth
			}
		case "mieru":
			if m := n.Mieru; m != nil {
				c.PortBindings = m.PortBindings
				c.MTU = m.MTU
				c.TrafficPattern = m.TrafficPattern
			}
		case "anytls":
			if a := n.AnyTLS; a != nil {
				c.ServerName = a.ServerName
				c.PaddingScheme = a.PaddingScheme
				c.TLSSettings = a.Reality.settings()
			}
		case "ssh":
			if n.SSH != nil {
				c.HostPrivateKey = n.SSH.HostPrivateKeyEd25519
			}
		}
		configs[n.Key()] = c
	}
	return t, configs, nil
}
