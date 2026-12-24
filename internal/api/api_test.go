package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"svcmap/internal/auth"
	"svcmap/internal/config"
	"svcmap/internal/db"
	"svcmap/internal/store"
)

const testToken = "test-admin-token-0123456789"

type testEnv struct {
	app    *App
	srv    *httptest.Server
	client *http.Client
	st     *store.Store
	token  string // raw admin token for login
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	cfg := &config.Config{
		Root:     config.Root{ID: "root", Name: "SXIII's Services"},
		Settings: config.Settings{DefaultInterval: config.Duration{Duration: time.Minute}, Timeout: config.Duration{Duration: 5 * time.Second}, DegradedMS: 500, FailThreshold: 3, HistoryPoints: 60},
		Nodes: []config.Node{
			{
				ID: "gitea", Name: "Gitea", Parent: "root", Group: "dev", Public: true,
				External: &config.Endpoint{URL: "https://git.example.com", Check: config.Check{Type: "http"}},
				Internal: &config.Endpoint{Address: "10.0.10.15:3000", Check: config.Check{Type: "tcp"}},
				Tags:     []string{"secret-tag"},
			},
			{
				ID: "router", Name: "Router", Parent: "root",
				Internal: &config.Endpoint{Address: "10.0.10.1:80", Check: config.Check{Type: "tcp"}},
				Tags:     []string{"infra"},
			},
			{
				ID: "app", Name: "Internal App", Parent: "router",
				External: &config.Endpoint{URL: "https://app.example.net", Check: config.Check{Type: "http"}},
			},
		},
	}
	st := store.New(60)
	st.Update("gitea", 1, 12, time.Now())

	d, err := db.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	raw, hash := auth.NewTokenFromSeed(testToken)
	tokens, err := auth.NewTokens(hash)
	if err != nil {
		t.Fatal(err)
	}

	a := New(Params{
		CfgFn:        func() *config.Config { return cfg },
		Store:        st,
		CookieSecure: true,
		DB:           d,
		Sessions:     auth.NewSessions(d, time.Hour),
		Tokens:       tokens,
	})
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	pubCtx, pubCancel := context.WithCancel(context.Background())
	t.Cleanup(pubCancel)
	go a.RunPublisher(pubCtx)
	return &testEnv{app: a, srv: srv, client: srv.Client(), st: st, token: raw}
}

// login performs the token exchange and returns the session cookie.
func (e *testEnv) login(t *testing.T) *http.Cookie {
	t.Helper()
	resp, err := e.client.Post(e.srv.URL+"/api/v1/session", "application/json",
		strings.NewReader(`{"token":"`+e.token+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("login: status %d", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			return c
		}
	}
	t.Fatal("login: no session cookie")
	return nil
}

var adminRoutes = []struct{ method, path string }{
	{"DELETE", "/api/v1/session"},
	{"GET", "/api/v1/settings"},
	{"PATCH", "/api/v1/settings"},
	{"PATCH", "/api/v1/nodes/gitea"},
	{"POST", "/api/v1/tools/probe"},
	{"GET", "/api/v1/export"},
	{"GET", "/admin.js"},
	{"GET", "/admin.css"},
}

func TestAdminRoutesWithoutSessionAre404Identical(t *testing.T) {
	e := newTestEnv(t)

	// Baseline: a random path 404.
	baseResp, err := e.client.Get(e.srv.URL + "/definitely-not-here")
	if err != nil {
		t.Fatal(err)
	}
	baseBody, _ := io.ReadAll(baseResp.Body)
	baseResp.Body.Close()
	if baseResp.StatusCode != http.StatusNotFound {
		t.Fatalf("baseline status %d", baseResp.StatusCode)
	}

	for _, rt := range adminRoutes {
		req, _ := http.NewRequest(rt.method, e.srv.URL+rt.path, strings.NewReader(`{}`))
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: status %d, want 404", rt.method, rt.path, resp.StatusCode)
		}
		if string(body) != string(baseBody) {
			t.Errorf("%s %s: body differs from random-path 404: %q vs %q", rt.method, rt.path, body, baseBody)
		}
	}
}

