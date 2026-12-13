package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"mini-sb-agent/counter"
	"mini-sb-agent/panelapi"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/endpoint"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/adapter/service"
	"github.com/sagernet/sing-box/dns"
	dnsTransport "github.com/sagernet/sing-box/dns/transport"
	dnsHosts "github.com/sagernet/sing-box/dns/transport/hosts"
	dnsLocal "github.com/sagernet/sing-box/dns/transport/local"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/protocol/block"
	"github.com/sagernet/sing-box/protocol/direct"
	outboundDNS "github.com/sagernet/sing-box/protocol/dns"
	"github.com/sagernet/sing-box/protocol/socks"
	badjson "github.com/sagernet/sing/common/json"
	N "github.com/sagernet/sing/common/network"
)

type Hook struct {
	byInbound sync.Map
	users     *UserManager
}

func (h *Hook) ResolveUser(user string) string {
	if h.users != nil {
		return h.users.Resolve(user)
	}
	return user
}

func (h *Hook) tc(tag string) *counter.TrafficCounter {
	if tag == "" {
		tag = "default"
	}
	if v, ok := h.byInbound.Load(tag); ok {
		return v.(*counter.TrafficCounter)
	}
	c := counter.NewTrafficCounter()
	v, _ := h.byInbound.LoadOrStore(tag, c)
	return v.(*counter.TrafficCounter)
}
func (h *Hook) RoutedConnection(ctx context.Context, conn net.Conn, m adapter.InboundContext, r adapter.Rule, o adapter.Outbound) net.Conn {
	if m.User == "" {
		return conn
	}
	nodeRead, nodeWrite, userRead, userWrite := h.directionalLimiters(m.User)
	conn = counter.NewConnCounter(conn, h.tc(m.Inbound).GetCounter(h.ResolveUser(m.User)))
	conn = counter.NewRateLimitedConn(conn, nodeRead, nodeWrite)
	conn = counter.NewRateLimitedConn(conn, userRead, userWrite)
	return conn
}
func (h *Hook) RoutedPacketConnection(ctx context.Context, conn N.PacketConn, m adapter.InboundContext, r adapter.Rule, o adapter.Outbound) N.PacketConn {
	if m.User == "" {
		return conn
	}
	nodeRead, nodeWrite, userRead, userWrite := h.directionalLimiters(m.User)
	storage := h.tc(m.Inbound).GetCounter(h.ResolveUser(m.User))
	conn = counter.NewPacketWriteCounter(conn, storage)
	conn = counter.NewRateLimitedPacketConn(conn, nodeRead, nodeWrite)
	conn = counter.NewRateLimitedPacketConn(conn, userRead, userWrite)
	conn = counter.NewPacketReadCounter(conn, storage)
	return conn
}
func (h *Hook) directionalLimiters(user string) (nodeRead, nodeWrite, userRead, userWrite *counter.RateLimiter) {
	if h.users == nil {
		return nil, nil, nil, nil
	}
	return h.users.DirectionalLimiters(user)
}
func (h *Hook) Snapshot(reset bool) map[string]map[string][2]int64 {
	out := map[string]map[string][2]int64{}
	h.byInbound.Range(func(k, v any) bool {
		out[k.(string)] = v.(*counter.TrafficCounter).Snapshot(reset)
		return true
	})
	return out
}
func (h *Hook) SnapshotDelta() map[string]map[string][2]int64 {
	out := map[string]map[string][2]int64{}
	h.byInbound.Range(func(k, v any) bool {
		delta := v.(*counter.TrafficCounter).SnapshotDelta()
		if len(delta) > 0 {
			out[k.(string)] = delta
		}
		return true
	})
	return out
}
func (h *Hook) CommitSnapshot(snapshot map[string]map[string][2]int64) {
	for inboundTag, users := range snapshot {
		if v, ok := h.byInbound.Load(inboundTag); ok {
			v.(*counter.TrafficCounter).CommitSnapshot(users)
		}
	}
}
func (h *Hook) RemoveAbsent(active map[string]struct{}) {
	h.byInbound.Range(func(k, v any) bool {
		v.(*counter.TrafficCounter).RemoveAbsent(active)
		return true
	})
}

