package panelapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

type testLedger struct {
	pushes                    []TrafficV2Payload
	bytes                     [][]byte
	recoveries                []TrafficRecoverRequest
	fail                      error
	dropReceipt, dropRecovery bool
	applied                   map[string]TrafficV2Response
}

func (a *testLedger) PushTrafficRaw(_ context.Context, epoch string, seq int64, b []byte) (TrafficV2Response, error) {
	var p TrafficV2Payload
	if err := json.Unmarshal(b, &p); err != nil {
		return TrafficV2Response{}, err
	}
	a.pushes = append(a.pushes, p)
	a.bytes = append(a.bytes, bytes.Clone(b))
	if a.fail != nil {
		err := a.fail
		a.fail = nil
		return TrafficV2Response{}, err
	}
	if a.applied == nil {
		a.applied = map[string]TrafficV2Response{}
	}
	k := epoch + ":" + decimal(seq)
	if receipt, ok := a.applied[k]; ok {
		receipt.Duplicate = true
		receipt.Applied = false
		return receipt, nil
	}
	result := TrafficResult{AcceptedCount: 1, AcceptedRawU: p.Items[0].U, AcceptedRawD: p.Items[0].D, Rejected: []RejectedItem{{"22:5", 22, 5, "gone"}}}
	out := TrafficV2Response{Applied: true, Epoch: epoch, Seq: seq, PanelGeneration: "gen", BillingContextID: "test-bill", Result: result}
	a.applied[k] = out
	if a.dropReceipt {
		a.dropReceipt = false
		return TrafficV2Response{}, io.ErrUnexpectedEOF
	}
	return out, nil
}
func (a *testLedger) RecoverTraffic(_ context.Context, r TrafficRecoverRequest) (TrafficRecoverResponse, error) {
	a.recoveries = append(a.recoveries, r)
	if a.dropRecovery {
		a.dropRecovery = false
		return TrafficRecoverResponse{}, io.EOF
	}
	return TrafficRecoverResponse{RecoveryID: r.RecoveryID, NewEpoch: r.NewEpoch}, nil
}
func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func testOutbox(t *testing.T, path string) *Outbox {
	t.Helper()
	if path == "" {
		path = filepath.Join(t.TempDir(), "state.json")
	}
	o, err := OpenOutbox(path, "test")
	requireOK(t, err)
	return o
}
func accumulate(t *testing.T, o *Outbox, rev int64) {
	t.Helper()
	requireOK(t, o.Checkpoint(rev, PendingTraffic{"vless:21": {1: {2, 3}}, "hysteria:22": {5: {0, 6}}}, map[string]TrackerBaseline{"xray": {PID: 1, StartTime: 2, Last: map[string][2]int64{"x": {9, 10}}}}, time.Now(), false))
}

var okLedger = SyncMeta{PanelGeneration: "gen", LedgerRecoveryStatus: "ok"}

