package panelapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

type TrackerBaseline struct {
	PID       int                 `json:"pid"`
	StartTime uint64              `json:"start_time"`
	Last      map[string][2]int64 `json:"last"`
}

type InflightBatch struct {
	Seq         int64    `json:"seq"`
	TopologyRev int64    `json:"topology_rev"`
	RawPayload  []byte   `json:"raw_payload"`
	PayloadHash string   `json:"payload_hash"`
	NodeKeys    []string `json:"node_keys"`
}

type SealedEpoch struct {
	Epoch    string    `json:"epoch"`
	LastSeq  int64     `json:"last_seq"`
	SealedAt time.Time `json:"sealed_at"`
}

type PendingTraffic map[string]map[int][2]int64
type OutboxState struct {
	Version                 int                        `json:"version"`
	AgentUID                string                     `json:"agent_uid"`
	Epoch                   string                     `json:"epoch"`
	NextSeq                 int64                      `json:"next_seq"`
	LastAckedSeq            int64                      `json:"last_acked_seq"`
	LastAckedHash           string                     `json:"last_acked_hash"`
	PanelGeneration         string                     `json:"panel_generation"`
	Inflight                *InflightBatch             `json:"inflight"`
	Pending                 PendingTraffic             `json:"pending"`
	PendingRev              int64                      `json:"pending_rev"`
	PendingRecovery         *TrafficRecoverRequest     `json:"pending_recovery"`
	SealedEpochs            []SealedEpoch              `json:"sealed_epochs"`
	TrackerBaselines        map[string]TrackerBaseline `json:"tracker_baselines"`
	LastSuccessfulSampleAt  time.Time                  `json:"last_successful_sample_at"`
	LastDurableCheckpointAt time.Time                  `json:"last_durable_checkpoint_at"`
	FinalSampleFailed       bool                       `json:"final_sample_failed"`
	AckedTopologyRev        int64                      `json:"acked_topology_rev"`
}

type TrafficAPI interface {
	PushTrafficRaw(context.Context, string, int64, []byte) (TrafficV2Response, error)
	RecoverTraffic(context.Context, TrafficRecoverRequest) (TrafficRecoverResponse, error)
}

// Outbox is owned by the sync loop. State is replaced only after durable writes.
type Outbox struct {
	Path            string
	State           OutboxState
	Ring            *AckedRing
	Retention       time.Duration
	OnConflictReset func()
	reconciled      bool
	needsRepair     bool
}

