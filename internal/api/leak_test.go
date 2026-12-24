package api

import (
	"io"
	"net/http"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// TestSSECyclesNoLeak runs 1000 connect/disconnect cycles; no goroutines or
// hub clients may survive (goleak runs via TestMain after all tests).
func TestSSECyclesNoLeak(t *testing.T) {
	e := newTestEnv(t)
	for i := 0; i < 1000; i++ {
		resp, err := e.client.Get(e.srv.URL + "/api/v1/stream")
		if err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		_, _ = io.CopyN(io.Discard, resp.Body, 128)
		_ = resp.Body.Close()
	}
	deadline := time.Now().Add(5 * time.Second)
	for e.app.pubHub.Clients() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := e.app.pubHub.Clients(); n != 0 {
		t.Fatalf("%d SSE clients left in hub", n)
	}
	_ = http.StatusOK
}