func TestP301P302LostReceiptRestart(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{dropReceipt: true}
	accumulate(t, o, 14)
	if err := o.FlushAndReconcile(t.Context(), a, okLedger); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	first := o.State.Inflight
	if first == nil || !bytes.Equal(first.RawPayload, a.bytes[0]) || first.PayloadHash != payloadHash(a.bytes[0]) {
		t.Fatal("inflight was not frozen")
	}
	p := a.pushes[0]
	if p.Items[0].ItemKey != "21:1" || p.Items[1].ItemKey != "22:5" {
		t.Fatal(p.Items)
	}
	slices.Reverse(p.Items)
	raw, h, err := FreezeTrafficV2Payload(p)
	requireOK(t, err)
	if !bytes.Equal(raw, a.bytes[0]) || h != first.PayloadHash || p.Items[0].ItemKey != "22:5" {
		t.Fatal("unstable ordering or mutated input")
	}
	o = testOutbox(t, o.Path)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{}))
	if len(a.applied) != 1 || !bytes.Equal(a.bytes[0], a.bytes[1]) || o.State.LastAckedHash != h || o.State.Inflight != nil {
		t.Fatal("retry rebilled or diverged")
	}
	entries, gaps, err := o.Ring.LookupRange(o.State.Epoch, 1, 1)
	requireOK(t, err)
	if len(gaps) != 0 || len(entries) != 1 || entries[0].OriginalResult.Rejected[0].Reason != "gone" || entries[0].BillingContextID != "test-bill" {
		t.Fatal(entries, gaps)
	}
}
func TestP303ConflictQuarantinesAll(t *testing.T) {
	o := testOutbox(t, "")
	requireOK(t, o.SetPanelGeneration("gen"))
	accumulate(t, o, 7)
	requireOK(t, o.Freeze())
	accumulate(t, o, 7)
	old := o.State.Epoch
	resets := 0
	o.OnConflictReset = func() { resets++ }
	a := &testLedger{fail: &TrafficAPIError{Code: "cursor_conflict", LastSeq: 7, EpochStatus: "sealed"}}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	if o.State.Epoch == old || o.State.NextSeq != 1 || len(o.State.SealedEpochs) != 0 || o.State.Inflight != nil || len(o.State.Pending) != 0 || len(o.State.TrackerBaselines) != 0 || resets != 1 || len(a.pushes) != 1 {
		t.Fatal("old history escaped isolation")
	}
	files, _ := filepath.Glob(o.Path + ".quarantine.*.json")
	if len(files) != 1 {
		t.Fatal(files)
	}
	b, err := os.ReadFile(files[0])
	requireOK(t, err)
	var evidence struct {
		OutboxState
		ID       string            `json:"quarantine_id"`
		Reason   string            `json:"reason"`
		Conflict *conflictEvidence `json:"conflict"`
	}
	requireOK(t, json.Unmarshal(b, &evidence))
	if evidence.Epoch != old || evidence.Inflight == nil || len(evidence.Pending) != 2 || evidence.TrackerBaselines["xray"].Last["x"][0] != 9 || evidence.ID == "" || evidence.Reason != "cursor_conflict" || evidence.Conflict == nil || evidence.Conflict.CommittedSeq != 7 || evidence.Conflict.EpochStatus != "sealed" {
		t.Fatal("incomplete conflict evidence")
	}
	requireOK(t, o.Checkpoint(8, PendingTraffic{"vless:21": {2: {8, 1}}}, nil, time.Now(), false))
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	if len(a.pushes) != 2 || a.pushes[1].Epoch == old || len(a.pushes[1].Items) != 1 || a.pushes[1].Items[0].UserID != 2 {
		t.Fatal(a.pushes)
	}
}
func TestP304ToP306IdleActiveAndSealedReplay(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	for range 3 {
		accumulate(t, o, 2)
		requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	}
	before, _ := os.ReadFile(o.Ring.Path)
	old := o.State.Epoch
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerCommittedSeq: 1, LedgerRecoveryStatus: "replay_required", PanelGeneration: "restored"}))
	if len(a.pushes) != 5 || a.pushes[3].Seq != 2 || a.pushes[4].Seq != 3 || a.pushes[3].Mode != "recovery_replay" || a.pushes[4].PanelGeneration != "restored" {
		t.Fatal(a.pushes)
	}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerRecoveryStatus: "conflict", PanelGeneration: "restored"}))
	o = testOutbox(t, o.Path)
	if o.SealedSummary() != old+":3" {
		t.Fatal(o.SealedSummary())
	}
	active := o.State.Epoch
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{PanelGeneration: "restored2", LedgerRecoveryStatus: "sealed_mismatch", LedgerMissingEpochs: old + ":1..3"}))
	after, _ := os.ReadFile(o.Ring.Path)
	if !bytes.Equal(before, after) || o.State.Epoch != active || len(a.pushes) != 8 || a.pushes[5].Epoch != old || a.pushes[5].Mode != "recovery_replay" || o.State.LastAckedSeq != 0 {
		t.Fatal("rewrote original evidence or advanced sealed traffic")
	}
}
func TestP307RingFsyncOrderingAndRepair(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	accumulate(t, o, 2)
	path := o.Ring.Path
	o.Ring.Path = t.TempDir()
	if o.FlushAndReconcile(t.Context(), a, okLedger) == nil || o.State.Inflight == nil || o.State.LastAckedSeq != 0 {
		t.Fatal("advanced through failed append")
	}
	o.Ring.Path = path
	f := o.State.Inflight
	// Simulate a crash after the durable append and before the state rename.
	entry := AckedEntry{Epoch: o.State.Epoch, Seq: 1, RawPayload: f.RawPayload, PayloadHash: f.PayloadHash, PanelGeneration: "gen", AckedAt: time.Now().Add(-73 * time.Hour)}
	requireOK(t, o.Ring.Append(entry))
	requireOK(t, o.Ring.Append(entry))
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	requireOK(t, err)
	_, err = file.WriteString("{\"seq\":")
	requireOK(t, err)
	requireOK(t, file.Close())
	o = testOutbox(t, o.Path)
	b, _ := os.ReadFile(path)
	if bytes.Count(b, []byte("\n")) != 1 || o.State.Inflight != nil || o.State.LastAckedSeq != 1 {
		t.Fatal("did not finish interrupted commit")
	}
	accumulate(t, o, 2)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	requireOK(t, o.Compact(time.Now()))
	es, g, err := o.Ring.LookupRange(o.State.Epoch, 1, 4)
	requireOK(t, err)
	if len(es) != 1 || es[0].Seq != 2 || !slices.Equal(g, []SeqRange{{1, 1}, {3, 4}}) {
		t.Fatal(g, es)
	}
}
func TestP308PartialGapRecoveryStableAcrossRestart(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	for range 3 {
		accumulate(t, o, 3)
		requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	}
	old := o.State.Epoch
	es, _, err := o.Ring.LookupRange(old, 3, 3)
	requireOK(t, err)
	requireOK(t, os.Remove(o.Ring.Path))
	requireOK(t, o.Ring.Append(es[0]))
	accumulate(t, o, 3)
	a.fail = &TrafficAPIError{Code: "seq_gap", ExpectedSeq: 2, PanelGeneration: "recovered"}
	a.dropRecovery = true
	if err := o.FlushAndReconcile(t.Context(), a, okLedger); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if o.State.Inflight == nil || o.State.PendingRecovery == nil {
		t.Fatal("recovery not saved")
	}
	r := a.recoveries[0]
	if r.Inflight.OldSeq != 4 || r.Inflight.PayloadHash != o.State.Inflight.PayloadHash || !slices.Equal(r.RecoverableSeqs, []int64{3}) || !slices.Equal(r.UnrecoverableRanges, []SeqRange{{2, 2}}) {
		t.Fatal(r)
	}
	accumulate(t, o, 4)
	o = testOutbox(t, o.Path)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{}))
	if !reflect.DeepEqual(a.recoveries[0], a.recoveries[1]) || o.State.PendingRecovery != nil || o.State.Epoch != r.NewEpoch || o.State.LastAckedSeq != 2 || len(a.pushes) != 6 || a.pushes[4].Seq != 1 || a.pushes[4].Epoch != r.NewEpoch || !reflect.DeepEqual(a.pushes[4].Items, a.pushes[3].Items) || a.pushes[5].TopologyRev != 4 {
		t.Fatal("unstable migration", a.pushes)
	}
}