func randomID(prefix string) string {
	var b [16]byte
	rand.Read(b[:])
	return fmt.Sprintf("%s%x", prefix, b)
}
func freshState(uid string) OutboxState {
	return OutboxState{Version: 2, AgentUID: uid, Epoch: randomID("e_"), NextSeq: 1, Pending: PendingTraffic{}}
}
func (s OutboxState) valid() bool {
	if s.Version != 2 || s.Epoch == "" || s.LastAckedSeq < 0 || s.NextSeq < 1 || s.LastAckedSeq > 0 && s.LastAckedHash == "" {
		return false
	}
	if r := s.PendingRecovery; r != nil {
		if r.RecoveryID == "" || r.NewEpoch == "" || r.NewEpoch == s.Epoch || r.OldEpoch == "" || r.ExpectedSeq <= 0 || r.PanelGeneration == "" {
			return false
		}
		if r.OldEpoch == s.Epoch {
			if (r.Inflight == nil) != (s.Inflight == nil) {
				return false
			}
			if f := s.Inflight; f != nil && (r.Inflight.OldSeq != f.Seq || r.Inflight.PayloadHash != f.PayloadHash) {
				return false
			}
		} else if r.Inflight != nil {
			return false
		}
	}
	for key, items := range s.Pending {
		protocol, raw, ok := strings.Cut(key, ":")
		id, err := strconv.Atoi(raw)
		if !ok || protocol == "" || err != nil || id <= 0 {
			return false
		}
		for uid, counts := range items {
			if uid <= 0 || counts[0] < 0 || counts[1] < 0 {
				return false
			}
		}
	}
	if s.Inflight == nil {
		return s.NextSeq == s.LastAckedSeq+1
	}
	i := s.Inflight
	var p TrafficV2Payload
	return i.Seq == s.LastAckedSeq+1 && i.Seq+1 == s.NextSeq && i.PayloadHash == payloadHash(i.RawPayload) && json.Unmarshal(i.RawPayload, &p) == nil && p.Epoch == s.Epoch && p.Seq == i.Seq && p.AgentUID == s.AgentUID && p.TopologyRev == i.TopologyRev
}
func OpenOutbox(path, uid string) (*Outbox, error) {
	o := &Outbox{Path: path, Ring: NewAckedRing(path), Retention: DefaultRingRetention}
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil {
		s := &o.State
		decodeErr := json.Unmarshal(b, s)
		if s.AgentUID == "" {
			s.AgentUID = uid
		}
		if decodeErr != nil || !s.valid() {
			if err = os.Rename(path, path+".corrupt."+decimal(time.Now().UnixNano())); err != nil {
				return nil, err
			}
			log.Printf("corrupt_state: saved damaged outbox, starting a fresh epoch")
			o.State = OutboxState{}
		} else if s.AgentUID != uid {
			return nil, fmt.Errorf("state belongs to a different agent")
		}
	}
	if err = o.Ring.RepairOnStartup(); err != nil {
		return nil, err
	}
	if o.State.Epoch == "" {
		if err = o.persist(freshState(uid)); err != nil {
			return nil, err
		}
	}
	if err = o.finishRecorded(); err != nil {
		return nil, err
	}
	return o, nil
}
func (o *Outbox) persist(next OutboxState) error {
	if err := writeJSON(o.Path, next); err != nil {
		return err
	}
	o.State = next
	return nil
}
func (o *Outbox) finishRecorded() error {
	s := o.State
	f := s.Inflight
	if f == nil {
		return nil
	}
	entries, _, err := o.Ring.LookupRange(s.Epoch, f.Seq, f.Seq)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if entries[0].PayloadHash != f.PayloadHash {
		return fmt.Errorf("ring and outbox disagree on batch identity")
	}
	return o.ack(entries[0])
}
func (o *Outbox) ack(e AckedEntry) error {
	s := o.State
	s.Inflight = nil
	s.LastAckedSeq = e.Seq
	s.LastAckedHash = e.PayloadHash
	s.PanelGeneration = e.PanelGeneration
	return o.persist(s)
}

// Checkpoint takes ownership of the exported baselines. Commit the source delta
// only after this succeeds. A merged pending queue retains its oldest handoff.
func (o *Outbox) Checkpoint(rev int64, delta PendingTraffic, baselines map[string]TrackerBaseline, sampled time.Time, finalFailed bool) error {
	s := o.State
	s.Pending = maps.Clone(s.Pending)
	if s.Pending == nil {
		s.Pending = PendingTraffic{}
	}
	for key, items := range delta {
		if len(items) == 0 {
			continue
		}
		if len(s.Pending) == 0 || rev < s.PendingRev {
			s.PendingRev = rev
		}
		dst := maps.Clone(s.Pending[key])
		if dst == nil {
			dst = make(map[int][2]int64, len(items))
		}
		for id, d := range items {
			v := dst[id]
			for j, n := range d {
				if n < 0 || math.MaxInt64-v[j] < n {
					return fmt.Errorf("invalid traffic increment")
				}
				v[j] += n
			}
			dst[id] = v
		}
		s.Pending[key] = dst
	}
	s.TrackerBaselines = baselines
	if !sampled.IsZero() {
		s.LastSuccessfulSampleAt = sampled.UTC()
	}
	s.LastDurableCheckpointAt = time.Now().UTC()
	s.FinalSampleFailed = finalFailed
	return o.persist(s)
}
func freezeBatch(p TrafficV2Payload, keys []string) (*InflightBatch, error) {
	raw, hash, err := FreezeTrafficV2Payload(p)
	if err != nil {
		return nil, err
	}
	return &InflightBatch{Seq: p.Seq, TopologyRev: p.TopologyRev, RawPayload: raw, PayloadHash: hash, NodeKeys: keys}, nil
}
func (o *Outbox) SetPanelGeneration(gen string) error {
	if gen == "" || gen == o.State.PanelGeneration {
		return nil
	}
	s := o.State
	s.PanelGeneration = gen
	return o.persist(s)
}
func (o *Outbox) Freeze() error {
	s := o.State
	if s.Inflight != nil || s.PendingRecovery != nil || len(s.Pending) == 0 || s.PanelGeneration == "" || s.PendingRev < 1 {
		return nil
	}
	p := TrafficV2Payload{SchemaVersion: 2, AgentUID: s.AgentUID, Epoch: s.Epoch, Seq: s.NextSeq, Mode: "normal", TopologyRev: s.PendingRev, PanelGeneration: s.PanelGeneration}
	keys := slices.Sorted(maps.Keys(s.Pending))
	for _, key := range keys {
		_, id, ok := strings.Cut(key, ":")
		n, err := strconv.Atoi(id)
		if err != nil || !ok || n <= 0 {
			return fmt.Errorf("invalid pending node key")
		}
		for uid, v := range s.Pending[key] {
			p.Items = append(p.Items, TrafficV2Item{NodeID: n, UserID: uid, U: v[0], D: v[1]})
		}
	}
	f, err := freezeBatch(p, keys)
	if err != nil {
		return err
	}
	s.Inflight = f
	s.NextSeq++
	s.Pending = PendingTraffic{}
	s.PendingRev = 0
	return o.persist(s)
}
func (o *Outbox) HasForeignOrOldHandoffItems(active map[string]struct{}, rev int64) bool {
	s := o.State
	if len(s.Pending) > 0 && s.PendingRev < rev {
		return true
	}
	for key := range s.Pending {
		if _, ok := active[key]; !ok {
			return true
		}
	}
	if f := s.Inflight; f != nil {
		if f.TopologyRev < rev || len(f.NodeKeys) == 0 {
			return true
		}
		for _, key := range f.NodeKeys {
			if _, ok := active[key]; !ok {
				return true
			}
		}
	}
	return false
}