func TestInvalidTokenIs404AndRateLimited(t *testing.T) {
	e := newTestEnv(t)
	resp, err := e.client.Post(e.srv.URL+"/api/v1/session", "application/json",
		strings.NewReader(`{"token":"wrong"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("invalid token status %d, want 404", resp.StatusCode)
	}
	if strings.Contains(string(body), "token") || strings.Contains(string(body), "invalid") {
		t.Fatalf("invalid token leaked an error message: %q", body)
	}

	// 5 attempts/min per IP: the 6th must be rejected with 429.
	for i := 0; i < 4; i++ {
		r, _ := http.Post(e.srv.URL+"/api/v1/session", "application/json", strings.NewReader(`{"token":"wrong"}`))
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
	}
	r, err := http.Post(e.srv.URL+"/api/v1/session", "application/json", strings.NewReader(`{"token":"wrong"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, r.Body)
	r.Body.Close()
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate limit: status %d, want 429", r.StatusCode)
	}
}

func TestPublicTopologyHasNoPrivateFields(t *testing.T) {
	e := newTestEnv(t)
	resp, err := e.client.Get(e.srv.URL + "/api/v1/topology")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if got := resp.Header.Get("Vary"); got != "Cookie" {
		t.Errorf("public response Vary = %q, want Cookie", got)
	}
	s := string(body)
	for _, forbidden := range []string{"10.0.10.15", "secret-tag", "infra", "router", "internal_address"} {
		if strings.Contains(s, forbidden) {
			t.Errorf("public topology leaked %q", forbidden)
		}
	}
	if !strings.Contains(s, "gitea") || !strings.Contains(s, "git.example.com") {
		t.Errorf("public topology missing public node: %s", s)
	}
}

func TestAdminSeesEverything(t *testing.T) {
	e := newTestEnv(t)
	cookie := e.login(t)

	req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/topology", nil)
	req.AddCookie(cookie)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if got := resp.Header.Get("Cache-Control"); got != "private, no-store" {
		t.Errorf("admin Cache-Control = %q", got)
	}
	s := string(body)
	for _, want := range []string{"10.0.10.15:3000", "secret-tag", "router", "10.0.10.1:80"} {
		if !strings.Contains(s, want) {
			t.Errorf("admin topology missing %q: %s", want, s)
		}
	}
}

func TestAdminAssetsGated(t *testing.T) {
	e := newTestEnv(t)
	resp, err := e.client.Get(e.srv.URL + "/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("admin.js without session: %d", resp.StatusCode)
	}

	cookie := e.login(t)
	req, _ := http.NewRequest("GET", e.srv.URL+"/admin.js", nil)
	req.AddCookie(cookie)
	resp, err = e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin.js with session: %d", resp.StatusCode)
	}
}

func TestSessionCookieFlags(t *testing.T) {
	e := newTestEnv(t)
	resp, err := e.client.Post(e.srv.URL+"/api/v1/session", "application/json",
		strings.NewReader(`{"token":"`+e.token+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Name != cookieName {
			continue
		}
		if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
			t.Fatalf("bad cookie flags: %+v", c)
		}
		return
	}
	t.Fatal("no cookie")
}

func TestLogoutClosesAdminStream(t *testing.T) {
	e := newTestEnv(t)
	cookie := e.login(t)

	// Open an admin SSE stream in the background.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/api/v1/stream", nil)
	req.AddCookie(cookie)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	reader := bufio.NewReader(resp.Body)
	// Expect the snapshot event.
	line, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "event:") {
		t.Fatalf("expected event line, got %q err=%v", line, err)
	}

	// Wait until the hub registered the client.
	deadline := time.Now().Add(2 * time.Second)
	for e.app.adminHub.Clients() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if e.app.adminHub.Clients() == 0 {
		t.Fatal("admin SSE client never registered")
	}

	// Logout from another connection: the stream must close forcibly.
	req, _ = http.NewRequest("DELETE", e.srv.URL+"/api/v1/session", nil)
	req.AddCookie(cookie)
	logoutResp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout status %d", logoutResp.StatusCode)
	}

	// Reading from the stream must end (server closed it).
	_ = resp.Body.Close()
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 1)
		_, err := reader.Read(buf)
		done <- err
	}()
	select {
	case <-done:
		// Stream closed as expected.
	case <-time.After(3 * time.Second):
		t.Fatal("admin stream was not closed on logout")
	}
}