func TestP310P311RevisionRequiresReconciliation(t *testing.T) {
	o := testOutbox(t, "")
	requireOK(t, o.SetPanelGeneration("gen"))
	a := &testLedger{}
	active := map[string]struct{}{"vless:21": {}, "hysteria:22": {}}
	accumulate(t, o, 2)
	if !o.HasForeignOrOldHandoffItems(active, 3) || !o.HasForeignOrOldHandoffItems(nil, 2) {
		t.Fatal("undetected handoff")
	}
	requireOK(t, o.Freeze())
	if !o.HasForeignOrOldHandoffItems(active, 3) {
		t.Fatal("inflight handoff")
	}
	requireOK(t, o.AdvanceRevision(active, 3, 3))
	if o.State.AckedTopologyRev != 0 {
		t.Fatal("advanced before push")
	}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	requireOK(t, o.AdvanceRevision(active, 3, 4))
	if o.State.AckedTopologyRev != 0 {
		t.Fatal("unissued revision")
	}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerRecoveryStatus: "replay_required", PanelGeneration: "new"}))
	requireOK(t, o.AdvanceRevision(active, 3, 3))
	if o.State.AckedTopologyRev != 0 {
		t.Fatal("advanced without confirming replay")
	}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerRecoveryStatus: "ok", LedgerCommittedSeq: 1, LedgerCommittedHash: o.State.LastAckedHash, PanelGeneration: "new"}))
	requireOK(t, o.AdvanceRevision(active, 3, 3))
	requireOK(t, o.AdvanceRevision(active, 1, 1))
	if testOutbox(t, o.Path).State.AckedTopologyRev != 3 {
		t.Fatal("revision not monotonic or durable")
	}
}
func TestP312P313SlotsAndCappedRetries(t *testing.T) {
	s := NewTopologySlotStore(t.TempDir())
	v := SyncResponse{SchemaVersion: 2, TopologyRev: 1, TopologyDigest: "first", Nodes: []SyncNode{}}
	requireOK(t, s.WriteCandidate(v))
	requireOK(t, s.PromoteCandidate())
	v.TopologyRev = 2
	v.TopologyDigest = "second"
	for i, d := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute} {
		requireOK(t, s.WriteCandidate(v))
		requireOK(t, s.RejectCandidate("failed"))
		v.UsersRev = "changed"
		v.Agent.NodeRateMbps++
		v.SyncInterval++
		ok, f := s.ShouldAttemptTopology(2, "second", time.Now())
		if ok || f == nil || f.FailCount != i+1 || f.NextRetryAt.Sub(f.FailedAt) != d {
			t.Fatal(f)
		}
		if ok, _ = s.ShouldAttemptTopology(2, "second", f.NextRetryAt); ok != (i < 2) {
			t.Fatal("retry cap")
		}
		good, err := s.LastGood()
		if err != nil || good.TopologyRev != 1 {
			t.Fatal("last good overwritten")
		}
	}
	if ok, _ := s.ShouldAttemptTopology(2, "third", time.Now()); !ok {
		t.Fatal("new digest locked")
	}
	requireOK(t, s.WriteCandidate(v))
	requireOK(t, s.PromoteCandidate())
	if f, err := s.Failure(); f != nil || err != nil {
		t.Fatal(f, err)
	}
}
func TestP315PoisonAndCorruptState(t *testing.T) {
	o := testOutbox(t, "")
	requireOK(t, o.SetPanelGeneration("gen"))
	accumulate(t, o, 1)
	requireOK(t, o.Freeze())
	accumulate(t, o, 2)
	a := &testLedger{fail: &TrafficAPIError{Code: "permanent_invalid", StatusCode: 422}}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	if len(a.pushes) != 2 || a.pushes[1].Seq != 1 || a.pushes[1].TopologyRev != 2 || o.State.LastAckedSeq != 1 {
		t.Fatal(a.pushes)
	}
	files, _ := filepath.Glob(o.Path + ".quarantine.*.json")
	if len(files) != 1 {
		t.Fatal(files)
	}
	old := o.State.Epoch
	requireOK(t, os.WriteFile(o.Path, []byte("{"), 0600))
	o = testOutbox(t, o.Path)
	files, _ = filepath.Glob(o.Path + ".corrupt.*")
	if o.State.Epoch == old || o.State.NextSeq != 1 || len(files) != 1 {
		t.Fatal("failed to quarantine corrupt file")
	}
}

