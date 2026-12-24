package hub

import (
	"sync"
	"testing"
	"time"
)

func TestPublishSubscribe(t *testing.T) {
	h := New(10)
	id, ch, snapshot, ok := h.Subscribe(0)
	if !ok || !snapshot {
		t.Fatalf("subscribe: ok=%v snapshot=%v", ok, snapshot)
	}
	seq := h.Publish("delta", []byte(`{"x":1}`))
	select {
	case f := <-ch:
		if len(f) == 0 {
			t.Fatal("empty frame")
		}
	case <-time.After(time.Second):
		t.Fatal("no frame received")
	}
	h.Unsubscribe(id)
	h.Publish("delta", []byte(`{"x":2}`)) // must not panic after unsubscribe
	if h.Clients() != 0 {
		t.Fatal("client left after unsubscribe")
	}
	_ = seq
}

func TestReplayAndSnapshot(t *testing.T) {
	h := New(10)
	_, ch1, _, _ := h.Subscribe(0)
	s1 := h.Publish("delta", []byte("one"))
	s2 := h.Publish("delta", []byte("two"))
	// Drain ch1 so the slow-client logic doesn't kick in.
	<-ch1
	<-ch1

	// New subscriber with lastSeq=s1 gets the missed frame, no snapshot.
	_, ch2, snapshot, _ := h.Subscribe(s1)
	if snapshot {
		t.Fatal("expected replay, not snapshot")
	}
	select {
	case f := <-ch2:
		if got := string(f); got == "" {
			t.Fatal("empty replay frame")
		}
	case <-time.After(time.Second):
		t.Fatal("replay frame missing")
	}

	// Overflow the replay buffer, then a stale lastSeq must force a snapshot.
	for i := 0; i < replayBuffer+10; i++ {
		h.Publish("delta", []byte("filler"))
	}
	_, _, snapshot, _ = h.Subscribe(s1)
	if !snapshot {
		t.Fatal("expected snapshot for stale lastSeq")
	}
	_ = s2
}

func TestSlowClientDisconnected(t *testing.T) {
	h := New(10)
	_, ch, _, _ := h.Subscribe(0)
	// Publish more than the client buffer (8) without reading.
	for i := 0; i < 20; i++ {
		h.Publish("delta", []byte("payload"))
	}
	deadline := time.Now().Add(time.Second)
	for h.Clients() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if h.Clients() != 0 {
		t.Fatal("slow client was not disconnected")
	}
	// The channel must be closed.
	if _, open := <-ch; open {
		// Buffer may still hold frames; drain until closed.
		for range ch {
		}
	}
}

func TestMaxClients(t *testing.T) {
	h := New(2)
	if _, _, _, ok := h.Subscribe(0); !ok {
		t.Fatal("first subscribe failed")
	}
	if _, _, _, ok := h.Subscribe(0); !ok {
		t.Fatal("second subscribe failed")
	}
	if _, _, _, ok := h.Subscribe(0); ok {
		t.Fatal("third subscribe should be rejected")
	}
}

func TestCloseAll(t *testing.T) {
	h := New(10)
	_, ch, _, _ := h.Subscribe(0)
	h.CloseAll()
	if h.Clients() != 0 {
		t.Fatal("clients remain")
	}
	if _, open := <-ch; open {
		t.Fatal("channel not closed")
	}
}

func TestConcurrentPublishSubscribe(t *testing.T) {
	h := New(100)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				id, ch, _, ok := h.Subscribe(0)
				if !ok {
					continue
				}
				select {
				case <-ch:
				case <-time.After(10 * time.Millisecond):
				}
				h.Unsubscribe(id)
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				h.Publish("delta", []byte("x"))
			}
		}()
	}
	wg.Wait()
}
