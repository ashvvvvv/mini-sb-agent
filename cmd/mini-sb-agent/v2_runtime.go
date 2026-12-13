package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"mini-sb-agent/panelapi"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
	badjson "github.com/sagernet/sing/common/json"
)

const agentCore = "mini-sb-agent"

type v2Options struct {
	uid, url, token, bootstrap                       string
	dir, file, envFile, api                          string
	every, checkpointEvery, retention, scavengeEvery time.Duration
	retry                                            bool
	wake                                             <-chan os.Signal
}

// Only the control loop owns the slots, outbox and revision state. The data
// plane shares the synchronized user manager and traffic counters with it.
type v2Runtime struct {
	cfg                  v2Options
	client               *panelapi.ControlPlaneClient
	slots                *panelapi.TopologySlotStore
	box                  *panelapi.Outbox
	boxInstance          *box.Box
	inbounds             map[string]adapter.Inbound
	users                *UserManager
	hook                 *Hook
	active               panelapi.SyncResponse
	issued               int64
	etag                 string
	syncEvery, pushEvery time.Duration
}

func newV2(ctx context.Context, c v2Options) (*v2Runtime, error) {
	if c.uid == "" || c.url == "" {
		return nil, errors.New("-panel-v2 requires -agent-uid and -panel-url")
	}
	if c.dir == "" {
		c.dir = "."
	}
	if c.file == "" {
		c.file = filepath.Join(c.dir, "outbox.json")
	}
	if c.envFile == "" {
		c.envFile = filepath.Join(c.dir, "agent.env")
	}
	if c.every <= 0 {
		c.every = time.Minute
	}
	if c.checkpointEvery <= 0 {
		c.checkpointEvery = 10 * time.Second
	}
	if c.retention <= 0 {
		c.retention = panelapi.DefaultRingRetention
	}
	c.token = firstNonEmpty(c.token, os.Getenv("PANEL_TOKEN"))
	if c.token == "" {
		data, err := os.ReadFile(c.envFile)
		if err != nil && !os.IsNotExist(err) {
			return nil, errors.New("cannot read V2 token file")
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "PANEL_TOKEN="); ok {
				c.token = strings.Trim(strings.TrimSpace(value), "\"'")
			}
		}
	}
	c.bootstrap = firstNonEmpty(c.bootstrap, os.Getenv("BOOTSTRAP_TOKEN"))
	if c.token == "" && c.bootstrap == "" {
		return nil, errors.New("missing panel token or bootstrap token")
	}
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		return nil, errors.New("cannot create V2 state directory")
	}
	outbox, err := panelapi.OpenOutbox(c.file, c.uid)
	if err != nil {
		return nil, errors.New("cannot open V2 outbox for this agent")
	}
	outbox.Retention = c.retention
	client := panelapi.NewControlPlaneClient(c.url, c.token, c.uid)
	client.HTTP.UserAgent = agentCore + "/2"
	if c.token == "" {
		resp, err := client.Bootstrap(ctx, panelapi.BootstrapRequest{AgentUID: c.uid, AgentType: agentCore, BootstrapToken: c.bootstrap})
		if err != nil {
			return nil, errors.New("V2 bootstrap failed")
		}
		if err := panelapi.WriteEnvTokenFile(c.envFile, resp.Token); err != nil {
			return nil, errors.New("cannot persist panel token")
		}
		client.Token = resp.Token
		if err := outbox.SetPanelGeneration(resp.PanelGeneration); err != nil {
			return nil, errors.New("cannot persist panel generation")
		}
	}
	c.token, c.bootstrap = "", ""
	r := &v2Runtime{cfg: c, client: client, slots: panelapi.NewTopologySlotStore(c.dir), box: outbox, syncEvery: c.every, pushEvery: c.every}
	if c.retry {
		if err := r.slots.ClearFailureLock(); err != nil {
			return nil, errors.New("cannot clear topology lock")
		}
	}
	r.resetData()
	outbox.OnConflictReset = func() {
		// Quarantined history must never enter the next epoch, including bytes
		// received since the last durable checkpoint.
		r.hook.CommitSnapshot(r.hook.SnapshotDelta())
	}
	return r, nil
}

func (r *v2Runtime) resetData() {
	r.users = NewUserManager(0)
	r.hook = &Hook{users: r.users}
}

