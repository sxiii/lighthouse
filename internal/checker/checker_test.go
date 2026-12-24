package checker

import (
	"context"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"svcmap/internal/config"
	"svcmap/internal/store"
)

func epHTTP(url string, expect ...int) *config.Endpoint {
	return &config.Endpoint{URL: url, Check: config.Check{Type: "http", ExpectStatus: expect}}
}

func TestProbeHTTPOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	res, err := ProbeHTTP(context.Background(), srv.URL, time.Second, []int{200})
	if err != nil || !res.OK {
		t.Fatalf("expected OK, got res=%+v err=%v", res, err)
	}
	if res.Latency <= 0 {
		t.Fatalf("expected positive latency, got %v", res.Latency)
	}
}

func TestProbeHTTPFallbackToGET(t *testing.T) {
	var headCalls, getCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			headCalls++
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		getCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	res, err := ProbeHTTP(context.Background(), srv.URL, time.Second, []int{200})
	if err != nil || !res.OK {
		t.Fatalf("expected OK via GET fallback, res=%+v err=%v", res, err)
	}
	if headCalls != 1 || getCalls != 1 {
		t.Fatalf("expected 1 HEAD + 1 GET, got head=%d get=%d", headCalls, getCalls)
	}
}

func TestProbeHTTPExpectStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMovedPermanently)
	}))
	defer srv.Close()

	if res, err := ProbeHTTP(context.Background(), srv.URL, time.Second, []int{301}); err != nil || !res.OK {
		t.Fatalf("expected OK for 301 in expect list, res=%+v err=%v", res, err)
	}
	if res, err := ProbeHTTP(context.Background(), srv.URL, time.Second, []int{200}); err != nil || res.OK {
		t.Fatalf("expected NOT OK for 301 not in list, res=%+v err=%v", res, err)
	}
}

func TestProbeTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	defer ln.Close()

	res, err := ProbeTCP(context.Background(), ln.Addr().String(), time.Second)
	if err != nil || !res.OK {
		t.Fatalf("expected TCP OK, res=%+v err=%v", res, err)
	}

	// Closed port: grab a port then release it.
	closed := freePort(t)
	if _, err := ProbeTCP(context.Background(), closed, 300*time.Millisecond); err == nil {
		t.Fatal("expected TCP error on closed port")
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func newTestScheduler(st *store.Store) *Scheduler {
	return New(func() *config.Config { return &config.Config{} }, st, 4)
}

func res(ok bool, ms int64) ProbeResult {
	return ProbeResult{OK: ok, Latency: time.Duration(ms) * time.Millisecond}
}

func TestDecideStatuses(t *testing.T) {
	settings := config.Settings{
		DegradedMS:    100,
		FailThreshold: 3,
		HistoryPoints: 10,
	}
	cases := []struct {
		name      string
		out       []endpointOutcome
		prevFails int
		wantSt    store.Status
		wantFails int
	}{
		{"single ok fast", []endpointOutcome{{"external", res(true, 10)}}, 0, store.Up, 0},
		{"single ok slow", []endpointOutcome{{"external", res(true, 250)}}, 0, store.Degraded, 0},
		{"single fail 1 from unknown is red right away", []endpointOutcome{{"external", res(false, 0)}}, 0, store.Down, 1},
		{"single fail threshold", []endpointOutcome{{"external", res(false, 0)}}, 2, store.Down, 3},
		{"dual both ok", []endpointOutcome{{"external", res(true, 10)}, {"internal", res(true, 5)}}, 0, store.Up, 0},
		{"dual one failed", []endpointOutcome{{"external", res(true, 10)}, {"internal", res(false, 0)}}, 0, store.Degraded, 0},
		{"dual both fail threshold", []endpointOutcome{{"external", res(false, 0)}, {"internal", res(false, 0)}}, 2, store.Down, 3},
		{"dual both fail below threshold, prev unknown", []endpointOutcome{{"external", res(false, 0)}, {"internal", res(false, 0)}}, 1, store.Down, 2},
		{"no capability only", []endpointOutcome{{"external", ProbeResult{NoCap: true}}}, 0, store.Unknown, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := store.New(10)
			st.Update("n1", store.Unknown, -1, time.Now())
			c := newTestScheduler(st)
			n := &config.Node{ID: "n1"}
			gotSt, gotFails := c.decide(n, tc.out, settings, tc.prevFails)
			if gotSt != tc.wantSt || gotFails != tc.wantFails {
				t.Fatalf("decide = (%v, %d), want (%v, %d)", gotSt, gotFails, tc.wantSt, tc.wantFails)
			}
		})
	}
}

