package main

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"mini-sb-agent/panelapi"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
)

func checkV2(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type panelRequest struct {
	line    string
	headers map[string]string
	body    []byte
}

type testPanel struct {
	t        *testing.T
	url      string
	replies  chan func(panelRequest) string
	requests chan panelRequest
}

// Script one exchange at a time. No HTTP server package is needed even for
// these tests, and the headers are inspected exactly as sent on the wire.
func startTestPanel(t *testing.T) *testPanel {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	checkV2(t, err)
	p := &testPanel{t: t, url: "http://" + ln.Addr().String(), replies: make(chan func(panelRequest) string, 16), requests: make(chan panelRequest, 16)}
	done := make(chan struct{})
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); ln.Close(); <-done })
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			rd := bufio.NewReader(conn)
			line, _ := rd.ReadString('\n')
			q := panelRequest{line: strings.TrimSpace(line), headers: map[string]string{}}
			for {
				s, err := rd.ReadString('\n')
				if err != nil || s == "\r\n" {
					break
				}
				k, v, _ := strings.Cut(s, ":")
				q.headers[strings.ToLower(k)] = strings.TrimSpace(v)
			}
			size, _ := strconv.Atoi(q.headers["content-length"])
			q.body = make([]byte, size)
			if _, err := io.ReadFull(rd, q.body); err != nil {
				conn.Close()
				continue
			}
			select {
			case reply := <-p.replies:
				response := reply(q)
				io.WriteString(conn, response)
			case <-stop:
				conn.Close()
				return
			case <-time.After(3 * time.Second):
				t.Error("unexpected panel request")
			}
			conn.Close()
			select {
			case p.requests <- q:
			case <-stop:
				return
			}
		}
	}()
	return p
}

func (p *testPanel) take() panelRequest {
	p.t.Helper()
	select {
	case q := <-p.requests:
		return q
	case <-time.After(6 * time.Second):
		p.t.Fatal("timed out waiting for a panel request")
		return panelRequest{}
	}
}

func wireResponse(status int, headers string, body any) string {
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	return fmt.Sprintf("HTTP/1.1 %d Test\r\n%sContent-Length: %d\r\n\r\n%s", status, headers, len(data), data)
}

func (p *testPanel) syncReply(status int, v panelapi.SyncResponse) {
	p.replies <- func(q panelRequest) string {
		if q.line != "GET /api/v2/agent/sync HTTP/1.1" {
			p.t.Error("expected sync request")
		}
		headers := "ETag: \"sync-test\"\r\nX-Panel-Generation: pg_test\r\nX-Ledger-Recovery-Status: ok\r\nX-Ledger-Committed-Seq: " + q.headers["x-ledger-acked-seq"] + "\r\nX-Ledger-Committed-Hash: " + q.headers["x-ledger-payload-hash"] + "\r\n"
		if status == 304 {
			return wireResponse(status, headers, nil)
		}
		return wireResponse(status, headers, v)
	}
}

func trafficReceipt(q panelRequest) string {
	var batch panelapi.TrafficV2Payload
	json.Unmarshal(q.body, &batch)
	return wireResponse(200, "", panelapi.TrafficV2Response{Applied: true, Epoch: batch.Epoch, Seq: batch.Seq, PanelGeneration: "pg_test", BillingContextID: "billing-test", Result: panelapi.TrafficResult{AcceptedCount: len(batch.Items)}})
}

func testV2Options(t *testing.T, p *testPanel) v2Options {
	return v2Options{uid: "test-agent", url: p.url, dir: t.TempDir(), token: rand.Text(), every: time.Hour}
}

func testRuntime(t *testing.T, c v2Options) *v2Runtime {
	t.Helper()
	r, err := newV2(t.Context(), c)
	checkV2(t, err)
	t.Cleanup(func() { r.closeData(); r.users.Close() })
	return r
}

func testTopology(rev int64, nodes ...panelapi.SyncNode) panelapi.SyncResponse {
	if nodes == nil {
		nodes = []panelapi.SyncNode{}
	}
	return panelapi.SyncResponse{SchemaVersion: 2, TopologyRev: rev, TopologyDigest: fmt.Sprintf("td_%d", rev), Agent: panelapi.SyncAgent{AgentUID: "test-agent"}, Nodes: nodes,
		Users: []panelapi.User{{ID: 1, UUID: "00000000-0000-4000-8000-000000000001"}, {ID: 2, UUID: "00000000-0000-4000-8000-000000000002"}}}
}