func (r *v2Runtime) validIdentity(v panelapi.SyncResponse) bool {
	return v.Agent.AgentUID == r.cfg.uid && v.TopologyRev > 0 && v.TopologyDigest != ""
}

// Check fields that sing-box otherwise only interprets during Start or the
// first handshake. Never include key material in validation diagnostics.
func validateV2Node(n panelapi.SyncNode, cfg panelapi.NodeConfig) error {
	if net.ParseIP(defaultListen(cfg.ListenIP)) == nil || cfg.ServerPort < 1 || cfg.ServerPort > 65535 {
		return errors.New("invalid listener address or port")
	}
	switch cfg.Protocol {
	case "vless":
		tls := cfg.TLSSettings
		if cfg.Network != "" && cfg.Network != "tcp" || cfg.Flow != "" && cfg.Flow != "xtls-rprx-vision" || cfg.Decryption != nil && *cfg.Decryption != "" && *cfg.Decryption != "none" {
			return errors.New("unsupported VLESS settings")
		}
		key, err := base64.RawURLEncoding.DecodeString(tls.PrivateKey)
		if err != nil || len(key) != 32 || tls.Xver.Uint64() > 2 || tls.Mldsa65Seed != "" {
			return errors.New("invalid or unsupported Reality settings")
		}
		if tls.ServerPort != "" && (tls.ServerPort.Uint64() == 0 || tls.ServerPort.Uint64() > 65535) {
			return errors.New("invalid Reality handshake port")
		}
		for _, short := range tls.ShortIDs {
			if len(short) > 16 {
				return errors.New("invalid Reality short ID length")
			}
			if _, err := hex.DecodeString(short); err != nil {
				return errors.New("invalid Reality short ID")
			}
		}
	case "hysteria":
		if n.Hysteria == nil || cfg.UpMbps < 0 || cfg.DownMbps < 0 || cfg.Obfs != "" && (cfg.Obfs != "salamander" || cfg.ObfsPassword == "") {
			return errors.New("invalid Hysteria2 settings")
		}
	}
	return nil
}

func (r *v2Runtime) render(ctx context.Context, v panelapi.SyncResponse, dryRun bool) (option.Options, error) {
	var empty option.Options
	if !r.validIdentity(v) {
		return empty, errors.New("invalid topology identity")
	}
	topology, configs, err := v.ToTopologyAndNodeConfigs()
	if err != nil || len(topology.Nodes) == 0 {
		return empty, err
	}
	if err := validateTopologyCapabilities(topology, currentBuildCapabilities()); err != nil {
		return empty, err
	}
	// Traffic item keys on the V2 wire use the numeric node ID alone.
	seen := make(map[string]bool, len(v.Nodes))
	for _, n := range v.Nodes {
		if seen[n.NodeID] {
			return empty, errors.New("duplicate V2 numeric node ID")
		}
		seen[n.NodeID] = true
		if err := validateV2Node(n, configs[n.Key()]); err != nil {
			return empty, fmt.Errorf("node %s: %w", n.Key(), err)
		}
	}
	data, err := renderTopology(topology, configs, xboardGenerateOptions{Out: filepath.Join(r.cfg.dir, "config.json"), perNodeCert: true, dryRun: dryRun})
	if err != nil {
		return empty, err
	}
	return badjson.UnmarshalExtendedContext[option.Options](minimalContext(ctx), data)
}

func (r *v2Runtime) start(ctx context.Context, v panelapi.SyncResponse) (err error) {
	opts, err := r.render(ctx, v, false)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.users.SetNodeRate(v.Agent.NodeRateMbps)
	if len(v.Nodes) != 0 {
		// The data path lives until explicit Close, independent of sync cancellation.
		b, err := box.New(box.Options{Context: minimalContext(context.Background()), Options: opts})
		if err != nil {
			return err
		}
		b.Router().AppendTracker(r.hook)
		if err := b.Start(); err != nil {
			return err
		} // Start closes a partially started box.
		r.boxInstance = b
		defer func() {
			if err != nil {
				r.closeData()
			}
		}()
		r.inbounds = collectInbounds(b)
		flows := make(map[string]FlowOverride)
		for _, n := range v.Nodes {
			if r.inbounds[n.InboundTag()] == nil {
				return errors.New("expected inbound missing")
			}
			if n.VLESS != nil {
				flows[n.InboundTag()] = FlowOverride{Flow: n.VLESS.Flow, Set: true}
			}
		}
		r.users.SetInboundFlows(flows)
		users, err := v.ResolveUsersByInbound()
		if err != nil {
			return err
		}
		if err := r.users.ApplyBoxByInbound(r.inbounds, users); err != nil {
			return err
		}
		if err := probeListeners(ctx, r.inbounds, v); err != nil {
			return err
		}
	}
	r.active = v
	r.intervals(v)
	return nil
}

