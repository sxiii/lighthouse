package store

import (
	"math"
	"testing"
	"time"
)

func TestRingOrderAndWrap(t *testing.T) {
	r := NewRing(3)
	r.Push(1)
	r.Push(2)
	r.Push(3)
	r.Push(4) // wraps, evicts 1
	got := r.Snapshot()
	want := []float32{2, 3, 4}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("snapshot = %v, want %v", got, want)
		}
	}
	if r.Len() != 3 {
		t.Fatalf("len = %d, want 3", r.Len())
	}
}

func TestRingNaNPadding(t *testing.T) {
	r := NewRing(4)
	r.Push(7)
	got := r.Snapshot()
	for i := 0; i < 3; i++ {
		if !math.IsNaN(float64(got[i])) {
			t.Fatalf("expected NaN padding, got %v", got)
		}
	}
	if got[3] != 7 {
		t.Fatalf("expected sample 7, got %v", got)
	}
}

func TestRingNegativeMeansNaN(t *testing.T) {
	r := NewRing(2)
	r.Push(-1)
	if !math.IsNaN(float64(r.Snapshot()[1])) {
		t.Fatal("expected NaN for negative sample")
	}
}

func TestStoreUpdateAndGet(t *testing.T) {
	s := New(60)
	now := time.Now()
	s.Update("a", Up, 12, now)
	snap, ok := s.Get("a")
	if !ok || snap.Status != Up || snap.LatencyMS != 12 {
		t.Fatalf("unexpected snap: %+v ok=%v", snap, ok)
	}
	if len(snap.History) != 60 {
		t.Fatalf("expected 60 history slots, got %d", len(snap.History))
	}
}

func TestStoreSyncIDsPrunes(t *testing.T) {
	s := New(10)
	s.Update("a", Up, 1, time.Now())
	s.Update("b", Up, 1, time.Now())
	s.SyncIDs(map[string]bool{"b": true})
	if _, ok := s.Get("a"); ok {
		t.Fatal("expected node a pruned")
	}
	if _, ok := s.Get("b"); !ok {
		t.Fatal("expected node b kept")
	}
}

func TestStatusString(t *testing.T) {
	cases := map[Status]string{Unknown: "unknown", Up: "up", Degraded: "degraded", Down: "down", Paused: "paused", Discovered: "discovered"}
	for st, want := range cases {
		if st.String() != want {
			t.Fatalf("status %d = %q, want %q", st, st.String(), want)
		}
	}
}