func TestP306SealedGapWithInflightAndRecoveryReceipt(t *testing.T) {
	o := testOutbox(t, "")
	requireOK(t, o.SetPanelGeneration("gen"))
	a := &testLedger{dropRecovery: true}
	accumulate(t, o, 3)
	requireOK(t, o.Freeze())
	old := o.State.Epoch
	err := o.FlushAndReconcile(t.Context(), a, SyncMeta{PanelGeneration: "gen", LedgerRecoveryStatus: "sealed_mismatch", LedgerMissingEpochs: "prev:2..4"})
	if !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	r := o.State.PendingRecovery
	if r == nil || r.OldEpoch != "prev" || r.NewEpoch == old || r.Inflight != nil || !slices.Equal(r.UnrecoverableRanges, []SeqRange{{2, 4}}) {
		t.Fatal(r)
	}
	o = testOutbox(t, o.Path)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{}))
	if o.State.Epoch != old || len(a.pushes) != 1 || a.pushes[0].Epoch != old || a.pushes[0].Seq != 1 {
		t.Fatal(o.State.Epoch, a.pushes)
	}
}
func TestSequenceGapCoveredReplaysBeforeRetry(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	for range 2 {
		accumulate(t, o, 1)
		requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	}
	accumulate(t, o, 2)
	a.fail = &TrafficAPIError{Code: "seq_gap", ExpectedSeq: 1, PanelGeneration: "restored"}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	if len(a.bytes) != 6 || !bytes.Equal(a.bytes[2], a.bytes[5]) || a.pushes[3].Mode != "recovery_replay" || a.pushes[4].Seq != 2 || o.State.LastAckedSeq != 3 {
		t.Fatal("gap retry changed frozen payload")
	}
}

