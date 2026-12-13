package panelapi

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testSync = `{"schema_version":2,"topology_rev":14,"topology_digest":"td_test","users_rev":"u_test","sync_interval":30,"push_interval":60,"agent":{"agent_uid":"test","node_rate_mbps":10},"outbounds":{"hop":{"type":"socks5","server":"127.0.0.1","server_port":1080}},"nodes":[
 {"node_id":"21","node_type":"vless","tag":"a","listen":"127.0.0.1","server_port":443,"outbound_ref":"hop","user_ids":[2],"vless":{"flow":"","network":"tcp","decryption":"none","tls":2,"reality":{"server_name":"board.example.com","dest":"agent.example.com:8443","short_ids":["abcd","1234"],"xver":1,"mldsa65_seed":"sample"}}},
 {"node_id":"22","node_type":"hysteria","outbound_ref":"direct","user_ids":[1],"hysteria":{"version":2,"obfs_password":"sample"}},
 {"node_id":"31","node_type":"mieru","outbound_ref":"direct","user_ids":[1,2],"mieru":{"port_bindings":[{"port_range":"10000-10002","protocol":"TCP"},{"port":1234,"protocol":"UDP"}]}},
 {"node_id":"41","node_type":"ssh","outbound_ref":"direct","user_ids":[],"ssh":{"host_private_key_ed25519":"sample"}},
 {"node_id":"42","node_type":"anytls","outbound_ref":"direct","user_ids":[],"anytls":{"padding_scheme":["a"]}}],"users":[{"id":1,"uuid":"one"},{"id":2,"uuid":"two"}]}`