// The panel still checks its issued history and monotonic lease boundary atomically.
func (o *Outbox) AdvanceRevision(active map[string]struct{}, healthyRev, issuedRev int64) error {
	s := o.State
	if healthyRev <= s.AckedTopologyRev || healthyRev != issuedRev || !o.reconciled || s.PendingRecovery != nil || o.HasForeignOrOldHandoffItems(active, healthyRev) {
		return nil
	}
	s.AckedTopologyRev = healthyRev
	return o.persist(s)
}
func (o *Outbox) SealedSummary() string {
	var parts []string
	for _, e := range o.State.SealedEpochs {
		if time.Since(e.SealedAt) <= o.Retention && e.LastSeq > 0 {
			parts = append(parts, e.Epoch+":"+decimal(e.LastSeq))
		}
	}
	return strings.Join(parts, ",")
}
func (o *Outbox) Compact(now time.Time) error {
	if o.State.PendingRecovery != nil || o.needsRepair {
		return nil
	}
	if err := o.Ring.Compact(now, o.Retention); err != nil {
		return err
	}
	s := o.State
	s.SealedEpochs = slices.DeleteFunc(slices.Clone(s.SealedEpochs), func(e SealedEpoch) bool { return now.Sub(e.SealedAt) > o.Retention })
	if len(s.SealedEpochs) == len(o.State.SealedEpochs) {
		return nil
	}
	return o.persist(s)
}
func (s *OutboxState) rotate(epoch string, seal bool) {
	if seal && s.LastAckedSeq > 0 {
		s.SealedEpochs = append([]SealedEpoch{{s.Epoch, s.LastAckedSeq, time.Now().UTC()}}, s.SealedEpochs...)
	}
	s.Epoch = epoch
	s.NextSeq = 1
	s.LastAckedHash = ""
	s.LastAckedSeq = 0
	s.Inflight = nil
	s.PendingRecovery = nil
}

type conflictEvidence struct {
	CommittedSeq  int64  `json:"committed_seq"`
	CommittedHash string `json:"committed_hash,omitempty"`
	MissingEpochs string `json:"missing_epochs,omitempty"`
	EpochStatus   string `json:"epoch_status,omitempty"`
}

