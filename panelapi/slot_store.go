package panelapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type FailureLock struct {
	TopologyRev    int64     `json:"topology_rev"`
	TopologyDigest string    `json:"topology_digest"`
	Err            string    `json:"err"`
	FailCount      int       `json:"fail_count"`
	FailedAt       time.Time `json:"failed_at"`
	NextRetryAt    time.Time `json:"next_retry_at"`
}

type TopologySlotStore struct{ Dir string }

func NewTopologySlotStore(dir string) *TopologySlotStore { return &TopologySlotStore{Dir: dir} }
func (s TopologySlotStore) path(name string) string {
	return filepath.Join(s.Dir, "topology."+name+".json")
}
func (s TopologySlotStore) load(name string) (SyncResponse, error) {
	var v SyncResponse
	b, err := os.ReadFile(s.path(name))
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	return v, err
}
func (s TopologySlotStore) Candidate() (SyncResponse, error) { return s.load("candidate") }
func (s TopologySlotStore) LastGood() (SyncResponse, error)  { return s.load("last-good") }
func (s TopologySlotStore) WriteCandidate(v SyncResponse) error {
	if err := v.Validate(); err != nil {
		return err
	}
	return writeJSON(s.path("candidate"), v)
}

// SaveHot persists only a successfully applied update of the running slot.
func (s TopologySlotStore) SaveHot(v SyncResponse) error {
	old, err := s.LastGood()
	if err != nil {
		return err
	}
	if old.TopologyRev != v.TopologyRev || old.TopologyDigest != v.TopologyDigest {
		return fmt.Errorf("hot update changed topology")
	}
	if err = v.Validate(); err != nil {
		return err
	}
	return writeJSON(s.path("last-good"), v)
}
func (s TopologySlotStore) ClearFailureLock() error {
	p := s.path("failure-lock")
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return syncParent(p)
}
func (s TopologySlotStore) PromoteCandidate() error {
	if err := os.Rename(s.path("candidate"), s.path("last-good")); err != nil {
		return err
	}
	return s.ClearFailureLock()
}
func (s TopologySlotStore) Failure() (*FailureLock, error) {
	b, err := os.ReadFile(s.path("failure-lock"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f FailureLock
	if err = json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	return &f, nil
}
func (s TopologySlotStore) ShouldAttemptTopology(rev int64, digest string, now time.Time) (bool, *FailureLock) {
	f, err := s.Failure()
	if err != nil {
		return false, nil
	}
	if f == nil || rev != f.TopologyRev || digest != f.TopologyDigest {
		return true, f
	}
	return f.FailCount < 3 && !now.Before(f.NextRetryAt), f
}
func (s TopologySlotStore) RecordFailure(v SyncResponse, reason string) error {
	prev, err := s.Failure()
	if err != nil {
		return err
	}
	f := FailureLock{TopologyRev: v.TopologyRev, TopologyDigest: v.TopologyDigest, FailedAt: time.Now().UTC(), Err: reason, FailCount: 1}
	if prev != nil && prev.TopologyRev == f.TopologyRev && prev.TopologyDigest == f.TopologyDigest {
		f.FailCount += prev.FailCount
	}
	f.NextRetryAt = f.FailedAt.Add([]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}[min(2, f.FailCount-1)])
	return writeJSON(s.path("failure-lock"), f)
}
func (s TopologySlotStore) RejectCandidate(reason string) error {
	v, err := s.Candidate()
	if err != nil && os.IsNotExist(err) {
		return err
	}
	if err == nil {
		if err = s.RecordFailure(v, reason); err != nil {
			return err
		}
	}
	p := s.path("failed." + decimal(time.Now().UnixNano()))
	if err = os.Rename(s.path("candidate"), p); err != nil {
		return err
	}
	return syncParent(p)
}
