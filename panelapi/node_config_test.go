package panelapi

import (
	"testing"
)

func TestResolveVLESSDecryptionFromEncryptionSettings(t *testing.T) {
	raw := []byte(`{
		"protocol": "vless",
		"server_port": 443,
		"network": "tcp",
		"tls": 2,
		"flow": "xtls-rprx-vision",
		"encryption": "mlkem768x25519plus",
		"encryption_settings": {
			"mode": "native",
			"ticket": "600s",
			"server_padding": "100-111-1111.75-0-111.50-0-3333",
			"private_key": "test-pq-priv-key"
		},
		"tls_settings": {
			"server_name": "board.example.com",
			"dest": "board.example.com",
			"server_port": "443",
			"short_id": "1a2b3c4d",
			"private_key": "reality-priv-key",
			"mldsa65Seed": "mldsa65-seed-val",
			"xver": "1"
		}
	}`)
	cfg, err := decodeNodeConfig(raw)
	if err != nil {
		t.Fatalf("decodeNodeConfig: %v", err)
	}
	dec, err := cfg.ResolveVLESSDecryption()
	if err != nil {
		t.Fatalf("ResolveVLESSDecryption: %v", err)
	}
	want := "mlkem768x25519plus.native.600s.100-111-1111.75-0-111.50-0-3333.test-pq-priv-key"
	if dec != want {
		t.Fatalf("decryption = %q, want %q", dec, want)
	}
	tlsCfg := cfg.EffectiveTLSSettings()
	if tlsCfg.Mldsa65Seed != "mldsa65-seed-val" {
		t.Fatalf("mldsa65Seed = %q", tlsCfg.Mldsa65Seed)
	}
	if tlsCfg.Xver.Uint64() != 1 {
		t.Fatalf("xver = %d, want 1", tlsCfg.Xver.Uint64())
	}
}

func TestResolveVLESSDecryptionDefaultsToNone(t *testing.T) {
	var cfg NodeConfig
	dec, err := cfg.ResolveVLESSDecryption()
	if err != nil {
		t.Fatalf("ResolveVLESSDecryption: %v", err)
	}
	if dec != "none" {
		t.Fatalf("decryption = %q, want none", dec)
	}
}

func TestDecodeNodeConfigFlowDefined(t *testing.T) {
	cases := []struct {
		name        string
		raw         string
		wantFlow    string
		wantDefined bool
	}{
		{
			name:        "explicit vision",
			raw:         `{"protocol":"vless","server_port":443,"flow":"xtls-rprx-vision"}`,
			wantFlow:    "xtls-rprx-vision",
			wantDefined: true,
		},
		{
			name:        "explicit empty",
			raw:         `{"protocol":"vless","server_port":443,"flow":""}`,
			wantFlow:    "",
			wantDefined: true,
		},
		{
			name:        "explicit null",
			raw:         `{"protocol":"vless","server_port":443,"flow":null}`,
			wantFlow:    "",
			wantDefined: true,
		},
		{
			name:        "omitted",
			raw:         `{"protocol":"vless","server_port":443}`,
			wantFlow:    "",
			wantDefined: false,
		},
		{
			name:        "wrapped data explicit vision",
			raw:         `{"data":{"protocol":"vless","server_port":443,"flow":"xtls-rprx-vision"}}`,
			wantFlow:    "xtls-rprx-vision",
			wantDefined: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := decodeNodeConfig([]byte(tc.raw))
			if err != nil {
				t.Fatalf("decodeNodeConfig: %v", err)
			}
			if cfg.Flow != tc.wantFlow || cfg.FlowDefined != tc.wantDefined {
				t.Fatalf("got Flow=%q FlowDefined=%v, want Flow=%q FlowDefined=%v",
					cfg.Flow, cfg.FlowDefined, tc.wantFlow, tc.wantDefined)
			}
		})
	}
}