func TestP309ReplayWatermarkAndOriginalBillingEvidence(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	accumulate(t, o, 3)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	before := o.State.LastAckedHash
	entries, _, err := o.Ring.LookupRange(o.State.Epoch, 1, 1)
	requireOK(t, err)
	original := entries[0]
	a.applied[o.State.Epoch+":1"] = TrafficV2Response{Epoch: o.State.Epoch, Seq: 1, PanelGeneration: "restored", BillingContextID: "changed", Result: TrafficResult{AcceptedCount: 2, AcceptedRawU: 2, AcceptedRawD: 9}}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerRecoveryStatus: "replay_required", PanelGeneration: "restored"}))
	o = testOutbox(t, o.Path)
	after := payloadHash(a.bytes[1])
	if before == after || o.State.LastAckedHash != after {
		t.Fatal("incorrect replay watermark")
	}
	entries, _, err = o.Ring.LookupRange(o.State.Epoch, 1, 1)
	requireOK(t, err)
	if !reflect.DeepEqual(original, entries[0]) {
		t.Fatal("original billing evidence overwritten")
	}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerRecoveryStatus: "ok", PanelGeneration: "restored", LedgerCommittedSeq: 1, LedgerCommittedHash: after}))
	requireOK(t, o.AdvanceRevision(nil, 3, 3))
	if o.State.AckedTopologyRev != 3 {
		t.Fatal("replay never reconciled")
	}
}

func TestIncompleteRecoveryReceiptLeavesPending(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	accumulate(t, o, 1)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	requireOK(t, os.Remove(o.Ring.Path))
	accumulate(t, o, 1)
	requireOK(t, o.Freeze())
	url, ch := serveOnce(t, response(200, "", "{}"))
	c := NewControlPlaneClient(url, "sample", "test")
	err := o.FlushAndReconcile(t.Context(), c, SyncMeta{LedgerRecoveryStatus: "replay_required", PanelGeneration: "restored"})
	if err == nil {
		t.Fatal("empty recovery receipt released inflight")
	}
	old := o.State.Epoch
	o = testOutbox(t, o.Path)
	r := o.State.PendingRecovery
	if r == nil || r.RecoveryID != (<-ch).headers["idempotency-key"] || o.State.Inflight == nil || o.State.Epoch != old {
		t.Fatal("pending migration lost")
	}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{}))
	if a.recoveries[0].RecoveryID != r.RecoveryID || o.State.Epoch != r.NewEpoch || o.State.LastAckedSeq != 1 {
		t.Fatal("wrong migration identity")
	}
}

func TestFreezeWaitsForPanelGenerationAndReplayZeroGap(t *testing.T) {
	o := testOutbox(t, "")
	accumulate(t, o, 2)
	requireOK(t, o.Freeze())
	if o.State.Inflight != nil || len(o.State.Pending) == 0 {
		t.Fatal("froze traffic before panel_generation was known")
	}
	requireOK(t, o.SetPanelGeneration("pg_1"))
	requireOK(t, o.Freeze())
	if o.State.Inflight == nil {
		t.Fatal("did not freeze after panel_generation was set")
	}
	a := &testLedger{}
	// xboard-go reports replay_required with committed_seq == last_acked_seq when a
	// migration or pending recovery marker is active; outbox must not fail on from > to
	// and must still push inflight while refusing to advance topology revision.
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{PanelGeneration: "pg_1", LedgerCommittedSeq: 0, LedgerRecoveryStatus: "replay_required"}))
	if len(a.pushes) != 1 || o.State.LastAckedSeq != 1 {
		t.Fatal("failed to push inflight under replay_required with committed==acked")
	}
	requireOK(t, o.AdvanceRevision(map[string]struct{}{"vless:21": {}, "hysteria:22": {}}, 2, 2))
	if o.State.AckedTopologyRev != 0 {
		t.Fatal("advanced topology revision while ledger was replay_required")
	}
}