func reservePort(t *testing.T, protocol string) (int, io.Closer) {
	t.Helper()
	if protocol == "vless" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		checkV2(t, err)
		return ln.Addr().(*net.TCPAddr).Port, ln
	}
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	checkV2(t, err)
	return c.LocalAddr().(*net.UDPAddr).Port, c
}

func testNode(t *testing.T, protocol string, id int, users ...int) panelapi.SyncNode {
	t.Helper()
	port, listener := reservePort(t, protocol)
	defer listener.Close()
	n := panelapi.SyncNode{NodeID: strconv.Itoa(id), NodeType: protocol, Listen: "127.0.0.1", ServerPort: port, UserIDs: users, OutboundRef: "direct"}
	if protocol == "vless" {
		key, err := ecdh.X25519().GenerateKey(rand.Reader)
		checkV2(t, err)
		n.VLESS = &panelapi.VLESSConfig{Network: "tcp", Decryption: "none", TLS: 2, Reality: &panelapi.RealityConfig{ServerName: "mask.example.com", Dest: "127.0.0.1:1", PrivateKey: base64.RawURLEncoding.EncodeToString(key.Bytes()), ShortIDs: []string{"abcd", "1234"}}}
	} else {
		n.Hysteria = &panelapi.HysteriaConfig{Version: 2, ServerName: "mask.example.com"}
	}
	return n
}

func testProtocol(t *testing.T) string {
	t.Helper()
	if vlessBuildEnabled {
		return "vless"
	}
	if hysteria2BuildEnabled {
		return "hysteria"
	}
	t.Skip("build has no proxy inbounds")
	return ""
}

func TestV2BootstrapAndTokenPriority(t *testing.T) {
	p := startTestPanel(t)
	c := testV2Options(t, p)
	t.Setenv("PANEL_TOKEN", "")
	c.token = ""
	oneTime, issued := rand.Text(), rand.Text()
	t.Setenv("BOOTSTRAP_TOKEN", oneTime)
	c.envFile = filepath.Join(c.dir, "env")
	checkV2(t, os.WriteFile(c.envFile, []byte("PANEL_V2=1\n"), 0600))
	p.replies <- func(q panelRequest) string {
		return wireResponse(200, "", panelapi.BootstrapResponse{AgentUID: c.uid, Token: issued, PanelGeneration: "pg_test"})
	}
	r := testRuntime(t, c)
	q := p.take()
	var req panelapi.BootstrapRequest
	checkV2(t, json.Unmarshal(q.body, &req))
	if q.line != "POST /api/v2/agent/bootstrap HTTP/1.1" || q.headers["user-agent"] != "mini-sb-agent/2" || req.AgentUID != c.uid || req.AgentType != agentCore || req.BootstrapToken != oneTime {
		t.Fatal("incorrect bootstrap request")
	}
	data, err := os.ReadFile(c.envFile)
	checkV2(t, err)
	fi, err := os.Stat(c.envFile)
	checkV2(t, err)
	if string(data) != "PANEL_V2=1\nPANEL_TOKEN="+issued+"\n" || runtime.GOOS != "windows" && fi.Mode().Perm() != 0600 {
		t.Fatal("incorrect token file or permissions")
	}
	if r.cfg.token != "" || r.cfg.bootstrap != "" || r.client.Token != issued {
		t.Fatal("incorrect runtime token handling")
	}
	t.Setenv("BOOTSTRAP_TOKEN", "")
	again := testRuntime(t, c)
	if again.client.Token != issued || again.box.State.PanelGeneration != "pg_test" || again.box.State.Epoch != r.box.State.Epoch {
		t.Fatal("token or generation lost on restart")
	}
	envToken := rand.Text()
	t.Setenv("PANEL_TOKEN", envToken)
	if testRuntime(t, c).client.Token != envToken {
		t.Fatal("environment should override the token file")
	}
	c.token = rand.Text()
	if testRuntime(t, c).client.Token != c.token {
		t.Fatal("flag should override environment")
	}
}

