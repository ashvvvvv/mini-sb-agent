package panelapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type StringInt string

func (s *StringInt) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		*s = StringInt(text)
		return nil
	}
	var n int
	if err := json.Unmarshal(data, &n); err == nil {
		*s = StringInt(strconv.Itoa(n))
		return nil
	}
	return fmt.Errorf("expected string or integer")
}

func (s StringInt) String() string {
	return string(s)
}

func (s StringInt) Uint64() uint64 {
	v, _ := strconv.ParseUint(strings.TrimSpace(string(s)), 10, 64)
	return v
}

type BaseConfig struct {
	PushInterval any `json:"push_interval,omitempty"`
	PullInterval any `json:"pull_interval,omitempty"`
}

type ECHConfig struct {
	Enabled         bool    `json:"enabled,omitempty"`
	Config          any     `json:"config,omitempty"`
	QueryServerName *string `json:"query_server_name,omitempty"`
	Key             string  `json:"key,omitempty"`
	KeyPath         string  `json:"key_path,omitempty"`
	ConfigPath      *string `json:"config_path,omitempty"`
}

type TLSSettings struct {
	ShortIDs      []string  `json:"short_ids,omitempty"`
	ServerName    string    `json:"server_name,omitempty"`
	Dest          string    `json:"dest,omitempty"`
	ServerPort    StringInt `json:"server_port,omitempty"`
	PublicKey     string    `json:"public_key,omitempty"`
	PrivateKey    string    `json:"private_key,omitempty"`
	ShortID       string    `json:"short_id,omitempty"`
	Mldsa65Seed   string    `json:"mldsa65Seed,omitempty"`
	Xver          StringInt `json:"xver,omitempty"`
	AllowInsecure bool      `json:"allow_insecure,omitempty"`
	ECH           ECHConfig `json:"ech,omitempty"`
}

type EncryptionSettings struct {
	Mode          string `json:"mode,omitempty"`
	Ticket        string `json:"ticket,omitempty"`
	ServerPadding string `json:"server_padding,omitempty"`
	PrivateKey    string `json:"private_key,omitempty"`
}

type NodeConfig struct {
	HostPrivateKey        string             `json:"host_private_key_ed25519,omitempty"`
	PortBindings          []MieruPortBinding `json:"port_bindings,omitempty"`
	Protocol              string             `json:"protocol,omitempty"`
	ListenIP              string             `json:"listen_ip,omitempty"`
	ServerPort            int                `json:"server_port,omitempty"`
	Network               string             `json:"network,omitempty"`
	NetworkConfig         any                `json:"networkSettings,omitempty"`
	NetworkSettings       any                `json:"network_settings,omitempty"`
	TLS                   int                `json:"tls,omitempty"`
	Flow                  string             `json:"flow,omitempty"`
	FlowDefined           bool               `json:"-"`
	Decryption            *string            `json:"decryption,omitempty"`
	Encryption            string             `json:"encryption,omitempty"`
	EncryptionSettings    EncryptionSettings `json:"encryption_settings,omitempty"`
	TLSSettings           TLSSettings        `json:"tls_settings,omitempty"`
	TLSSettingsBack       *TLSSettings       `json:"tlsSettings,omitempty"`
	Version               int                `json:"version,omitempty"`
	Host                  string             `json:"host,omitempty"`
	ServerName            string             `json:"server_name,omitempty"`
	UpMbps                int                `json:"up_mbps,omitempty"`
	DownMbps              int                `json:"down_mbps,omitempty"`
	IgnoreClientBandwidth bool               `json:"ignore_client_bandwidth,omitempty"`
	Obfs                  string             `json:"obfs,omitempty"`
	ObfsPassword          string             `json:"obfs-password,omitempty"`
	Transport             string             `json:"transport,omitempty"`
	Ports                 string             `json:"ports,omitempty"`
	PortRange             string             `json:"port_range,omitempty"`
	PortRangeDash         string             `json:"port-range,omitempty"`
	MTU                   int                `json:"mtu,omitempty"`
	Multiplexing          string             `json:"multiplexing,omitempty"`
	TrafficPattern        string             `json:"traffic_pattern,omitempty"`
	PaddingScheme         any                `json:"padding_scheme,omitempty"`
	HostKey               string             `json:"host_key,omitempty"`
	ProtocolSettings      map[string]any     `json:"protocol_settings,omitempty"`
	BaseConfig            BaseConfig         `json:"base_config,omitempty"`
}

// AnyTLSSettings holds normalized AnyTLS node settings extracted from top-level
// UniProxy fields or nested protocol_settings.
type AnyTLSSettings struct {
	ServerName    string
	PaddingScheme []string
}