func (r *v2Runtime) closeData() {
	if r.boxInstance != nil {
		if err := r.boxInstance.Close(); err != nil {
			log.Print("V2 data path close reported an error")
		}
		r.boxInstance, r.inbounds = nil, nil
	}
}

func safeFailure(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "listener readiness timed out"
	case errors.Is(err, syscall.EADDRINUSE):
		return "listener address already in use"
	default:
		return "configuration, startup or readiness check failed"
	}
}

func (r *v2Runtime) boot(ctx context.Context) error {
	candidate, err := r.slots.Candidate()
	if !os.IsNotExist(err) {
		if err == nil {
			err = r.start(ctx, candidate)
		}
		if err == nil {
			return r.slots.PromoteCandidate()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reason := safeFailure(err)
		log.Printf("candidate rev=%d rejected: %s", candidate.TopologyRev, reason)
		r.users.Close()
		r.resetData()
		// Persist revocations before moving the failed slot away. Even a crash
		// between these two operations cannot re-admit an expired user offline.
		good, readErr := r.slots.LastGood()
		if readErr != nil && !os.IsNotExist(readErr) {
			return readErr
		}
		if readErr == nil && r.validIdentity(candidate) && candidate.TopologyRev >= good.TopologyRev && candidate.Validate() == nil && r.validIdentity(good) {
			if next, changed := mergeHot(good, candidate); changed {
				if err := r.slots.SaveHot(next); err != nil {
					return err
				}
			}
		}
		if err := r.slots.RejectCandidate(reason); err != nil {
			return err
		}
	}
	good, err := r.slots.LastGood()
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return r.start(ctx, good)
}

func (r *v2Runtime) intervals(v panelapi.SyncResponse) {
	if v.SyncInterval > 0 {
		r.syncEvery = time.Duration(v.SyncInterval) * time.Second
	}
	if v.PushInterval > 0 {
		r.pushEvery = time.Duration(v.PushInterval) * time.Second
	}
}

// The running slot retains its own listeners, routes, tags and flows. A
// removed node gets an empty membership even when its tag has been reused.
func mergeHot(old, v panelapi.SyncResponse) (panelapi.SyncResponse, bool) {
	next := old
	next.Agent.NodeRateMbps = v.Agent.NodeRateMbps
	next.UsersRev, next.Users = v.UsersRev, v.Users
	next.SyncInterval, next.PushInterval = v.SyncInterval, v.PushInterval
	changed := next.Agent != old.Agent || next.UsersRev != old.UsersRev || !slices.Equal(next.Users, old.Users) || next.SyncInterval != old.SyncInterval || next.PushInterval != old.PushInterval
	byKey := make(map[string][]int, len(v.Nodes))
	for _, n := range v.Nodes {
		byKey[n.Key()] = n.UserIDs
	}
	next.Nodes = slices.Clone(old.Nodes)
	for i, n := range old.Nodes {
		ids := byKey[n.Key()]
		if !slices.Equal(n.UserIDs, ids) {
			changed = true
		}
		next.Nodes[i].UserIDs = ids
	}
	return next, changed
}

func (r *v2Runtime) applyHot(v panelapi.SyncResponse) error {
	r.intervals(v)
	if r.active.Agent.NodeRateMbps != v.Agent.NodeRateMbps {
		r.users.SetNodeRate(v.Agent.NodeRateMbps)
	}
	if r.active.TopologyRev == 0 {
		return nil
	}
	next, changed := mergeHot(r.active, v)
	if !changed {
		return nil
	}
	users, err := next.ResolveUsersByInbound()
	if err != nil {
		return err
	}
	if err := r.users.ApplyBoxByInbound(r.inbounds, users); err != nil {
		return err
	}
	if err := r.slots.SaveHot(next); err != nil {
		return err
	}
	r.active = next
	return nil
}

func (r *v2Runtime) request() (panelapi.SyncRequest, error) {
	s := r.box.State
	caps, err := json.Marshal(currentBuildCapabilities())
	if err != nil {
		return panelapi.SyncRequest{}, err
	}
	q := panelapi.SyncRequest{
		ETag: r.etag, AgentRev: s.AckedTopologyRev, AgentCore: agentCore, AgentCaps: string(caps),
		LedgerEpoch: s.Epoch, LedgerAckedSeq: s.LastAckedSeq, LedgerPayloadHash: s.LastAckedHash, LedgerSealedSummary: r.box.SealedSummary(),
	}
	f, err := r.slots.Failure()
	if err != nil {
		return q, err
	}
	if f != nil {
		q.AgentFailedRev, q.AgentFailedDigest = f.TopologyRev, f.TopologyDigest
		if ready, _ := r.slots.ShouldAttemptTopology(f.TopologyRev, f.TopologyDigest, time.Now()); ready {
			q.ETag = ""
		}
	}
	return q, nil
}

func (r *v2Runtime) activeKeys() map[string]struct{} {
	keys := make(map[string]struct{}, len(r.active.Nodes))
	for _, n := range r.active.Nodes {
		keys[n.Key()] = struct{}{}
	}
	return keys
}

func (r *v2Runtime) sync(ctx context.Context, push bool) (restart bool, err error) {
	q, err := r.request()
	if err != nil {
		return false, err
	}
	keys := r.activeKeys()
	handoff := r.box.HasForeignOrOldHandoffItems(keys, r.active.TopologyRev)
	push = push || handoff || r.active.TopologyRev > r.box.State.AckedTopologyRev
	res, err := r.client.Sync(ctx, q)
	if err != nil {
		if push && ctx.Err() == nil && r.box.State.PanelGeneration != "" {
			err = errors.Join(err, r.box.FlushAndReconcile(ctx, r.client, panelapi.SyncMeta{}))
		}
		return false, err
	}
	// A 304 still carries independent ledger watermarks, including sealed epochs.
	ledgerErr := r.box.Reconcile(ctx, r.client, res.Meta, push)
	if !res.NotModified {
		v := res.Body
		r.issued, r.etag = 0, "" // retry a full body on any local persistence failure
		if !r.validIdentity(v) {
			return false, errors.New("unexpected sync identity")
		}
		same := v.TopologyRev == r.active.TopologyRev && v.TopologyDigest == r.active.TopologyDigest
		allowed, _ := r.slots.ShouldAttemptTopology(v.TopologyRev, v.TopologyDigest, time.Now())
		if same || !allowed {
			if err := r.applyHot(v); err != nil {
				return false, err
			}
			r.etag = res.Meta.ETag
			if !same {
				return false, ledgerErr
			}
			r.issued = v.TopologyRev
		} else {
			if _, err := r.render(ctx, v, true); err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				if hotErr := r.applyHot(v); hotErr != nil {
					return false, hotErr
				}
				if lockErr := r.slots.RecordFailure(v, safeFailure(err)); lockErr != nil {
					return false, lockErr
				}
				r.etag = res.Meta.ETag
				log.Printf("invalid topology rev=%d locked", v.TopologyRev)
				return false, fmt.Errorf("invalid topology rev=%d", v.TopologyRev)
			}
			if err := r.slots.WriteCandidate(v); err != nil {
				return false, err
			}
			return true, ledgerErr
		}
	} else if q.ETag == "" {
		return false, errors.New("unexpected unconditional 304")
	}
	// Require a fresh watermark after draining old batches. The outbox also
	// checks the issued revision and rejects outstanding recovery operations.
	if ledgerErr != nil || handoff {
		return false, ledgerErr
	}
	return false, r.box.AdvanceRevision(keys, r.active.TopologyRev, r.issued)
}

