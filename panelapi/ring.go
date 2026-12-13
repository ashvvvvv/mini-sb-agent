package panelapi

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const DefaultRingRetention = 72 * time.Hour

type AckedEntry struct {
	Epoch            string        `json:"epoch"`
	Seq              int64         `json:"seq"`
	PayloadHash      string        `json:"payload_hash"`
	RawPayload       []byte        `json:"raw_payload"`
	AckedAt          time.Time     `json:"acked_at"`
	PanelGeneration  string        `json:"panel_generation"`
	BillingContextID string        `json:"billing_context_id"`
	OriginalResult   TrafficResult `json:"original_result"`
}

// AckedRing has a single writer (the outbox loop). It owns no cached batches.
type AckedRing struct{ Path string }

func NewAckedRing(stateFile string) *AckedRing {
	return &AckedRing{Path: stateFile + ".acked-ring.jsonl"}
}
func (r *AckedRing) Append(e AckedEntry) error {
	if err := os.MkdirAll(filepath.Dir(r.Path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(r.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if e.AckedAt.IsZero() {
		e.AckedAt = time.Now().UTC()
	}
	if err = json.NewEncoder(f).Encode(e); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return syncParent(r.Path)
}

// A torn final record can be discarded. Interior damage must not erase later evidence.
func (r *AckedRing) walk(repair bool, visit func(AckedEntry, int64, int) error) error {
	f, err := os.Open(r.Path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	rd := bufio.NewReader(f)
	var offset int64
	for {
		line, err := rd.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err
		}
		if len(line) == 0 {
			return nil
		}
		var e AckedEntry
		if !json.Valid(line) {
			if _, peekErr := rd.Peek(1); repair && peekErr == io.EOF {
				log.Printf("trimmed incomplete final acked-ring record")
				return nil
			}
			return fmt.Errorf("invalid acked-ring record at %d", offset)
		}
		if json.Unmarshal(line, &e) != nil || e.Epoch == "" || e.Seq < 1 || e.PayloadHash != payloadHash(e.RawPayload) {
			return fmt.Errorf("invalid acked-ring identity at %d", offset)
		}
		if err := visit(e, offset, len(line)); err != nil {
			return err
		}
		offset += int64(len(line))
	}
}
func (r *AckedRing) RepairOnStartup() error { return r.rewrite(time.Time{}, true) }
func (r *AckedRing) Compact(now time.Time, retention time.Duration) error {
	if retention <= 0 {
		retention = DefaultRingRetention
	}
	return r.rewrite(now.Add(-retention), false)
}
func (r *AckedRing) rewrite(cutoff time.Time, repair bool) error {
	if _, err := os.Stat(r.Path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return rewriteAtomic(r.Path, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		type batchID struct {
			epoch string
			seq   int64
		}
		seen := make(map[batchID]string)
		return r.walk(repair, func(e AckedEntry, _ int64, _ int) error {
			if e.AckedAt.Before(cutoff) {
				return nil
			}
			key := batchID{e.Epoch, e.Seq}
			if h, ok := seen[key]; ok {
				if h != e.PayloadHash {
					return fmt.Errorf("conflicting acked-ring records")
				}
				return nil
			}
			seen[key] = e.PayloadHash
			return enc.Encode(e)
		})
	})
}

// Only offsets and sequence numbers are sorted. Replay decodes one batch at a time.
type ringRef struct {
	seq, offset int64
	size        int
}

func (r *AckedRing) index(epoch string, from, to int64) ([]ringRef, []SeqRange, error) {
	var refs []ringRef
	var gaps []SeqRange
	if from < 1 || from > to {
		return nil, nil, fmt.Errorf("invalid ledger interval")
	}
	err := r.walk(false, func(e AckedEntry, off int64, n int) error {
		if e.Epoch == epoch && e.Seq >= from && e.Seq <= to {
			refs = append(refs, ringRef{e.Seq, off, n})
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	compare := func(a, b ringRef) int { return cmp.Compare(a.seq, b.seq) }
	slices.SortStableFunc(refs, compare)
	refs = slices.CompactFunc(refs, func(a, b ringRef) bool { return a.seq == b.seq })
	last := from - 1
	for _, ref := range refs {
		if ref.seq > last+1 {
			gaps = append(gaps, SeqRange{last + 1, ref.seq - 1})
		}
		last = ref.seq
	}
	if last < to {
		gaps = append(gaps, SeqRange{last + 1, to})
	}
	return refs, gaps, nil
}
func (r *AckedRing) read(refs []ringRef, visit func(AckedEntry) error) error {
	if len(refs) == 0 {
		return nil
	}
	f, err := os.Open(r.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, ref := range refs {
		var e AckedEntry
		if err := json.NewDecoder(io.NewSectionReader(f, ref.offset, int64(ref.size))).Decode(&e); err != nil {
			return err
		}
		if err := visit(e); err != nil {
			return err
		}
	}
	return nil
}
func (r *AckedRing) LookupRange(epoch string, fromSeq, toSeq int64) ([]AckedEntry, []SeqRange, error) {
	refs, gaps, err := r.index(epoch, fromSeq, toSeq)
	if err != nil {
		return nil, nil, err
	}
	var entries []AckedEntry
	err = r.read(refs, func(e AckedEntry) error { entries = append(entries, e); return nil })
	return entries, gaps, err
}