func minimalContext(parent context.Context) context.Context {
	inbounds := inbound.NewRegistry()
	registerVLESSInbound(inbounds)
	registerHysteria2Inbound(inbounds)
	registerOptionalInbounds(inbounds)

	outbounds := outbound.NewRegistry()
	direct.RegisterOutbound(outbounds)
	socks.RegisterOutbound(outbounds)
	block.RegisterOutbound(outbounds)
	outboundDNS.RegisterOutbound(outbounds)
	registerShadowsocksOutbound(outbounds)

	dnsTransports := dns.NewTransportRegistry()
	dnsTransport.RegisterUDP(dnsTransports)
	dnsTransport.RegisterTCP(dnsTransports)
	dnsLocal.RegisterTransport(dnsTransports)
	dnsHosts.RegisterTransport(dnsTransports)

	return box.Context(parent, inbounds, outbounds, endpoint.NewRegistry(), dnsTransports, service.NewRegistry())
}

type hy2Tuning struct {
	Enabled               bool
	UpMbps                int
	DownMbps              int
	IgnoreClientBandwidth bool
	BrutalDebug           bool
}

func loadOptions(path string) (option.Options, error) {
	return loadOptionsWithHY2Tuning(path, hy2Tuning{})
}

func loadOptionsWithHY2Tuning(path string, tuning hy2Tuning) (option.Options, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return option.Options{}, err
	}
	ctx := minimalContext(context.Background())
	opts, err := badjson.UnmarshalExtendedContext[option.Options](ctx, data)
	if err != nil {
		return option.Options{}, err
	}
	// Default log level to "warn" to avoid TRACE/DEBUG/INFO spam on
	// low-memory nodes.  Operators can still override via config.json.
	if opts.Log == nil {
		opts.Log = &option.LogOptions{Level: "warn", Timestamp: true}
	} else if opts.Log.Level == "" {
		opts.Log.Level = "warn"
	}
	applyHY2Tuning(&opts, tuning)
	return opts, nil
}

func applyHY2Tuning(opts *option.Options, tuning hy2Tuning) {
	if opts == nil || !tuning.Enabled {
		return
	}
	for i := range opts.Inbounds {
		if opts.Inbounds[i].Type != "hysteria2" {
			continue
		}
		hy2, ok := opts.Inbounds[i].Options.(*option.Hysteria2InboundOptions)
		if !ok || hy2 == nil {
			continue
		}
		if tuning.UpMbps > 0 {
			hy2.UpMbps = tuning.UpMbps
		}
		if tuning.DownMbps > 0 {
			hy2.DownMbps = tuning.DownMbps
		}
		if tuning.IgnoreClientBandwidth {
			hy2.IgnoreClientBandwidth = true
		}
		if tuning.BrutalDebug {
			hy2.BrutalDebug = true
		}
	}
}

func loadLocalUsers(path string) ([]panelapi.User, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return panelapi.ParseUsers(data)
}

func collectInbounds(b *box.Box) map[string]adapter.Inbound {
	out := make(map[string]adapter.Inbound)
	for _, in := range b.Inbound().Inbounds() {
		out[in.Tag()] = in
	}
	return out
}