func (o *Outbox) writeQuarantine(reason string, evidence OutboxState, conflict *conflictEvidence) error {
	id := randomID("q_")
	record := struct {
		OutboxState
		ID       string            `json:"quarantine_id"`
		Reason   string            `json:"reason"`
		Conflict *conflictEvidence `json:"conflict,omitempty"`
	}{evidence, id, reason, conflict}
	if err := writeJSON(o.Path+".quarantine."+id+".json", record); err != nil {
		return err
	}
	log.Printf("%s: quarantine_id=%s", reason, id)
	return nil
}

func (o *Outbox) quarantineInvalid() error {
	s := o.State
	evidence := s
	evidence.Pending = nil
	evidence.TrackerBaselines = nil
	if err := o.writeQuarantine("permanent_invalid", evidence, nil); err != nil {
		return err
	}
	s.NextSeq = s.Inflight.Seq
	s.Inflight = nil
	return o.persist(s)
}

func (o *Outbox) quarantineConflict(sealedOnly, sealCurrent bool, meta conflictEvidence) error {
	s := o.State
	reason := "cursor_conflict"
	if sealedOnly {
		reason = "sealed_cursor_conflict"
	}
	if err := o.writeQuarantine(reason, s, &meta); err != nil {
		return err
	}
	if sealedOnly {
		// Evidence (including SealedEpochs) is already durable above. Clear only
		// SealedEpochs so the healthy active epoch keeps its pending/inflight
		// traffic and baselines without rotating or resetting sources.
		s.SealedEpochs = nil
		o.reconciled = false
		return o.persist(s)
	}
	s.rotate(randomID("e_"), sealCurrent)
	s.Pending = PendingTraffic{}
	s.PendingRev = 0
	s.TrackerBaselines = nil
	o.reconciled = false
	if err := o.persist(s); err != nil {
		return err
	}
	if o.OnConflictReset != nil {
		o.OnConflictReset()
	}
	return nil
}