func (r *v2Runtime) checkpoint() error {
	now := time.Now()
	snapshot := r.hook.SnapshotDelta()
	tags := make(map[string]string, len(r.active.Nodes))
	for _, n := range r.active.Nodes {
		tags[n.InboundTag()] = n.Key()
	}
	pending := make(panelapi.PendingTraffic, len(snapshot))
	for tag, items := range snapshot {
		key, ok := tags[tag]
		if !ok {
			return errors.New("unmapped traffic inbound")
		}
		dst := make(map[int][2]int64, len(items))
		for raw, delta := range items {
			// Hooks resolve the identity when opening a connection. The numeric ID
			// remains billable after that user has been removed from the manager.
			id, err := strconv.Atoi(raw)
			if err != nil || id <= 0 {
				return errors.New("unmapped traffic identity")
			}
			dst[id] = delta
		}
		pending[key] = dst
	}
	if err := r.box.Checkpoint(r.active.TopologyRev, pending, nil, now, false); err != nil {
		return err
	}
	r.hook.CommitSnapshot(snapshot)
	r.hook.RemoveAbsent(r.users.ActiveIDs())
	return nil
}

func (r *v2Runtime) shutdown() error {
	r.closeData()
	defer r.users.Close()
	if err := r.checkpoint(); err != nil {
		return errors.New("final_sample_failed=true: could not checkpoint traffic")
	}
	if err := r.box.Freeze(); err != nil {
		return errors.New("cannot freeze final traffic batch")
	}
	s := r.box.State
	log.Printf("target_poll_interval=%s last_successful_sample_at=%s last_durable_checkpoint_at=%s sample_age_seconds=%d final_sample_failed=%t unrecoverable_sample_window=unknown", r.cfg.checkpointEvery, s.LastSuccessfulSampleAt, s.LastDurableCheckpointAt, int64(time.Since(s.LastSuccessfulSampleAt).Seconds()), s.FinalSampleFailed)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.box.FinalFlush(ctx, r.client); err != nil {
		log.Print("final flush deferred, traffic retained on disk")
	}
	return nil
}