// serveStats serves the local stats API with a hand-rolled HTTP/1.1 responder.
// net/http is deliberately not used: it is the last anchor keeping the whole
// net/http server machinery (and its init pages) in the agent binary.
func serveStats(ctx context.Context, listen string, h *Hook) error {
	var ln net.Listener
	var err error
	if strings.HasPrefix(listen, "unix:") {
		path := strings.TrimPrefix(listen, "unix:")
		_ = os.Remove(path)
		ln, err = net.Listen("unix", path)
		if err == nil {
			// Restrict the socket to its owner: traffic stats are not for
			// other local users.
			_ = os.Chmod(path, 0o600)
		}
	} else {
		ln, err = net.Listen("tcp", listen)
	}
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	log.Println("stats api", listen)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func(conn net.Conn) {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			request, err := readHTTPRequest(conn)
			if err != nil {
				return
			}
			var status, contentType, body string
			switch {
			case strings.HasPrefix(request.target, "/stats"):
				reset := strings.Contains(request.target, "reset=1")
				delta := strings.Contains(request.target, "delta=1")
				var payload any
				if delta {
					payload = h.SnapshotDelta()
				} else {
					payload = h.Snapshot(reset)
				}
				data, err := json.Marshal(payload)
				if err != nil {
					status, contentType, body = "500 Internal Server Error", "text/plain", err.Error()
				} else {
					status, contentType, body = "200 OK", "application/json", string(data)
				}
			case strings.HasPrefix(request.target, "/health"):
				status, contentType, body = "200 OK", "text/plain", "ok"
			default:
				status, contentType, body = "404 Not Found", "text/plain", "not found"
			}
			response := "HTTP/1.1 " + status + "\r\nContent-Type: " + contentType +
				"\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\nConnection: close\r\n\r\n" + body
			_, _ = conn.Write([]byte(response))
		}(conn)
	}
}

type httpRequestLine struct {
	target string
}

func readHTTPRequest(conn net.Conn) (httpRequestLine, error) {
	// ReadSlice (not ReadString) bounds each line to the reader buffer: a
	// hostile client sending an endless line without \n is rejected at 4KB
	// instead of buffering unboundedly until the deadline.
	reader := bufio.NewReaderSize(conn, 4096)
	var line string
	total := 0
	for {
		chunk, err := reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			return httpRequestLine{}, errors.New("request line too long")
		}
		if err != nil {
			return httpRequestLine{}, err
		}
		total += len(chunk)
		if total > 16<<10 {
			return httpRequestLine{}, errors.New("request too large")
		}
		if line == "" {
			line = string(chunk)
		}
		if strings.TrimSpace(string(chunk)) == "" {
			break
		}
	}
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 2 {
		return httpRequestLine{}, errors.New("malformed request")
	}
	return httpRequestLine{target: fields[1]}, nil
}