func TestSettingsPersistAcrossRestart(t *testing.T) {
	d, err := db.Open(t.TempDir() + "/persist.db")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Settings: config.Settings{DefaultInterval: config.Duration{Duration: time.Minute}, Timeout: config.Duration{Duration: 5 * time.Second}, DegradedMS: 500, FailThreshold: 3, HistoryPoints: 60},
	}
	rawTok, hash := auth.NewTokenFromSeed("persist-token")
	persistTokens, _ := auth.NewTokens(hash)
	mk := func() *App {
		return New(Params{
			CfgFn:        func() *config.Config { return cfg },
			Store:        store.New(10),
			CookieSecure: true,
			DB:           d,
			Sessions:     auth.NewSessions(d, time.Hour),
			Tokens:       persistTokens,
		})
	}
	a1 := mk()
	srv1 := httptest.NewServer(a1.Handler())
	req, _ := http.NewRequest("PATCH", srv1.URL+"/api/v1/settings", strings.NewReader(`{"fail_threshold":7}`))
	// Need admin: login first.
	resp, err := srv1.Client().Post(srv1.URL+"/api/v1/session", "application/json", strings.NewReader(`{"token":"`+rawTok+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			cookie = c
		}
	}
	req.AddCookie(cookie)
	resp, err = srv1.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch status %d", resp.StatusCode)
	}
	srv1.Close()

	// "Restart": new app on the same DB.
	a2 := mk()
	srv2 := httptest.NewServer(a2.Handler())
	defer srv2.Close()
	resp, err = srv2.Client().Post(srv2.URL+"/api/v1/session", "application/json", strings.NewReader(`{"token":"`+rawTok+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	cookie = nil
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			cookie = c
		}
	}
	req, _ = http.NewRequest("GET", srv2.URL+"/api/v1/settings", nil)
	req.AddCookie(cookie)
	resp, err = srv2.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if out["fail_threshold"] != float64(7) {
		t.Fatalf("settings did not survive restart: %v", out)
	}
	_ = d.Close()

}

func TestProbeSSRFGuard(t *testing.T) {
	e := newTestEnv(t)
	cookie := e.login(t)

	cases := []struct {
		target  string
		want403 bool
	}{
		{"8.8.8.8:53", true},       // public IP
		{"169.254.169.254", true},  // cloud metadata
		{"127.0.0.1:80", true},     // loopback
		{"10.0.10.15:3000", false}, // RFC1918
		{"git.example.com", false}, // configured domain
		{"evil.example.org", true}, // unknown external host
	}
	for _, tc := range cases {
		req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/tools/probe",
			strings.NewReader(`{"target":"`+tc.target+`","type":"tcp"}`))
		req.AddCookie(cookie)
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got403 := resp.StatusCode == http.StatusForbidden
		if got403 != tc.want403 {
			t.Errorf("probe %q: status %d (403=%v), want403=%v body=%s", tc.target, resp.StatusCode, got403, tc.want403, body)
		}
	}
}

func TestSSEPublicSnapshotAndDelta(t *testing.T) {
	e := newTestEnv(t)
	resp, err := e.client.Get(e.srv.URL + "/api/v1/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type %q", ct)
	}
	reader := bufio.NewReader(resp.Body)

	// First event must be a snapshot with the public topology.
	events := readEvent(t, reader)
	if events.event != "snapshot" {
		t.Fatalf("first event %q, want snapshot", events.event)
	}
	var topo publicTopology
	if err := json.Unmarshal([]byte(events.data), &topo); err != nil {
		t.Fatalf("snapshot data: %v", err)
	}
	if topo.Root.ID != "root" || len(topo.Nodes) != 1 || topo.Nodes[0].ID != "gitea" {
		t.Fatalf("unexpected snapshot: %+v", topo)
	}

	// Trigger a status change; publisher (1s tick) must emit a delta.
	e.st.Update("gitea", 3, -1, time.Now())
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ev := readEventTimeout(t, reader, time.Until(deadline))
		if ev == nil {
			continue
		}
		if ev.event == "delta" {
			var d deltaEvent
			if err := json.Unmarshal([]byte(ev.data), &d); err != nil {
				t.Fatalf("delta data: %v", err)
			}
			code, ok := d.N["gitea"]
			if !ok || code[0] != 3 {
				t.Fatalf("delta missing gitea: %+v", d)
			}
			return
		}
	}
	t.Fatal("no delta event within 4s")
}

type bufReader struct{ r *bufio.Reader }

func newBufReader(rc io.ReadCloser) bufReader {
	return bufReader{r: bufio.NewReader(rc)}
}

type sseEvent struct {
	event string
	data  string
}

func readEvent(t *testing.T, r *bufio.Reader) sseEvent {
	t.Helper()
	ev := readEventTimeout(t, r, 3*time.Second)
	if ev == nil {
		t.Fatal("timed out waiting for SSE event")
	}
	return *ev
}

func readEventTimeout(t *testing.T, r *bufio.Reader, d time.Duration) *sseEvent {
	t.Helper()
	done := make(chan *sseEvent, 1)
	go func() {
		var ev sseEvent
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				done <- nil
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(line, "event: "):
				ev.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				ev.data = strings.TrimPrefix(line, "data: ")
			case line == "" && ev.event != "":
				out := ev
				done <- &out
				ev = sseEvent{}
				return
			}
		}
	}()
	select {
	case ev := <-done:
		return ev
	case <-time.After(d):
		return nil
	}
}
