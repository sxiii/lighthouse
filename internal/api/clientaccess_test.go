package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestClientTokenScope verifies a client token never receives anything
// outside its scope — including SSE deltas.
func TestClientTokenScope(t *testing.T) {
	e := newTestEnv(t)
	cookie := e.login(t)

	// Issue a token scoped to "gitea" only.
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/access-tokens",
		strings.NewReader(`{"label":"guest","node_ids":["gitea"],"ttl_hours":1}`))
	req.AddCookie(cookie)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var issued struct {
		Token string   `json:"token"`
		Hash  string   `json:"hash"`
		Scope []string `json:"scope"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&issued); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if issued.Token == "" || issued.Hash == "" {
		t.Fatal("token not issued")
	}
	// Raw token must not be stored: DB keeps the hash only (checked via list).
	req, _ = http.NewRequest("GET", e.srv.URL+"/api/v1/access-tokens", nil)
	req.AddCookie(cookie)
	resp, err = e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	listBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(listBody), issued.Token) {
		t.Fatal("raw token leaked in listing")
	}

	// Scoped topology: only gitea.
	resp, err = e.client.Get(e.srv.URL + "/c/" + issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	topoBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("client topology status %d", resp.StatusCode)
	}
	s := string(topoBody)
	if !strings.Contains(s, "gitea") {
		t.Fatalf("scoped topology missing gitea: %s", s)
	}
	for _, forbidden := range []string{"router", "10.0.10.1", "infra", "app.example.net"} {
		if strings.Contains(s, forbidden) {
			t.Errorf("client token leaked %q: %s", forbidden, s)
		}
	}

	// Ancestor placeholder: scope to "app" (child of private "router").
	req, _ = http.NewRequest("POST", e.srv.URL+"/api/v1/access-tokens",
		strings.NewReader(`{"label":"app","node_ids":["app"]}`))
	req.AddCookie(cookie)
	resp, err = e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var issued2 struct{ Token string }
	_ = json.NewDecoder(resp.Body).Decode(&issued2)
	resp.Body.Close()
	resp, err = e.client.Get(e.srv.URL + "/c/" + issued2.Token)
	if err != nil {
		t.Fatal(err)
	}
	topo2, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	s2 := string(topo2)
	if !strings.Contains(s2, `"router"`) {
		t.Fatalf("ancestor placeholder missing: %s", s2)
	}
	if strings.Contains(s2, "10.0.10.1") {
		t.Fatalf("placeholder leaked internal address: %s", s2)
	}

	// Invalid token: 404.
	resp, err = e.client.Get(e.srv.URL + "/c/bad-token")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("invalid client token status %d", resp.StatusCode)
	}

	// SSE scope filter: in-scope delta arrives, out-of-scope never does.
	resp, err = e.client.Get(e.srv.URL + "/c/" + issued.Token + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	reader := newBufReader(resp.Body)

	ev := readEvent(t, reader.r)
	if ev.event != "snapshot" {
		t.Fatalf("expected snapshot, got %q", ev.event)
	}
	if !strings.Contains(ev.data, "gitea") {
		t.Fatalf("snapshot out of scope: %s", ev.data)
	}

	e.st.Update("router", 3, -1, time.Now()) // out of scope
	e.st.Update("gitea", 1, 5, time.Now())   // in scope

	deadline := time.Now().Add(4 * time.Second)
	sawGitea := false
	for time.Now().Before(deadline) {
		ev := readEventTimeout(t, reader.r, time.Until(deadline))
		if ev == nil {
			continue
		}
		if ev.event != "delta" {
			continue
		}
		if strings.Contains(ev.data, "router") {
			t.Fatalf("SSE delta leaked out-of-scope node: %s", ev.data)
		}
		if strings.Contains(ev.data, "gitea") {
			sawGitea = true
			break
		}
	}
	if !sawGitea {
		t.Fatal("in-scope delta never arrived")
	}
	// Close the stream explicitly so srv.Close in cleanup does not block.
	_ = resp.Body.Close()

	// Revoke: token stops working immediately.
	req, _ = http.NewRequest("DELETE", e.srv.URL+"/api/v1/access-tokens/"+issued.Hash, nil)
	req.AddCookie(cookie)
	resp, err = e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, err = e.client.Get(e.srv.URL + "/c/" + issued.Token)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("revoked token status %d", resp.StatusCode)
	}
}