func (o *Outbox) finishRecovery(ctx context.Context, api TrafficAPI, syncGen string) error {
	s := o.State
	r := s.PendingRecovery
	receipt, err := api.RecoverTraffic(ctx, *r)
	if err != nil {
		var apiErr *TrafficAPIError
		if errors.As(err, &apiErr) && apiErr.Code == "panel_generation_mismatch" {
			nextGen := apiErr.PanelGeneration
			if nextGen == "" {
				nextGen = syncGen
			}
			if nextGen != "" && nextGen != r.PanelGeneration {
				updated := *r
				updated.PanelGeneration = nextGen
				s.PendingRecovery = &updated
				s.PanelGeneration = nextGen
				if pErr := o.persist(s); pErr != nil {
					return pErr
				}
			}
		}
		return err
	}
	if err = receipt.validate(*r); err != nil {
		return err
	}
	if r.OldEpoch == s.Epoch && r.NewEpoch != s.Epoch {
		old := s.Inflight
		s.rotate(r.NewEpoch, true)
		if old != nil {
			var p TrafficV2Payload
			if err := json.Unmarshal(old.RawPayload, &p); err != nil {
				return err
			}
			p.Epoch = s.Epoch
			p.Seq = 1
			p.PanelGeneration = r.PanelGeneration
			f, err := freezeBatch(p, old.NodeKeys)
			if err != nil {
				return err
			}
			s.Inflight = f
			s.NextSeq = 2
		}
	}
	s.PanelGeneration = r.PanelGeneration
	s.PendingRecovery = nil
	return o.persist(s)
}
func (o *Outbox) repairRange(ctx context.Context, api TrafficAPI, epoch string, from, to int64, generation string) error {
	if generation == "" {
		return fmt.Errorf("missing recovery generation")
	}
	refs, gaps, err := o.Ring.index(epoch, from, to)
	if err != nil {
		return err
	}
	if len(gaps) == 0 {
		return o.Ring.read(refs, func(e AckedEntry) error {
			var p TrafficV2Payload
			if err := json.Unmarshal(e.RawPayload, &p); err != nil {
				return err
			}
			if p.Epoch != epoch || p.Seq != e.Seq || p.AgentUID != o.State.AgentUID {
				return fmt.Errorf("invalid replay identity")
			}
			p.Mode = "recovery_replay"
			p.PanelGeneration = generation
			b, replayHash, err := FreezeTrafficV2Payload(p)
			if err != nil {
				return err
			}
			receipt, err := api.PushTrafficRaw(ctx, epoch, e.Seq, b)
			if err != nil {
				return err
			}
			if receipt.BillingContextID != e.BillingContextID || receipt.Result.AcceptedCount != e.OriginalResult.AcceptedCount || receipt.Result.AcceptedRawU != e.OriginalResult.AcceptedRawU || receipt.Result.AcceptedRawD != e.OriginalResult.AcceptedRawD || !slices.Equal(receipt.Result.Rejected, e.OriginalResult.Rejected) {
				log.Printf("replay_review epoch=%s seq=%d original_context=%q replay_context=%q original_u=%d original_d=%d replay_u=%d replay_d=%d rejected_changed=%t", epoch, e.Seq, e.BillingContextID, receipt.BillingContextID, e.OriginalResult.AcceptedRawU, e.OriginalResult.AcceptedRawD, receipt.Result.AcceptedRawU, receipt.Result.AcceptedRawD, !slices.Equal(receipt.Result.Rejected, e.OriginalResult.Rejected))
			}
			// The active cursor tracks the hash of the bytes accepted by this generation.
			// Keep the original batch and billing result intact in the ring.
			s := o.State
			if e.Epoch == s.Epoch && e.Seq == s.LastAckedSeq && receipt.PanelGeneration == generation {
				s.LastAckedHash = replayHash
				s.PanelGeneration = generation
				return o.persist(s)
			}
			return nil
		})
	}
	s := o.State
	// Even a sealed tail with missing records needs a durable recovery receipt.
	// The old epoch in the request identifies the gap. Keep the active batch
	// frozen until the receipt commits the migration to the new epoch.
	r := &TrafficRecoverRequest{RecoveryID: randomID("rec_"), OldEpoch: epoch, NewEpoch: randomID("e_"), ExpectedSeq: from, PanelGeneration: generation, UnrecoverableRanges: gaps, RecoverableSeqs: make([]int64, len(refs))}
	for i, ref := range refs {
		r.RecoverableSeqs[i] = ref.seq
	}
	if epoch == s.Epoch {
		if f := s.Inflight; f != nil {
			r.Inflight = &RecoveryInflight{OldSeq: f.Seq, PayloadHash: f.PayloadHash}
		}
	}
	s.PendingRecovery = r
	if err = o.persist(s); err != nil {
		return err
	}
	log.Printf("recovery_id=%s unrecoverable_ranges=%v", r.RecoveryID, gaps)
	return o.finishRecovery(ctx, api, generation)
}
func (o *Outbox) reconcile(ctx context.Context, api TrafficAPI, m SyncMeta) (bool, error) {
	s := o.State
	if m.PanelGeneration != "" && m.PanelGeneration != s.PanelGeneration {
		s.PanelGeneration = m.PanelGeneration
		if err := o.persist(s); err != nil {
			return false, err
		}
	}
	switch m.LedgerRecoveryStatus {
	case "conflict":
		hasSealed := o.SealedSummary() != ""
		activeMatches := m.LedgerCommittedSeq == s.LastAckedSeq && m.LedgerCommittedHash == s.LastAckedHash
		sealedOnly := hasSealed && activeMatches
		sealCurrent := m.LedgerCommittedSeq <= s.LastAckedSeq
		meta := conflictEvidence{
			CommittedSeq:  m.LedgerCommittedSeq,
			CommittedHash: m.LedgerCommittedHash,
			MissingEpochs: m.LedgerMissingEpochs,
		}
		return true, o.quarantineConflict(sealedOnly, sealCurrent, meta)
	case "sealed_mismatch":
		if m.LedgerMissingEpochs == "" {
			return false, fmt.Errorf("missing sealed epoch intervals")
		}
	case "replay_required":
		if m.LedgerCommittedSeq < s.LastAckedSeq {
			if err := o.repairRange(ctx, api, s.Epoch, m.LedgerCommittedSeq+1, s.LastAckedSeq, m.PanelGeneration); err != nil {
				return false, err
			}
		}
	case "ok":
		o.reconciled = m.PanelGeneration != "" && m.LedgerMissingEpochs == "" && m.LedgerCommittedSeq == s.LastAckedSeq && (s.LastAckedSeq == 0 || m.LedgerCommittedHash == s.LastAckedHash)
	case "": // No watermark on an independent push tick.
	default:
		return false, fmt.Errorf("unknown ledger recovery status")
	}
	if m.LedgerMissingEpochs != "" {
		for part := range strings.SplitSeq(m.LedgerMissingEpochs, ",") {
			epoch, span, _ := strings.Cut(strings.TrimSpace(part), ":")
			a, b, _ := strings.Cut(span, "..")
			from, err1 := strconv.ParseInt(a, 10, 64)
			to, err2 := strconv.ParseInt(b, 10, 64)
			if epoch == "" || epoch == s.Epoch || err1 != nil || err2 != nil {
				return false, fmt.Errorf("invalid sealed epoch interval")
			}
			if err := o.repairRange(ctx, api, epoch, from, to, m.PanelGeneration); err != nil {
				return false, err
			}
		}
	}
	return false, nil
}

