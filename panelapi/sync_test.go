package panelapi

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestFlattenKeepsNumericUsersAndDropsUUIDUsers(t *testing.T) {
	in := map[string]map[string][2]int64{
		"vless-tcp": {
			"1": {10, 20},
		},
		"hy2-udp": {
			"2":                                    {30, 40},
			"11111111-2222-3333-4444-555555555555": {50, 60},
		},
	}
	got := flatten(in)
	if len(got) != 2 {
		t.Fatalf("expected 2 numeric users, got %d: %#v", len(got), got)
	}
	if got["1"] != [2]int64{10, 20} {
		t.Fatalf("user 1 delta mismatch: %#v", got["1"])
	}
	if got["2"] != [2]int64{30, 40} {
		t.Fatalf("user 2 delta mismatch: %#v", got["2"])
	}
	if _, ok := got["11111111-2222-3333-4444-555555555555"]; ok {
		t.Fatalf("uuid-like user must not be pushed to panel api: %#v", got)
	}
}

func TestSerializedPollAndJitter(t *testing.T) {
	for range 50 {
		if v := jitterDuration(10 * time.Second); v < 8*time.Second || v > 12*time.Second {
			t.Fatal(v)
		}
		if jitterDuration(5*time.Millisecond) != 5*time.Millisecond {
			t.Fatal("short interval jittered")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var inside, polls, syncs atomic.Int32
	s := Syncer{Panel: emptyTestPanel{}, Every: time.Hour, PollEvery: 5 * time.Millisecond, BeforeSnapshot: func(context.Context) error {
		if inside.Add(1) != 1 {
			t.Error("concurrent poll")
		}
		defer inside.Add(-1)
		if polls.Add(1) == 4 {
			cancel()
		}
		return nil
	}, Snapshot: func() map[string]map[string][2]int64 {
		if inside.Load() != 0 {
			t.Error("concurrent snapshot")
		}
		return nil
	}, Commit: func(map[string]map[string][2]int64) {}, Users: func([]User) error { syncs.Add(1); return nil }}
	done := s.Start(ctx)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("separate polls did not run")
	}
	if syncs.Load() != 1 || polls.Load() < 4 {
		t.Fatal("polling changed panel cadence")
	}
}

type emptyTestPanel struct{ LocalUsers }

func (emptyTestPanel) FetchUsers(context.Context) ([]User, error) { return nil, nil }