func parsePaddingSchemeValue(raw any) []string {
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, s)
				}
			}
		}
		return out
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil
		}
		if strings.HasPrefix(trimmed, "[") {
			var arr []string
			if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
				return parsePaddingSchemeValue(arr)
			}
		}
		lines := strings.Split(trimmed, "\n")
		out := make([]string, 0, len(lines))
		for _, l := range lines {
			if l = strings.TrimSpace(l); l != "" {
				out = append(out, l)
			}
		}
		return out
	default:
		return nil
	}
}

// EffectiveAnyTLSSettings extracts normalized AnyTLS parameters regardless of
// whether Xboard returned them at top level or inside protocol_settings.
func (n NodeConfig) EffectiveAnyTLSSettings() AnyTLSSettings {
	tlsCfg := n.EffectiveTLSSettings()
	serverName := strings.TrimSpace(n.ServerName)
	if serverName == "" {
		serverName = strings.TrimSpace(tlsCfg.ServerName)
	}
	if serverName == "" && n.ProtocolSettings != nil {
		if s, ok := n.ProtocolSettings["server_name"].(string); ok {
			serverName = strings.TrimSpace(s)
		}
	}
	scheme := parsePaddingSchemeValue(n.PaddingScheme)
	if len(scheme) == 0 && n.ProtocolSettings != nil {
		if raw, ok := n.ProtocolSettings["padding_scheme"]; ok {
			scheme = parsePaddingSchemeValue(raw)
		}
	}
	return AnyTLSSettings{
		ServerName:    serverName,
		PaddingScheme: scheme,
	}
}

// MieruSettings holds normalized Mieru node settings extracted from either
// top-level UniProxy fields or nested protocol_settings.
type MieruSettings struct {
	Transport      string
	PortRange      string
	MTU            int
	Multiplexing   string
	TrafficPattern string
}

// EffectiveMieruSettings extracts Mieru configuration regardless of whether
// the panel encoded fields at top level or inside protocol_settings.
func (n NodeConfig) EffectiveMieruSettings() MieruSettings {
	strVal := func(keys ...string) string {
		for _, k := range keys {
			if n.ProtocolSettings == nil {
				continue
			}
			if v, ok := n.ProtocolSettings[k]; ok && v != nil {
				switch val := v.(type) {
				case string:
					if s := strings.TrimSpace(val); s != "" {
						return s
					}
				case float64:
					if val > 0 {
						return strconv.Itoa(int(val))
					}
				}
			}
		}
		return ""
	}
	intVal := func(keys ...string) int {
		for _, k := range keys {
			if n.ProtocolSettings == nil {
				continue
			}
			if v, ok := n.ProtocolSettings[k]; ok && v != nil {
				switch val := v.(type) {
				case float64:
					if int(val) > 0 {
						return int(val)
					}
				case int:
					if val > 0 {
						return val
					}
				case string:
					if i, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && i > 0 {
						return i
					}
				}
			}
		}
		return 0
	}

	transport := strings.TrimSpace(n.Transport)
	if transport == "" {
		transport = strVal("transport", "protocol")
	}
	if transport == "" {
		transport = "TCP"
	}

	portRange := strings.TrimSpace(n.Ports)
	if portRange == "" {
		portRange = strings.TrimSpace(n.PortRange)
	}
	if portRange == "" {
		portRange = strings.TrimSpace(n.PortRangeDash)
	}
	if portRange == "" {
		portRange = strVal("ports", "port_range", "port-range")
	}

	mtu := n.MTU
	if mtu <= 0 {
		mtu = intVal("mtu")
	}

	mux := strings.TrimSpace(n.Multiplexing)
	if mux == "" {
		mux = strVal("multiplexing")
	}

	tp := strings.TrimSpace(n.TrafficPattern)
	if tp == "" {
		tp = strVal("traffic_pattern", "trafficPattern")
	}

	return MieruSettings{
		Transport:      transport,
		PortRange:      portRange,
		MTU:            mtu,
		Multiplexing:   mux,
		TrafficPattern: tp,
	}
}

// EffectiveTLSSettings returns the populated TLSSettings regardless of whether
// the panel encoded it under "tls_settings" or "tlsSettings".
func (n NodeConfig) EffectiveTLSSettings() TLSSettings {
	if n.TLSSettingsBack != nil && n.TLSSettings.ServerName == "" && n.TLSSettings.PrivateKey == "" {
		return *n.TLSSettingsBack
	}
	return n.TLSSettings
}