// FinalFlush uses the caller's shutdown deadline and never advances the topology.
func (o *Outbox) FinalFlush(ctx context.Context, api TrafficAPI) error {
	return o.FlushAndReconcile(ctx, api, SyncMeta{})
}

// FlushAndReconcile consumes a fresh sync watermark, or a zero SyncMeta for a
// push-only tick. Only a matching ok watermark permits revision advancement.
func (o *Outbox) FlushAndReconcile(ctx context.Context, api TrafficAPI, m SyncMeta) (err error) {
	return o.Reconcile(ctx, api, m, true)
}

// Reconcile always services recovery. A push interval can defer fresh traffic.
func (o *Outbox) Reconcile(ctx context.Context, api TrafficAPI, m SyncMeta, push bool) (err error) {
	o.reconciled = false
	defer func() {
		if err != nil {
			o.reconciled = false
		}
	}()
	if o.needsRepair {
		if err = o.Ring.RepairOnStartup(); err != nil {
			return err
		}
		if err = o.finishRecorded(); err != nil {
			return err
		}
		o.needsRepair = false
		m = SyncMeta{}
	}
	if o.State.PendingRecovery != nil {
		if err = o.finishRecovery(ctx, api, m.PanelGeneration); err != nil {
			return err
		}
	} else {
		var stop bool
		if stop, err = o.reconcile(ctx, api, m); err != nil || stop {
			return err
		}
	}
	if !push && o.State.Inflight == nil {
		return nil
	}
	repaired := false
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = o.Freeze(); err != nil {
			return err
		}
		f := o.State.Inflight
		if f == nil {
			return nil
		}
		epoch := o.State.Epoch
		receipt, pushErr := api.PushTrafficRaw(ctx, epoch, f.Seq, f.RawPayload)
		if pushErr != nil {
			var e *TrafficAPIError
			if !errors.As(pushErr, &e) {
				return pushErr
			}
			switch e.Code {
			case "cursor_conflict":
				meta := conflictEvidence{CommittedSeq: e.LastSeq, EpochStatus: e.EpochStatus}
				return o.quarantineConflict(false, e.LastSeq <= o.State.LastAckedSeq, meta)
			case "permanent_invalid":
				if err = o.quarantineInvalid(); err != nil {
					return err
				}
				continue
			case "seq_gap":
				if repaired {
					return pushErr
				}
				repaired = true
				o.reconciled = false
				if err = o.repairRange(ctx, api, epoch, e.ExpectedSeq, f.Seq-1, e.PanelGeneration); err != nil {
					return err
				}
				continue
			default:
				return pushErr
			}
		}
		entry := AckedEntry{Epoch: epoch, Seq: f.Seq, PayloadHash: f.PayloadHash, RawPayload: f.RawPayload, AckedAt: time.Now().UTC(), PanelGeneration: receipt.PanelGeneration, BillingContextID: receipt.BillingContextID, OriginalResult: receipt.Result}
		// On either failure, inspect the disk record before any further network retry.
		if receipt.PanelGeneration != o.State.PanelGeneration {
			o.reconciled = false
		}
		o.needsRepair = true
		if err = o.Ring.Append(entry); err != nil {
			return err
		}
		if err = o.ack(entry); err != nil {
			return err
		}
		o.needsRepair = false
	}
}