// newPanelUsersCallback builds the Syncer.Users callback. In topology mode
// users are already applied per inbound by topologyPanel.FetchUsers; the
// callback only prunes stale stats, because re-applying the merged list with
// ApplyBox would put node A's users onto node B and break node isolation.
// The shared-list ApplyBox path stays for single-node and local mode.
func newPanelUsersCallback(topologyMode bool, users *UserManager, hook *Hook, inbounds func() map[string]adapter.Inbound) func([]panelapi.User) error {
	if topologyMode {
		return func([]panelapi.User) error {
			hook.RemoveAbsent(users.ActiveIDs())
			return nil
		}
	}
	return func(list []panelapi.User) error {
		if err := users.ApplyBox(inbounds(), list); err != nil {
			return err
		}
		hook.RemoveAbsent(users.ActiveIDs())
		return nil
	}
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "xboard-generate-config":
			os.Exit(runXboardGenerateConfig(os.Args[2:]))
		case "capabilities":
			printCapabilities()
			return
		}
	}

	config := flag.String("config", "config.json", "sing-box config path")
	api := flag.String("api", "unix:/tmp/mini-sb-agent.sock", "local stats API listen addr; empty disables; supports unix:/path.sock")
	users := flag.String("users", "", "local neutral user map json for dynamic protocol users")
	panelURL := flag.String("panel-url", "", "Panel API base URL; empty disables panel sync")
	panelToken := flag.String("panel-token", "", "Panel API node token")
	panelV2 := flag.Bool("panel-v2", false, "enable the V2 control plane")
	var v2 v2Options
	flag.StringVar(&v2.uid, "agent-uid", "", "V2 agent identity")
	flag.StringVar(&v2.bootstrap, "bootstrap-token", "", "V2 one-time enrollment token")
	flag.StringVar(&v2.envFile, "env-file", "", "V2 token file (default <state-dir>/agent.env)")
	flag.StringVar(&v2.dir, "state-dir", ".", "V2 topology and certificate directory")
	flag.StringVar(&v2.file, "state-file", "", "V2 traffic state (default <state-dir>/outbox.json)")
	flag.DurationVar(&v2.retention, "ring-retention", panelapi.DefaultRingRetention, "V2 acknowledged traffic retention")
	flag.BoolVar(&v2.retry, "retry-topology", false, "clear the V2 topology failure lock at startup")
	flag.DurationVar(&v2.checkpointEvery, "checkpoint-every", 10*time.Second, "V2 local traffic checkpoint interval")
	panelNodeID := flag.String("panel-node-id", "", "Panel API node id")
	panelNodeType := flag.String("panel-node-type", "vless", "Panel API node type")
	panelHY2NodeID := flag.String("panel-hy2-node-id", "", "Panel API HY2 node id for dual-node installs")
	panelHY2NodeType := flag.String("panel-hy2-node-type", "hysteria", "Panel API HY2 node type")
	panelEvery := flag.Duration("panel-every", time.Minute, "Panel API sync interval")
	topologyPath := flag.String("topology", "", "topology json path; enables multi-node mode with per-node outbounds")
	topologyCert := flag.String("cert", "", "topology mode: HY2 certificate path; default is cert.pem next to -config")
	topologyKey := flag.String("key", "", "topology mode: HY2 private key path; default is key.pem next to -config")
	nodeRateMbps := flag.Int("node-rate-mbps", 0, "shared node rate limit in Mbps; 0 disables")
	hy2UpMbps := flag.Int("hy2-up-mbps", 0, "Hysteria2 inbound advertised upload bandwidth in Mbps; 0 keeps config value")
	hy2DownMbps := flag.Int("hy2-down-mbps", 0, "Hysteria2 inbound advertised download bandwidth in Mbps; 0 keeps config value")
	hy2IgnoreClientBandwidth := flag.Bool("hy2-ignore-client-bandwidth", false, "force Hysteria2 server bandwidth settings instead of client-advertised bandwidth")
	hy2BrutalDebug := flag.Bool("hy2-brutal-debug", false, "enable Hysteria2 Brutal congestion debug logging")
	debugRuntimeLog := flag.String("debug-runtime-log", "", "optional CSV path for runtime/cgroup diagnostics")
	debugRuntimeEvery := flag.Duration("debug-runtime-every", time.Second, "runtime diagnostics sampling interval")
	scavengeEvery := flag.Duration("scavenge-every", 0, "periodically force GC and return free heap pages to the OS; trades CPU for lower RSS; 0 disables")
	flag.Parse()

	runtime.GOMAXPROCS(1)
	os.Setenv("SING_DNS_PATH", "")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	if err := startRuntimeDebugLogger(ctx, *debugRuntimeLog, *debugRuntimeEvery); err != nil {
		log.Fatal(err)
	}
	if *panelV2 {
		if os.Getenv("GOMEMLIMIT") == "" {
			debug.SetMemoryLimit(40 << 20)
		}
		v2.url, v2.token, v2.every, v2.wake = *panelURL, *panelToken, *panelEvery, hup
		*panelToken = ""
		v2.scavengeEvery = *scavengeEvery
		flag.Visit(func(f *flag.Flag) {
			if f.Name == "api" {
				v2.api = *api
			}
		})
		code, err := runV2(ctx, v2)
		if err != nil {
			log.Printf("V2: %v", err)
		}
		os.Exit(code)
	}
	if *scavengeEvery > 0 {
		go func() {
			ticker := time.NewTicker(*scavengeEvery)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					debug.FreeOSMemory()
				}
			}
		}()
	}

	// Topology mode: load topology, verify build capabilities BEFORE any box
	// is created, generate the multi-node config, then continue startup.
	var topology panelapi.Topology
	var topologyNodes []panelapi.NodeSpec
	flows := make(map[string]FlowOverride)
	if *topologyPath != "" {
		loaded, err := panelapi.LoadTopology(*topologyPath)
		if err != nil {
			log.Fatal(err)
		}
		if err := validateTopologyCapabilities(loaded, currentBuildCapabilities()); err != nil {
			log.Fatal(err)
		}
		topology = loaded
		topologyNodes = loaded.Nodes
		if *panelURL == "" || *panelToken == "" {
			log.Fatal("-topology requires -panel-url and -panel-token")
		}
		if err := generateTopologyWithFlows(ctx, *panelURL, *panelToken, topology, *config, *topologyCert, *topologyKey, flows); err != nil {
			log.Fatal(err)
		}
		log.Printf("topology mode: %d node(s), config generated at %s", len(topologyNodes), *config)
	}

	hy2TuningEnabled := *hy2UpMbps > 0 || *hy2DownMbps > 0 || *hy2IgnoreClientBandwidth || *hy2BrutalDebug
	opts, err := loadOptionsWithHY2Tuning(*config, hy2Tuning{
		Enabled:               hy2TuningEnabled,
		UpMbps:                *hy2UpMbps,
		DownMbps:              *hy2DownMbps,
		IgnoreClientBandwidth: *hy2IgnoreClientBandwidth,
		BrutalDebug:           *hy2BrutalDebug,
	})
	if err != nil {
		log.Fatal(err)
	}
	boxCtx := minimalContext(context.Background())
	b, err := box.New(box.Options{Context: boxCtx, Options: opts})
	if err != nil {
		log.Fatal(err)
	}
	userManager := NewUserManager(*nodeRateMbps)
	userManager.SetInboundFlows(flows)
	defer userManager.Close()
	h := &Hook{users: userManager}
	b.Router().AppendTracker(h)

	if *api != "" {
		go func() {
			if err := serveStats(ctx, *api, h); err != nil && ctx.Err() == nil {
				log.Println(err)
			}
		}()
	}

	if err := b.Start(); err != nil {
		log.Fatal(err)
	}
	if *users != "" {
		localUsers, err := loadLocalUsers(*users)
		if err != nil {
			log.Fatal(err)
		}
		if err := userManager.ApplyBox(collectInbounds(b), localUsers); err != nil {
			log.Fatal(err)
		}
	}

	var panel panelapi.Panel
	inbounds := collectInbounds(b)
	if *topologyPath == "" && *panelURL != "" && *panelHY2NodeID != "" {
		topologyNodes, err = dualNodeSpecs(inbounds, *panelNodeID, *panelNodeType, *panelHY2NodeID, *panelHY2NodeType)
		if err != nil {
			log.Fatal(err)
		}
	}
	topologyMode := len(topologyNodes) > 0
	if topologyMode {
		// Multi-node topology mode: one client per node, each reporting only
		// its own inbound traffic; users are applied per inbound tag.
		panel = newTopologyPanel(*panelURL, *panelToken, topologyNodes, func(byNode map[string][]panelapi.User) error {
			return userManager.ApplyBoxByInbound(inbounds, groupNodeUsers(topologyNodes, byNode))
		})
	} else if *panelURL != "" {
		panel = panelapi.NewClient(*panelURL, *panelToken, *panelNodeID, *panelNodeType)
	} else if *users != "" {
		panel = panelapi.LocalUsers{Path: *users}
	}
	var syncer *panelapi.Syncer
	var syncerDone <-chan struct{}
	if panel != nil {
		syncer = &panelapi.Syncer{
			Panel:    panel,
			Snapshot: h.SnapshotDelta,
			Commit:   h.CommitSnapshot,
			Users:    newPanelUsersCallback(topologyMode, userManager, h, func() map[string]adapter.Inbound { return inbounds }),
			Every:    *panelEvery,
		}
		syncerDone = syncer.Start(ctx)
	}

	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-hup:
			log.Print("SIGHUP received, continuing V1 sync")
		}
	}
	// Wait for the periodic sync goroutine to fully return before closing
	// the box: an in-flight user application (ApplyBox/ApplyBoxByInbound)
	// must never race the box shutdown. Run's exit is bounded by the panel
	// HTTP deadlines.
	if syncerDone != nil {
		<-syncerDone
	}
	// Close the data path so the final snapshot includes the last bytes of
	// every connection, then push the remaining traffic before exiting.
	if err := b.Close(); err != nil {
		log.Println(err)
	}
	if syncer != nil {
		flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		syncer.FinalFlush(flushCtx)
		cancel()
	}
}