func TestSchedulerUpDownIntegration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	url := srv.URL

	st := store.New(60)
	cfg := &config.Config{
		Root:     config.Root{ID: "root", Name: "r"},
		Settings: config.Settings{DefaultInterval: config.Duration{Duration: 30 * time.Millisecond}, Timeout: config.Duration{Duration: time.Second}, DegradedMS: 500, FailThreshold: 2, HistoryPoints: 60},
		Nodes: []config.Node{{
			ID: "web", Name: "Web", Parent: "root", Public: true,
			External: epHTTP(url, 200),
		}},
	}
	c := New(func() *config.Config { return cfg }, st, 4)
	c.tick = 5 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := st.Get("web"); ok && snap.Status == store.Up {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap, ok := st.Get("web")
	if !ok || snap.Status != store.Up {
		t.Fatalf("expected Up, got %+v (found=%v)", snap, ok)
	}
	if len(snap.History) != 60 {
		t.Fatalf("expected 60-slot history, got %d", len(snap.History))
	}
	found := false
	for _, v := range snap.History {
		if !math.IsNaN(float64(v)) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected latency sample in history, got all NaN")
	}

	// Kill the server: after 2 consecutive failures the node must go Down.
	srv.Close()
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap, _ := st.Get("web"); snap.Status == store.Down {
			return // success
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap, _ = st.Get("web")
	t.Fatalf("expected Down after threshold, got %+v", snap)
}

func TestSchedulerPausedSkipsChecks(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st := store.New(10)
	cfg := &config.Config{
		Settings: config.Settings{DefaultInterval: config.Duration{Duration: 20 * time.Millisecond}, Timeout: config.Duration{Duration: time.Second}, DegradedMS: 500, FailThreshold: 2, HistoryPoints: 10},
		Nodes:    []config.Node{{ID: "web", Name: "Web", External: epHTTP(srv.URL, 200)}},
	}
	c := New(func() *config.Config { return cfg }, st, 2)
	c.tick = 5 * time.Millisecond
	c.SetPaused("web", true)

	ctx, cancel := context.WithCancel(context.Background())
	go c.Run(ctx)
	time.Sleep(200 * time.Millisecond)
	cancel()

	if hits != 0 {
		t.Fatalf("paused node was checked %d times", hits)
	}
	if snap, ok := st.Get("web"); !ok || snap.Status != store.Paused {
		t.Fatalf("expected Paused status, got %+v ok=%v", snap, ok)
	}
}

func TestLoadSynthetic200(t *testing.T) {
	// Half of the nodes point at a healthy server, half at a dead port.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	dead := freePort(t)

	st := store.New(60)
	nodes := make([]config.Node, 200)
	for i := range nodes {
		target := srv.URL
		if i%2 == 1 {
			target = dead
		}
		nodes[i] = config.Node{
			ID:       fmt.Sprintf("n%03d", i),
			Name:     fmt.Sprintf("Node %d", i),
			External: epHTTP(target, 200),
		}
	}
	cfg := &config.Config{
		Settings: config.Settings{DefaultInterval: config.Duration{Duration: 50 * time.Millisecond}, Timeout: config.Duration{Duration: 300 * time.Millisecond}, DegradedMS: 500, FailThreshold: 3, HistoryPoints: 60},
		Nodes:    nodes,
	}
	c := New(func() *config.Config { return cfg }, st, 20)
	c.tick = 5 * time.Millisecond

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	ctx, cancel := context.WithCancel(context.Background())
	go c.Run(ctx)
	time.Sleep(2 * time.Second)
	cancel()

	done, dropped := c.Stats()
	runtime.GC()
	runtime.ReadMemStats(&after)
	growthMB := float64(after.HeapAlloc-before.HeapAlloc) / (1024 * 1024)
	t.Logf("200 nodes / 2s: checks=%d dropped=%d heap-growth=%.1fMB", done, dropped, growthMB)

	if done < 400 {
		t.Fatalf("expected at least 400 checks in 2s, got %d", done)
	}
	// The 50 MB budget from the spec applies to production builds;
	// -race instruments allocations heavily, so allow more here.
	budget := 50.0
	if underRace {
		budget = 250.0
	}
	if growthMB > budget {
		t.Fatalf("heap growth %.1fMB exceeds %.0fMB budget", growthMB, budget)
	}
}

func TestSchedulerExtraProviderNodes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	defer ln.Close()

	st := store.New(60)
	cfg := &config.Config{
		Root:     config.Root{ID: "root", Name: "r"},
		Settings: config.Settings{DefaultInterval: config.Duration{Duration: 30 * time.Millisecond}, Timeout: config.Duration{Duration: time.Second}, DegradedMS: 500, FailThreshold: 1, HistoryPoints: 60},
	}
	c := New(func() *config.Config { return cfg }, st, 4)
	c.tick = 5 * time.Millisecond
	c.SetExtraProvider(func() []config.Node {
		return []config.Node{{
			ID: "vm-discovered", Name: "VM", Parent: "group:xo",
			Internal: &config.Endpoint{
				Address: ln.Addr().String(),
				Check:   config.Check{Type: "tcp"},
			},
		}}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := st.Get("vm-discovered"); ok && snap.Status == store.Up {
			return // discovered node probed and Up
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap, ok := st.Get("vm-discovered")
	t.Fatalf("expected discovered node Up, got %+v (found=%v)", snap, ok)
}

func TestSchedulerExtraProviderIDCollision(t *testing.T) {
	st := store.New(60)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	cfg := &config.Config{
		Root:     config.Root{ID: "root", Name: "r"},
		Settings: config.Settings{DefaultInterval: config.Duration{Duration: 30 * time.Millisecond}, Timeout: config.Duration{Duration: time.Second}, FailThreshold: 1, HistoryPoints: 60},
		Nodes: []config.Node{{
			ID: "dup", Name: "Manual", Parent: "root",
			External: epHTTP(srv.URL, 200),
		}},
	}
	c := New(func() *config.Config { return cfg }, st, 4)
	c.tick = 5 * time.Millisecond
	// Extra provider tries to shadow the manual node with a dead target.
	c.SetExtraProvider(func() []config.Node {
		return []config.Node{{
			ID: "dup", Name: "Should Be Ignored", Parent: "root",
			Internal: &config.Endpoint{Address: "127.0.0.1:1", Check: config.Check{Type: "tcp"}},
		}}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := st.Get("dup"); ok && snap.Status == store.Up {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("manual node should win over extra provider with same ID")
}

func TestSchedulerAnyOKMultiAddress(t *testing.T) {
	// One live address + one dead extra address: AnyOK must report Up,
	// not Degraded (dual-endpoint rule would yellow it otherwise).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	defer ln.Close()

	st := store.New(60)
	cfg := &config.Config{
		Root:     config.Root{ID: "root", Name: "r"},
		Settings: config.Settings{DefaultInterval: config.Duration{Duration: 30 * time.Millisecond}, Timeout: config.Duration{Duration: 500 * time.Millisecond}, DegradedMS: 500, FailThreshold: 1, HistoryPoints: 60},
	}
	c := New(func() *config.Config { return cfg }, st, 4)
	c.tick = 5 * time.Millisecond
	c.SetExtraProvider(func() []config.Node {
		return []config.Node{{
			ID: "dual-host", Name: "Dual", Parent: "group:xo", AnyOK: true,
			Internal:  &config.Endpoint{Address: ln.Addr().String(), Check: config.Check{Type: "tcp"}},
			ExtraAddr: []string{"127.0.0.1:1"}, // dead port
		}}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := st.Get("dual-host"); ok && snap.Status == store.Up {
			return
		} else if ok && snap.Status == store.Degraded {
			t.Fatal("AnyOK host with one reachable address must be Up, not Degraded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected AnyOK host Up")
}