// ResolveVLESSDecryption returns the Xray VLESS inbound decryption string.
// It supports:
//  1. Explicit `decryption` field if non-empty and not "none".
//  2. Xboard's `encryption: "mlkem768x25519plus"` + `encryption_settings`
//     assembled as `mlkem768x25519plus.<mode>.<ticket>[.<server_padding>].<private_key>`.
//  3. Direct full decryption string passed in `encryption` (e.g. "mlkem768x25519plus.native.600s...").
//  4. Default `"none"`.
func (n NodeConfig) ResolveVLESSDecryption() (string, error) {
	if n.Decryption != nil {
		dec := strings.TrimSpace(*n.Decryption)
		if dec != "" && dec != "none" {
			return dec, nil
		}
	}
	enc := strings.TrimSpace(n.Encryption)
	if enc == "" || enc == "none" {
		return "none", nil
	}
	if strings.HasPrefix(enc, "mlkem768x25519plus.") {
		return enc, nil
	}
	switch enc {
	case "mlkem768x25519plus":
		es := n.EncryptionSettings
		mode := strings.TrimSpace(es.Mode)
		ticket := strings.TrimSpace(es.Ticket)
		priv := strings.TrimSpace(es.PrivateKey)
		if mode == "" || ticket == "" || priv == "" {
			return "", fmt.Errorf("vless mlkem768x25519plus encryption requires mode, ticket, and private_key in encryption_settings")
		}
		parts := []string{"mlkem768x25519plus", mode, ticket}
		if pad := strings.TrimSpace(es.ServerPadding); pad != "" {
			parts = append(parts, pad)
		}
		parts = append(parts, priv)
		return strings.Join(parts, "."), nil
	default:
		return "", fmt.Errorf("unsupported vless encryption method %q", enc)
	}
}

func (c *Client) FetchNodeConfig(ctx context.Context) (NodeConfig, error) {
	ep, err := c.endpoint("/api/v1/server/UniProxy/config")
	if err != nil {
		return NodeConfig{}, err
	}
	resp, err := c.HTTP.do(ctx, "GET", ep, nil, nil)
	if err != nil {
		return NodeConfig{}, err
	}
	if resp.StatusCode/100 != 2 {
		var msg struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(resp.Body, &msg)
		text := strings.TrimSpace(msg.Message)
		if text == "" {
			text = strings.TrimSpace(msg.Error)
		}
		if text != "" {
			return NodeConfig{}, fmt.Errorf("panel api config status %s: %s", resp.Status, text)
		}
		return NodeConfig{}, fmt.Errorf("panel api config status %s", resp.Status)
	}

	cfg, err := decodeNodeConfig(json.RawMessage(resp.Body))
	if err != nil {
		return NodeConfig{}, err
	}
	if strings.TrimSpace(cfg.Protocol) == "" && strings.TrimSpace(c.NodeType) != "" {
		cfg.Protocol = strings.TrimSpace(c.NodeType)
	}
	return cfg, nil
}

func jsonObjectHasKey(raw json.RawMessage, key string) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return false
	}
	_, ok := fields[key]
	return ok
}

func decodeNodeConfig(raw json.RawMessage) (NodeConfig, error) {
	var cfg NodeConfig
	if err := json.Unmarshal(raw, &cfg); err == nil && (cfg.Protocol != "" || cfg.ServerPort != 0) {
		cfg.FlowDefined = jsonObjectHasKey(raw, "flow")
		if cfg.TLSSettingsBack != nil && cfg.TLSSettings.ServerName == "" && cfg.TLSSettings.PrivateKey == "" {
			cfg.TLSSettings = *cfg.TLSSettingsBack
		}
		return cfg, nil
	}
	var wrapped struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return NodeConfig{}, err
	}
	if len(wrapped.Data) == 0 {
		return NodeConfig{}, fmt.Errorf("panel api config response missing node config")
	}
	var dataCfg NodeConfig
	if err := json.Unmarshal(wrapped.Data, &dataCfg); err != nil {
		return NodeConfig{}, err
	}
	if dataCfg.Protocol == "" && dataCfg.ServerPort == 0 {
		return NodeConfig{}, fmt.Errorf("panel api config response missing node config")
	}
	dataCfg.FlowDefined = jsonObjectHasKey(wrapped.Data, "flow")
	if dataCfg.TLSSettingsBack != nil && dataCfg.TLSSettings.ServerName == "" && dataCfg.TLSSettings.PrivateKey == "" {
		dataCfg.TLSSettings = *dataCfg.TLSSettingsBack
	}
	return dataCfg, nil
}

func ProbeNodeConfig(ctx context.Context, baseURL, token, nodeID string) (string, NodeConfig, error) {
	var lastErr error
	for _, nodeType := range []string{"vless", "hysteria2", "hysteria", "mieru", "anytls", "ssh"} {
		cfg, err := NewClient(baseURL, token, nodeID, nodeType).FetchNodeConfig(ctx)
		if err == nil {
			return nodeType, cfg, nil
		}
		lastErr = err
	}
	return "", NodeConfig{}, fmt.Errorf("probe node config failed: %w", lastErr)
}