func (r *v2Runtime) loop(ctx context.Context) bool {
	now := time.Now()
	checkpointAt, syncAt, pushAt, compactAt := now, now, now, now
	scavengeAt := now.Add(r.cfg.scavengeEvery)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return false
		case <-r.cfg.wake:
			syncAt = time.Time{}
		case <-timer.C:
		}
		now = time.Now()
		duePush := !now.Before(pushAt)
		if r.boxInstance != nil && (duePush || !now.Before(checkpointAt)) {
			if err := r.checkpoint(); err != nil {
				log.Print("traffic checkpoint failed, retaining delta")
			}
			checkpointAt = time.Now().Add(r.cfg.checkpointEvery)
		}
		prevPush := r.pushEvery
		if !now.Before(syncAt) {
			restart, err := r.sync(ctx, duePush)
			if err != nil && ctx.Err() == nil {
				log.Print("V2 sync or ledger reconciliation deferred")
			}
			if restart {
				return true
			}
			syncAt = time.Now().Add(panelapi.JitterDuration(r.syncEvery))
		} else if duePush {
			if err := r.box.FlushAndReconcile(ctx, r.client, panelapi.SyncMeta{}); err != nil {
				log.Print("V2 push deferred")
			}
		}
		if duePush || r.pushEvery != prevPush {
			pushAt = time.Now().Add(r.pushEvery)
		}
		if !now.Before(compactAt) {
			if err := r.box.Compact(now); err != nil {
				log.Print("traffic ring compaction deferred")
			}
			compactAt = time.Now().Add(min(time.Hour, r.cfg.retention))
		}
		if r.cfg.scavengeEvery > 0 && !now.Before(scavengeAt) {
			debug.FreeOSMemory()
			scavengeAt = time.Now().Add(r.cfg.scavengeEvery)
		}
		next := syncAt
		if r.boxInstance != nil && checkpointAt.Before(next) {
			next = checkpointAt
		}
		if r.cfg.scavengeEvery > 0 && scavengeAt.Before(next) {
			next = scavengeAt
		}
		if pushAt.Before(next) {
			next = pushAt
		}
		if compactAt.Before(next) {
			next = compactAt
		}
		timer.Reset(time.Until(next))
	}
	return false
}

func runV2(ctx context.Context, c v2Options) (int, error) {
	r, err := newV2(ctx, c)
	c.token, c.bootstrap = "", ""
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil
		}
		return 1, err
	}
	if err := r.boot(ctx); err != nil {
		r.closeData()
		r.users.Close()
		if ctx.Err() != nil {
			return 0, nil
		}
		return 1, fmt.Errorf("V2 boot failed: %s", safeFailure(err))
	}
	if r.cfg.api != "" {
		statsCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			if err := serveStats(statsCtx, r.cfg.api, r.hook); err != nil && statsCtx.Err() == nil {
				log.Print("stats API unavailable")
			}
		}()
	}
	restart := r.loop(ctx)
	if err := r.shutdown(); err != nil {
		return 1, err
	}
	if restart {
		return 75, nil
	}
	return 0, nil
}