func TestSyncHeadersAndConversion(t *testing.T) {
	for _, code := range []int{200, 304} {
		url, ch := serveOnce(t, response(code, ledgerHeaders, testSync))
		c := NewControlPlaneClient(url, "sample", "test")
		res, err := c.Sync(t.Context(), SyncRequest{ETag: "old", AgentRev: 9, AgentFailedRev: 13, AgentFailedDigest: "failed", LedgerEpoch: "e_test", LedgerAckedSeq: 4, LedgerPayloadHash: "digest", LedgerSealedSummary: "prev:4", AgentCore: "ssh", AgentCaps: "caps", AgentSSHPubKeys: "sample"})
		if err != nil {
			t.Fatal(err)
		}
		q := <-ch
		if q.line != "GET /api/v2/agent/sync HTTP/1.1" {
			t.Fatal(q.line)
		}
		for k, v := range map[string]string{"authorization": "Bearer sample", "if-none-match": "old", "x-agent-rev": "9", "x-agent-failed-rev": "13", "x-agent-failed-digest": "failed", "x-ledger-epoch": "e_test", "x-ledger-acked-seq": "4", "x-ledger-payload-hash": "digest", "x-ledger-sealed-summary": "prev:4", "x-agent-core": "ssh", "x-agent-caps": "caps", "x-agent-ssh-pubkeys": "sample"} {
			if q.headers[k] != v {
				t.Errorf("missing %s", k)
			}
		}
		m := res.Meta
		if res.NotModified != (code == 304) || m.ServerTime != 123 || m.PanelGeneration != "pg_test" || m.LedgerCommittedSeq != 3 || m.LedgerCommittedHash != "digest" || m.LedgerRecoveryStatus != "sealed_mismatch" || m.LedgerMissingEpochs != "prev:3..4" || m.RetryAfter != "6" || m.ETag == "" {
			t.Fatal(m)
		}
		if code == 304 {
			continue
		}
		s := res.Body
		by, err := s.ResolveUsersByInbound()
		if err != nil || len(by["a"]) != 1 || by["a"][0].ID != 2 || by["a"][0].Name != "2" || by["a"][0].Password != "two" || len(by["ssh-41-in"]) != 0 {
			t.Fatal(by, err)
		}
		topo, cfg, err := s.ToTopologyAndNodeConfigs()
		if err != nil {
			t.Fatal(err)
		}
		v := cfg["vless:21"]
		if topo.Nodes[0].Outbound.Type != "socks5" || !v.FlowDefined || v.Flow != "" || *v.Decryption != "none" || v.TLSSettings.ServerPort != "8443" || len(v.TLSSettings.ShortIDs) != 2 || v.TLSSettings.Mldsa65Seed != "sample" || cfg["ssh:41"].HostPrivateKey != "sample" || cfg["hysteria:22"].ObfsPassword != "sample" || len(cfg["mieru:31"].PortBindings) != 2 || len(cfg["anytls:42"].EffectiveAnyTLSSettings().PaddingScheme) != 1 {
			t.Fatal("conversion lost wire fields")
		}
	}
}
func TestSyncValidation(t *testing.T) {
	for _, mutate := range []func(*SyncResponse){func(s *SyncResponse) { s.SchemaVersion = 1 }, func(s *SyncResponse) { s.Nodes = nil }, func(s *SyncResponse) { s.Nodes[0].UserIDs = []int{8} }, func(s *SyncResponse) { s.Nodes[0].OutboundRef = "missing" }, func(s *SyncResponse) { s.Nodes[1].Tag = "a" }, func(s *SyncResponse) { s.Nodes[1] = s.Nodes[0] }} {
		var s SyncResponse
		json.Unmarshal([]byte(testSync), &s)
		mutate(&s)
		if s.Validate() == nil {
			t.Fatal("invalid sync accepted")
		}
	}
	s := SyncResponse{SchemaVersion: 2, Nodes: []SyncNode{}}
	if s.Validate() != nil || (Topology{}).Validate() == nil {
		t.Fatal("empty local and V2 validation must differ")
	}
}
func TestBootstrapAndEnv(t *testing.T) {
	url, ch := serveOnce(t, response(200, "", `{"agent_uid":"test","token":"sample","panel_generation":"pg_test"}`))
	c := NewControlPlaneClient(url, "", "test")
	got, err := c.Bootstrap(t.Context(), BootstrapRequest{"once", "test", "mini-agent-shell"})
	if err != nil {
		t.Fatal(err)
	}
	q := <-ch
	if q.line != "POST /api/v2/agent/bootstrap HTTP/1.1" || string(q.body) != `{"bootstrap_token":"once","agent_uid":"test","agent_type":"mini-agent-shell"}` {
		t.Fatal(q.line)
	}
	path := filepath.Join(t.TempDir(), "agent.env")
	os.WriteFile(path, []byte("# keep\nA=1"), 0600)
	for _, v := range []string{"before", got.Token} {
		if err := WriteEnvTokenFile(path, v); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(path)
	fi, _ := os.Stat(path)
	if string(b) != "# keep\nA=1\nPANEL_TOKEN=sample\n" || runtime.GOOS != "windows" && fi.Mode().Perm() != 0600 {
		t.Fatal("env lost content or permissions")
	}
	if WriteEnvTokenFile(path, "bad\nvalue") == nil {
		t.Fatal("accepted newline")
	}
}
func TestTrafficWire(t *testing.T) {
	for status, code := range map[int]string{400: "permanent_invalid", 422: "permanent_invalid", 409: "cursor_conflict", 503: "transient"} {
		url, ch := serveOnce(t, response(status, "", `{"error":"cursor_conflict","epoch_status":"sealed","last_seq":9}`))
		c := NewControlPlaneClient(url, "sample", "test")
		_, err := c.PushTrafficRaw(t.Context(), "e", 4, []byte("  {}"))
		var apiErr *TrafficAPIError
		if !errors.As(err, &apiErr) || apiErr.Code != code || status == 409 && apiErr.LastSeq != 9 {
			t.Fatal(err)
		}
		q := <-ch
		if q.headers["idempotency-key"] != "e:4" || string(q.body) != "  {}" || !strings.HasPrefix(q.line, "POST /api/v2/agent/traffic ") {
			t.Fatal(q.line)
		}
	}
	url, ch := serveOnce(t, response(200, "", `{"recovery_id":"rec_test","new_epoch":"next"}`))
	c := NewControlPlaneClient(url, "sample", "test")
	_, err := c.RecoverTraffic(t.Context(), TrafficRecoverRequest{"rec_test", "gen", "old", 2, []SeqRange{{2, 2}}, []int64{3}, &RecoveryInflight{4, "hash"}, "next"})
	if err != nil {
		t.Fatal(err)
	}
	q := <-ch
	if q.line != "POST /api/v2/agent/traffic/recover HTTP/1.1" || string(q.body) != `{"recovery_id":"rec_test","panel_generation":"gen","old_epoch":"old","expected_seq":2,"unrecoverable_ranges":[{"from_seq":2,"to_seq":2}],"recoverable_seqs":[3],"inflight":{"old_seq":4,"payload_hash":"hash"},"new_epoch":"next"}` {
		t.Fatal(string(q.body))
	}
}

func TestTrafficReceiptValidation(t *testing.T) {
	const envelope = `{"applied":false,"duplicate":true,"panel_generation":"gen","billing_context_id":"bill","epoch":"e","seq":4`
	const result = `,"result":{"accepted_count":1,"accepted_raw_u":10,"accepted_raw_d":12,"rejected":[{"item_key":"22:5","node_id":22,"user_id":5,"reason":"gone"}]}}`
	for _, body := range []string{envelope + result, envelope + "}", envelope + `,"result":null}`, strings.Replace(envelope+result, `"seq":4`, `"seq":5`, 1)} {
		url, ch := serveOnce(t, response(200, "", body))
		c := NewControlPlaneClient(url, "sample", "test")
		got, err := c.PushTrafficRaw(t.Context(), "e", 4, []byte("{}"))
		if (<-ch).headers["idempotency-key"] != "e:4" {
			t.Fatal("incorrect key")
		}
		if body != envelope+result {
			var apiErr *TrafficAPIError
			if !errors.As(err, &apiErr) || apiErr.Code != "transient" {
				t.Fatal("invalid receipt cleared inflight", err)
			}
			continue
		}
		requireOK(t, err)
		r := got.Result
		if !got.Duplicate || got.Applied || got.BillingContextID != "bill" || r.AcceptedCount != 1 || r.AcceptedRawU != 10 || r.AcceptedRawD != 12 || len(r.Rejected) != 1 || r.Rejected[0] != (RejectedItem{"22:5", 22, 5, "gone"}) {
			t.Fatal(got)
		}
	}
	url, _ := serveOnce(t, response(409, "", `{"error":"seq_gap","expected_seq":2,"panel_generation":"gen"}`))
	_, err := NewControlPlaneClient(url, "sample", "test").PushTrafficRaw(t.Context(), "e", 4, nil)
	var gap *TrafficAPIError
	if !errors.As(err, &gap) || gap.Code != "seq_gap" || gap.ExpectedSeq != 2 || gap.PanelGeneration != "gen" {
		t.Fatal(err)
	}
}