func TestRecoveryUpdatesPanelGenerationOn409Mismatch(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	accumulate(t, o, 1)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	requireOK(t, os.Remove(o.Ring.Path))
	accumulate(t, o, 1)
	requireOK(t, o.Freeze())
	url, _ := serveOnce(t, response(409, "", `{"error":"panel_generation_mismatch","panel_generation":"pg_2"}`))
	c := NewControlPlaneClient(url, "sample", "test")
	err := o.FlushAndReconcile(t.Context(), c, SyncMeta{LedgerRecoveryStatus: "replay_required", PanelGeneration: "pg_1"})
	if err == nil {
		t.Fatal("expected mismatch error")
	}
	o = testOutbox(t, o.Path)
	if o.State.PendingRecovery == nil || o.State.PendingRecovery.PanelGeneration != "pg_2" || o.State.PanelGeneration != "pg_2" {
		t.Fatalf("pending recovery did not adopt panel_generation: %+v", o.State.PendingRecovery)
	}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{}))
	if o.State.PendingRecovery != nil || a.recoveries[0].PanelGeneration != "pg_2" {
		t.Fatalf("recovery retry failed: %+v", a.recoveries)
	}
}

func TestRecoveryUpdatesPanelGenerationFromSyncHeaderFallback(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	accumulate(t, o, 1)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	requireOK(t, os.Remove(o.Ring.Path))
	accumulate(t, o, 1)
	requireOK(t, o.Freeze())
	// First call creates PendingRecovery with pg_1, then server returns 409 without panel_generation in body.
	url1, _ := serveOnce(t, response(503, "", ""))
	if err := o.FlushAndReconcile(t.Context(), NewControlPlaneClient(url1, "sample", "test"), SyncMeta{LedgerRecoveryStatus: "replay_required", PanelGeneration: "pg_1"}); err == nil {
		t.Fatal("expected 503 error")
	}
	url2, _ := serveOnce(t, response(409, "", `{"error":"panel_generation_mismatch"}`))
	if err := o.FlushAndReconcile(t.Context(), NewControlPlaneClient(url2, "sample", "test"), SyncMeta{PanelGeneration: "pg_3"}); err == nil {
		t.Fatal("expected 409 mismatch error")
	}
	o = testOutbox(t, o.Path)
	if o.State.PendingRecovery == nil || o.State.PendingRecovery.PanelGeneration != "pg_3" || o.State.PanelGeneration != "pg_3" {
		t.Fatalf("expected fallback generation from SyncMeta: %+v", o.State.PendingRecovery)
	}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{}))
	if o.State.PendingRecovery != nil || a.recoveries[0].PanelGeneration != "pg_3" {
		t.Fatalf("recovery retry after fallback generation failed: %+v", a.recoveries)
	}
}

type quarantineRecord struct {
	OutboxState
	ID       string            `json:"quarantine_id"`
	Reason   string            `json:"reason"`
	Conflict *conflictEvidence `json:"conflict"`
}

func readQuarantineRecords(t *testing.T, outboxPath string) []quarantineRecord {
	t.Helper()
	files, err := filepath.Glob(outboxPath + ".quarantine.*.json")
	requireOK(t, err)
	records := make([]quarantineRecord, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		requireOK(t, err)
		var rec quarantineRecord
		requireOK(t, json.Unmarshal(b, &rec))
		records = append(records, rec)
	}
	return records
}

func findQuarantineByReason(records []quarantineRecord, reason string) *quarantineRecord {
	for i := range records {
		if records[i].Reason == reason {
			return &records[i]
		}
	}
	return nil
}

func assertNoCorruptFiles(t *testing.T, outboxPath string) {
	t.Helper()
	files, err := filepath.Glob(outboxPath + ".corrupt.*")
	requireOK(t, err)
	if len(files) != 0 {
		t.Fatalf("unexpected corrupt state files: %v", files)
	}
}