func TestV2PromoteListenersAndIsolation(t *testing.T) {
	for _, protocol := range []string{"vless", "hysteria"} {
		if protocol == "vless" && !vlessBuildEnabled || protocol == "hysteria" && !hysteria2BuildEnabled {
			continue
		}
		t.Run(protocol, func(t *testing.T) {
			r := testRuntime(t, testV2Options(t, startTestPanel(t)))
			first, second := testNode(t, protocol, 21, 1), testNode(t, protocol, 22, 2)
			for first.ServerPort == second.ServerPort {
				second = testNode(t, protocol, 22, 2)
			}
			if second.VLESS != nil {
				second.VLESS.Flow = "xtls-rprx-vision"
			}
			first.OutboundRef = "hop"
			v := testTopology(1, first, second)
			v.Outbounds = map[string]panelapi.OutboundSpec{"hop": {Type: "socks5", Server: "127.0.0.1", ServerPort: 1080, Username: "sample", Password: rand.Text()}}
			checkV2(t, r.slots.RecordFailure(v, "previous failure"))
			checkV2(t, r.slots.WriteCandidate(v))
			checkV2(t, r.boot(t.Context()))
			if r.boxInstance == nil || r.active.TopologyRev != 1 {
				t.Fatal("candidate did not start")
			}
			if _, err := r.slots.Candidate(); !os.IsNotExist(err) {
				t.Fatal("candidate still present")
			}
			if f, err := r.slots.Failure(); err != nil || f != nil {
				t.Fatal("lock survived promotion")
			}
			good, err := r.slots.LastGood()
			checkV2(t, err)
			if good.TopologyDigest != v.TopologyDigest {
				t.Fatal("wrong slot promoted")
			}
			for i, n := range v.Nodes {
				snapshot := r.users.InboundSnapshot(n.InboundTag())
				if len(snapshot) != 1 || snapshot[i+1].ID != i+1 {
					t.Fatal("inbound membership leaked")
				}
				if n.VLESS != nil && r.users.flows[n.InboundTag()] != (FlowOverride{Set: true, Flow: n.VLESS.Flow}) {
					t.Fatal("wrong VLESS flow")
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if !errors.Is(probeListeners(ctx, r.inbounds, v), context.Canceled) {
				t.Fatal("probe ignored cancellation")
			}
			if err := probeListeners(t.Context(), nil, v); err == nil {
				t.Fatal("missing inbounds passed readiness")
			}
		})
	}
}

func TestV2RenderSettingsAndECDSA(t *testing.T) {
	r := testRuntime(t, testV2Options(t, startTestPanel(t)))
	if vlessBuildEnabled {
		n := testNode(t, "vless", 21, 1)
		n.Listen = ""
		opts, err := r.render(t.Context(), testTopology(1, n), true)
		checkV2(t, err)
		vl := opts.Inbounds[0].Options.(*option.VLESSInboundOptions)
		reality := vl.TLS.Reality
		if reality.Handshake.Server != "127.0.0.1" || reality.Handshake.ServerPort != 1 || len(reality.ShortID) != 2 || reality.ShortID[1] != "1234" || vl.TLS.ServerName != "mask.example.com" {
			t.Fatal("Reality settings lost")
		}
		if opts.Route.Final != "block" || len(opts.Route.Rules) != 1 {
			t.Fatal("route must fail closed")
		}
	}
	if !hysteria2BuildEnabled {
		return
	}
	n := testNode(t, "hysteria", 22, 1)
	n.Hysteria.UpMbps, n.Hysteria.DownMbps, n.Hysteria.IgnoreClientBandwidth = 11, 22, true
	n.Hysteria.Obfs, n.Hysteria.ObfsPassword = "salamander", rand.Text()
	v := testTopology(2, n)
	_, err := r.render(t.Context(), v, true)
	checkV2(t, err)
	keyPath, certPath := filepath.Join(r.cfg.dir, "key-22.pem"), filepath.Join(r.cfg.dir, "cert-22.pem")
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatal("dry run created key")
	}
	opts, err := r.render(t.Context(), v, false)
	checkV2(t, err)
	h := opts.Inbounds[0].Options.(*option.Hysteria2InboundOptions)
	if h.UpMbps != 11 || h.DownMbps != 22 || !h.IgnoreClientBandwidth || h.Obfs == nil || h.Obfs.Password != n.Hysteria.ObfsPassword || h.TLS.KeyPath != keyPath || h.TLS.CertificatePath != certPath {
		t.Fatal("HY2 settings lost")
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	checkV2(t, err)
	key, ok := pair.PrivateKey.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		t.Fatal("expected ECDSA P-256")
	}
	for _, path := range []string{keyPath, certPath} {
		fi, err := os.Stat(path)
		checkV2(t, err)
		if runtime.GOOS != "windows" && fi.Mode().Perm() != 0600 {
			t.Fatal("insecure certificate permissions")
		}
	}
}

func TestV2FailureLockHotRevocationsAndRate(t *testing.T) {
	p := startTestPanel(t)
	c := testV2Options(t, p)
	r := testRuntime(t, c)
	protocol := testProtocol(t)
	first, other := testNode(t, protocol, 21, 1), testNode(t, protocol, 22, 1)
	for first.ServerPort == other.ServerPort {
		other = testNode(t, protocol, 22, 1)
	}
	good := testTopology(1, first, other)
	checkV2(t, r.slots.WriteCandidate(good))
	checkV2(t, r.slots.PromoteCandidate())
	port, occupied := reservePort(t, protocol)
	defer occupied.Close()
	bad := testTopology(2, first)
	bad.Nodes[0].ServerPort = port
	bad.Nodes[0].Tag = "changed"
	bad.Nodes[0].UserIDs = []int{2}
	checkV2(t, r.slots.WriteCandidate(bad))
	checkV2(t, r.boot(t.Context()))
	lock, err := r.slots.Failure()
	checkV2(t, err)
	if lock == nil || lock.TopologyRev != 2 || lock.TopologyDigest != bad.TopologyDigest || lock.FailCount != 1 || lock.NextRetryAt.Sub(lock.FailedAt) != time.Minute {
		t.Fatal("missing failure lock or wrong backoff")
	}
	if _, err := r.slots.Candidate(); !os.IsNotExist(err) {
		t.Fatal("failed candidate remained active")
	}
	live := r.boxInstance
	if live == nil || r.active.TopologyRev != 1 || len(r.users.InboundSnapshot(other.InboundTag())) != 0 || r.users.InboundSnapshot(first.InboundTag())[1].ID != 0 || r.users.InboundSnapshot(first.InboundTag())[2].ID != 2 {
		t.Fatal("fallback admitted stale users")
	}
	persisted, err := r.slots.LastGood()
	checkV2(t, err)
	if persisted.Nodes[0].UserIDs[0] != 2 || len(persisted.Nodes[1].UserIDs) != 0 {
		t.Fatal("revocation did not survive restart")
	}
	rx, tx, _, _ := r.users.DirectionalLimiters(good.Users[1].UUID)
	if rx == nil || tx == nil || rx.Rate() != 0 {
		t.Fatal("missing unlimited node pair")
	}
	client, server := net.Pipe()
	defer client.Close()
	conn := r.hook.RoutedConnection(t.Context(), server, adapter.InboundContext{Inbound: first.InboundTag(), User: good.Users[1].UUID}, nil, nil)
	defer conn.Close()
	checkV2(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	for i, rate := range []int{4, 0} {
		bad.Agent.NodeRateMbps = rate
		bad.SyncInterval, bad.PushInterval = 10+i, 33+i
		if i == 0 {
			bad.Nodes[0].UserIDs = []int{1, 2}
		} else {
			bad.Nodes[0].UserIDs = []int{2}
		}
		p.syncReply(200, bad)
		restart, err := r.sync(t.Context(), false)
		checkV2(t, err)
		q := p.take()
		if q.headers["x-agent-failed-rev"] != "2" || q.headers["x-agent-failed-digest"] != bad.TopologyDigest || q.headers["x-agent-rev"] != "0" || i == 1 && q.headers["if-none-match"] == "" {
			t.Fatal("incorrect lock or revision headers")
		}
		if restart || live != r.boxInstance || r.syncEvery != time.Duration(10+i)*time.Second || r.pushEvery != time.Duration(33+i)*time.Second || len(r.users.InboundSnapshot(first.InboundTag())) != 2-i {
			t.Fatal("locked topology failed hot update")
		}
		nextRX, nextTX, _, _ := r.users.DirectionalLimiters(good.Users[1].UUID)
		if rx != nextRX || tx != nextTX || rx.Rate() != mbpsToBytes(rate) || tx.Rate() != rx.Rate() || tx.Closed() {
			t.Fatal("node rate update changed limiter identity or wrong rate")
		}
		read := make(chan error, 1)
		go func() { _, err := io.ReadFull(client, make([]byte, 64)); read <- err }()
		_, err = conn.Write(make([]byte, 64))
		checkV2(t, err)
		checkV2(t, <-read)
	}
	if r.hook.SnapshotDelta()[first.InboundTag()]["2"][1] != 128 {
		t.Fatal("live connection accounting interrupted")
	}
	lock.NextRetryAt = time.Now().Add(-time.Minute)
	data, err := json.Marshal(lock)
	checkV2(t, err)
	checkV2(t, os.WriteFile(filepath.Join(c.dir, "topology.failure-lock.json"), data, 0600))
	q, err := r.request()
	checkV2(t, err)
	if q.ETag != "" {
		t.Fatal("retry needs an unconditional sync")
	}
	c.retry = true
	again := testRuntime(t, c)
	if f, err := again.slots.Failure(); err != nil || f != nil {
		t.Fatal("explicit retry did not clear failure lock")
	}
}

func TestV2SIGHUPAndStop(t *testing.T) {
	p := startTestPanel(t)
	c := testV2Options(t, p)
	wake := make(chan os.Signal, 1)
	c.wake = wake
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	p.syncReply(200, testTopology(1))
	checkV2(t, panelapi.NewTopologySlotStore(c.dir).WriteCandidate(testTopology(1)))
	go func() { code, _ := runV2(ctx, c); done <- code }()
	p.take()
	p.syncReply(304, panelapi.SyncResponse{})
	wake <- syscall.SIGHUP
	if p.take().headers["x-agent-rev"] != "1" {
		t.Fatal("SIGHUP did not wake a live runtime")
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("stop code=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown hung")
	}
}

func TestV1DualNodeIsolation(t *testing.T) {
	if !vlessBuildEnabled || !hysteria2BuildEnabled {
		t.Skip("dual-node mode requires both inbounds")
	}
	p := startTestPanel(t)
	r := testRuntime(t, testV2Options(t, p))
	vl, hy := testNode(t, "vless", 21), testNode(t, "hysteria", 22)
	vl.Tag, hy.Tag = "vless-in", "hy2-in"
	checkV2(t, r.start(t.Context(), testTopology(1, vl, hy)))
	nodes, err := dualNodeSpecs(collectInbounds(r.boxInstance), "21", "vless", "22", "hysteria")
	checkV2(t, err)
	if nodes[0].InboundTag() != "vless-in" || nodes[1].InboundTag() != "hy2-in" {
		t.Fatal("incorrect V1 mapping")
	}
	for i := range nodes {
		p.replies <- func(q panelRequest) string {
			if !strings.Contains(q.line, "node_id="+nodes[i].NodeID) {
				t.Error("unexpected V1 node")
			}
			return wireResponse(200, "", panelapi.UserList{Users: r.active.Users[i : i+1]})
		}
	}
	panel := newTopologyPanel(p.url, "", nodes, func(byNode map[string][]panelapi.User) error {
		return r.users.ApplyBoxByInbound(r.inbounds, groupNodeUsers(nodes, byNode))
	})
	merged, err := panel.FetchUsers(t.Context())
	checkV2(t, err)
	callback := newPanelUsersCallback(true, r.users, r.hook, func() map[string]adapter.Inbound { return r.inbounds })
	checkV2(t, callback(merged))
	for i, n := range nodes {
		got := r.users.InboundSnapshot(n.InboundTag())
		if len(got) != 1 || got[i+1].ID != i+1 {
			t.Fatal("V1 users leaked across inbounds")
		}
	}
}

func TestV2InvalidCandidateRetainsHotUpdate(t *testing.T) {
	p := startTestPanel(t)
	r := testRuntime(t, testV2Options(t, p))
	n := testNode(t, testProtocol(t), 21, 1)
	checkV2(t, r.slots.WriteCandidate(testTopology(1, n)))
	checkV2(t, r.boot(t.Context()))
	n.UserIDs = []int{2}
	v := testTopology(2, n, panelapi.SyncNode{NodeID: "42", NodeType: "ssh", OutboundRef: "direct", ServerPort: 22})
	p.syncReply(200, v)
	restart, err := r.sync(t.Context(), false)
	if restart || err == nil {
		t.Fatal("unsupported candidate must fail validation before writing")
	}
	if _, err := r.slots.Candidate(); !os.IsNotExist(err) {
		t.Fatal("invalid candidate persisted")
	}
	if f, err := r.slots.Failure(); err != nil || f == nil || f.TopologyRev != 2 {
		t.Fatal("invalid candidate was not locked")
	}
	members := r.users.InboundSnapshot(n.InboundTag())
	if len(members) != 1 || members[2].ID != 2 {
		t.Fatal("invalid candidate suppressed hot update")
	}
	for _, kind := range []string{"anytls", "ssh", "mieru", "unknown"} {
		if validateTopologyCapabilities(panelapi.Topology{Nodes: []panelapi.NodeSpec{{NodeType: kind, Outbound: panelapi.OutboundSpec{Type: "direct"}}}}, currentBuildCapabilities()) == nil {
			t.Fatalf("accepted unsupported %s", kind)
		}
	}
}

func TestV2EmptyHandoffAndRedeploy(t *testing.T) {
	p := startTestPanel(t)
	c := testV2Options(t, p)
	r := testRuntime(t, c)
	checkV2(t, r.boot(t.Context()))
	if r.active.TopologyRev != 0 || r.boxInstance != nil {
		t.Fatal("initial control plane must be idle")
	}
	checkV2(t, r.box.SetPanelGeneration("pg_test"))
	delta := panelapi.PendingTraffic{"vless:21": {1: {31, 41}}}
	checkV2(t, r.box.Checkpoint(1, delta, nil, time.Now(), false))
	checkV2(t, r.box.Freeze())
	checkV2(t, r.box.Checkpoint(1, delta, nil, time.Now(), false))
	empty := testTopology(2)
	checkV2(t, r.slots.WriteCandidate(empty))
	checkV2(t, r.boot(t.Context()))
	if r.active.TopologyRev != 2 || r.boxInstance != nil {
		t.Fatal("empty topology did not promote cleanly")
	}
	p.syncReply(200, empty)
	p.replies <- trafficReceipt
	p.replies <- trafficReceipt
	restart, err := r.sync(t.Context(), false)
	checkV2(t, err)
	if restart || r.box.State.AckedTopologyRev != 0 || r.box.State.LastAckedSeq != 2 {
		t.Fatal("must drain both batches before confirming a detach")
	}
	q := p.take()
	var caps BuildCapabilities
	checkV2(t, json.Unmarshal([]byte(q.headers["x-agent-caps"]), &caps))
	if caps != currentBuildCapabilities() || !caps.Socks5Outbound || q.headers["x-agent-core"] != agentCore || q.headers["x-ledger-epoch"] == "" || q.headers["authorization"] != "Bearer "+c.token {
		t.Fatal("missing agent or ledger headers")
	}
	if _, ok := q.headers["x-ledger-sealed-summary"]; !ok {
		t.Fatal("missing sealed epoch summary")
	}
	for seq := int64(1); seq <= 2; seq++ {
		var batch panelapi.TrafficV2Payload
		checkV2(t, json.Unmarshal(p.take().body, &batch))
		if batch.Seq != seq || batch.TopologyRev != 1 || len(batch.Items) != 1 || batch.Items[0].ItemKey != "21:1" {
			t.Fatal("incorrect handoff batch")
		}
	}
	p.syncReply(304, empty)
	restart, err = r.sync(t.Context(), false)
	checkV2(t, err)
	q = p.take()
	if restart || q.headers["if-none-match"] == "" || q.headers["x-ledger-acked-seq"] != "2" || q.headers["x-ledger-payload-hash"] == "" || r.box.State.AckedTopologyRev != 2 {
		t.Fatal("304 did not reconcile and advance healthy empty revision")
	}
	p.syncReply(200, testTopology(3, testNode(t, testProtocol(t), 23, 1)))
	restart, err = r.sync(t.Context(), false)
	checkV2(t, err)
	if !restart || p.take().headers["x-agent-rev"] != "2" {
		t.Fatal("redeployment not accepted")
	}
	next, err := r.slots.Candidate()
	checkV2(t, err)
	if next.TopologyRev != 3 {
		t.Fatal("wrong candidate revision")
	}
}

func TestV2ConflictResetsUncheckpointedDelta(t *testing.T) {
	p := startTestPanel(t)
	r := testRuntime(t, testV2Options(t, p))
	n := testNode(t, testProtocol(t), 21, 1)
	r.active = testTopology(1, n)
	checkV2(t, r.users.ApplyBox(nil, r.active.Users))
	checkV2(t, r.box.SetPanelGeneration("pg_test"))
	counter := r.hook.tc(n.InboundTag()).GetCounter("1")
	counter.UpCounter.Add(17)
	original := r.box.Path
	r.box.Path = filepath.Join(original, "invalid")
	if r.checkpoint() == nil || len(r.hook.SnapshotDelta()) == 0 {
		t.Fatal("failed checkpoint consumed counters")
	}
	r.box.Path = original
	checkV2(t, r.checkpoint())
	if r.box.State.Pending[n.Key()][1][0] != 17 || len(r.hook.SnapshotDelta()) != 0 {
		t.Fatal("wrong checkpoint mapping")
	}
	counter.DownCounter.Add(19)
	oldEpoch := r.box.State.Epoch
	p.syncReply(200, r.active)
	p.replies <- func(panelRequest) string { return wireResponse(409, "", map[string]string{"error": "cursor_conflict"}) }
	restart, err := r.sync(t.Context(), true)
	checkV2(t, err)
	if restart || oldEpoch == r.box.State.Epoch || len(r.hook.SnapshotDelta()) != 0 || r.box.State.AckedTopologyRev != 0 {
		t.Fatal("conflict did not isolate pre-reset traffic")
	}
	counter.UpCounter.Add(3)
	checkV2(t, r.checkpoint())
	if r.box.State.Pending[n.Key()][1] != [2]int64{3, 0} {
		t.Fatal("old bytes re-entered new epoch")
	}
}

type finalBytesInbound struct {
	adapter.Inbound
	onClose func()
}

func (in finalBytesInbound) Close() error {
	err := in.Inbound.Close()
	in.onClose()
	return err
}

func TestV2CloseBeforeCheckpointAndOfflineFlush(t *testing.T) {
	p := startTestPanel(t)
	c := testV2Options(t, p)
	r := testRuntime(t, c)
	n := testNode(t, testProtocol(t), 21, 1)
	checkV2(t, r.slots.WriteCandidate(testTopology(1, n)))
	checkV2(t, r.boot(t.Context()))
	checkV2(t, r.box.SetPanelGeneration("pg_test"))
	// Emit the last bytes from the actual box Close lifecycle, after the listener closes.
	inbounds := r.boxInstance.Inbound().Inbounds()
	inbounds[0] = finalBytesInbound{inbounds[0], func() { r.hook.tc(n.InboundTag()).GetCounter("1").DownCounter.Add(73) }}
	path := r.box.Path
	p.replies <- func(q panelRequest) string {
		data, err := os.ReadFile(path)
		var state panelapi.OutboxState
		if err != nil || json.Unmarshal(data, &state) != nil || state.Inflight == nil || string(state.Inflight.RawPayload) != string(q.body) {
			t.Error("flush attempted before durable freeze")
		}
		return wireResponse(503, "", nil)
	}
	checkV2(t, r.shutdown())
	q := p.take()
	if r.boxInstance != nil || len(r.hook.SnapshotDelta()) != 0 || q.line != "POST /api/v2/agent/traffic HTTP/1.1" {
		t.Fatal("wrong shutdown order")
	}
	again := testRuntime(t, c)
	if again.box.State.Inflight == nil || string(again.box.State.Inflight.RawPayload) != string(q.body) {
		t.Fatal("offline final batch lost")
	}
	var batch panelapi.TrafficV2Payload
	checkV2(t, json.Unmarshal(q.body, &batch))
	if len(batch.Items) != 1 || batch.Items[0].D != 73 {
		t.Fatal("missing bytes from box Close")
	}
	p.replies <- trafficReceipt
	checkV2(t, again.shutdown())
	if string(p.take().body) != string(q.body) || again.box.State.LastAckedSeq != 1 {
		t.Fatal("frozen retry was not identical")
	}
}

func TestV2RunTransitionAndStartupCodes(t *testing.T) {
	p := startTestPanel(t)
	c := testV2Options(t, p)
	p.syncReply(200, testTopology(1, testNode(t, testProtocol(t), 21, 1)))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	code, err := runV2(ctx, c)
	if err != nil || code != 75 {
		t.Fatalf("transition code=%d err=%v", code, err)
	}
	if code, err := runV2(ctx, v2Options{}); code != 1 || err == nil {
		t.Fatal("invalid options should fail startup")
	}
}