func TestConflictOnSealedEpochClearsHistoryAndStopsSpinning(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	resets := 0
	o.OnConflictReset = func() { resets++ }
	accumulate(t, o, 1)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	old := o.State.Epoch
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerRecoveryStatus: "conflict", PanelGeneration: "gen"}))
	if o.SealedSummary() != old+":1" || o.State.LastAckedSeq != 0 || o.State.NextSeq != 1 || o.State.LastAckedHash != "" || resets != 1 {
		t.Fatalf("expected active epoch in sealed history after first conflict, got %q seq=%d next=%d resets=%d", o.SealedSummary(), o.State.LastAckedSeq, o.State.NextSeq, resets)
	}
	active := o.State.Epoch
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerRecoveryStatus: "conflict", PanelGeneration: "gen", LedgerCommittedSeq: 0, LedgerCommittedHash: ""}))
	if o.State.Epoch != active || o.State.NextSeq != 1 || o.State.LastAckedHash != "" || len(o.State.SealedEpochs) != 0 || o.SealedSummary() != "" || resets != 1 {
		t.Fatalf("expected sealed epochs cleared in place, got epoch=%q sealed=%+v resets=%d", o.State.Epoch, o.State.SealedEpochs, resets)
	}
	if !o.State.valid() {
		t.Fatal("state invalid after clearing sealed epochs")
	}
	requireOK(t, o.AdvanceRevision(map[string]struct{}{"vless:21": {}}, 2, 2))
	if o.State.AckedTopologyRev != 0 {
		t.Fatalf("topology revision advanced before clean ok sync: %d", o.State.AckedTopologyRev)
	}
	o = testOutbox(t, o.Path)
	assertNoCorruptFiles(t, o.Path)
	records := readQuarantineRecords(t, o.Path)
	if len(records) != 2 || findQuarantineByReason(records, "cursor_conflict") == nil || findQuarantineByReason(records, "sealed_cursor_conflict") == nil {
		t.Fatalf("unexpected quarantine records: %+v", records)
	}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerRecoveryStatus: "ok", PanelGeneration: "gen"}))
	requireOK(t, o.AdvanceRevision(map[string]struct{}{"vless:21": {}}, 2, 2))
	if o.State.AckedTopologyRev != 2 {
		t.Fatalf("expected topology revision 2 after clearing sealed conflict, got %d", o.State.AckedTopologyRev)
	}
}

func TestSealedConflictWithActiveProgressPreservesTraffic(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	resets := 0
	o.OnConflictReset = func() { resets++ }
	accumulate(t, o, 1)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerRecoveryStatus: "conflict", PanelGeneration: "gen"}))
	e2 := o.State.Epoch
	accumulate(t, o, 2)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{}))
	h1 := o.State.LastAckedHash
	accumulate(t, o, 2)
	pushesBefore := len(a.pushes)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{
		LedgerRecoveryStatus: "conflict",
		PanelGeneration:      "gen",
		LedgerCommittedSeq:   1,
		LedgerCommittedHash:  h1,
	}))
	if o.State.Epoch != e2 || o.State.LastAckedSeq != 1 || len(o.State.SealedEpochs) != 0 || len(o.State.Pending) != 2 || resets != 1 || len(a.pushes) != pushesBefore {
		t.Fatalf("sealed conflict failed to preserve active state: %+v", o.State)
	}
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{
		LedgerRecoveryStatus: "ok",
		PanelGeneration:      "gen",
		LedgerCommittedSeq:   1,
		LedgerCommittedHash:  h1,
	}))
	if o.State.LastAckedSeq != 2 || len(o.State.Pending) != 0 {
		t.Fatalf("preserved pending batch not delivered: %+v", o.State)
	}
}

func TestActiveConflictServerAheadDoesNotAppendToSealedEpochs(t *testing.T) {
	o := testOutbox(t, "")
	a := &testLedger{}
	accumulate(t, o, 1)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, okLedger))
	e0 := o.State.Epoch
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{LedgerRecoveryStatus: "conflict", PanelGeneration: "gen"}))
	accumulate(t, o, 1)
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{}))
	e1 := o.State.Epoch
	requireOK(t, o.FlushAndReconcile(t.Context(), a, SyncMeta{
		LedgerRecoveryStatus: "conflict",
		PanelGeneration:      "gen",
		LedgerCommittedSeq:   3,
		LedgerCommittedHash:  "server-seq-3",
	}))
	if o.State.Epoch == e1 || o.SealedSummary() != e0+":1" || len(o.State.SealedEpochs) != 1 {
		t.Fatalf("server-ahead sync conflict should not append E1:1: %+v", o.State.SealedEpochs)
	}
}
