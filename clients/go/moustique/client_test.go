package moustique

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestClient_Delete verifies the request shape (path, encoded topic param)
// and the response decoding (ROT13+Base64-encoded JSON body, same as
// GetVal's response) against a fake server standing in for handleDeleteVal.
func TestClient_Delete(t *testing.T) {
	var gotPath string
	var gotTopic string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path

		if err := r.ParseForm(); err != nil {
			t.Fatalf("server: parse form: %v", err)
		}
		gotTopic = Dec(r.FormValue("topic"))

		body, err := json.Marshal(map[string]int{"deleted": 3})
		if err != nil {
			t.Fatalf("server: marshal response: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(Enc(string(body))))
	}))
	defer server.Close()

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	c := New(u.Hostname(), u.Port(), "TestClient")

	deleted, err := c.Delete("/mushroom/problem/JOB_FOO")
	if err != nil {
		t.Fatalf("Delete returned error: %v", err)
	}
	if deleted != 3 {
		t.Errorf("deleted = %d, want 3", deleted)
	}
	if gotPath != "/DELETE" {
		t.Errorf("request path = %q, want /DELETE", gotPath)
	}
	if gotTopic != "/mushroom/problem/JOB_FOO" {
		t.Errorf("server received topic = %q, want /mushroom/problem/JOB_FOO", gotTopic)
	}
}

// TestClient_Delete_NonOKStatus checks that a non-200 response surfaces as
// an error rather than being silently treated as "0 deleted".
func TestClient_Delete_NonOKStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer server.Close()

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	c := New(u.Hostname(), u.Port(), "TestClient")

	if _, err := c.Delete("/mushroom/problem/JOB_FOO"); err == nil {
		t.Fatal("expected an error for a 500 response, got nil")
	}
}

// TestClient_GetValsByRegex verifies the request shape (encoded pattern
// param) and that a map response keyed by topic — each value shaped like
// GetVal's response — decodes correctly.
func TestClient_GetValsByRegex(t *testing.T) {
	var gotPattern string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("server: parse form: %v", err)
		}
		gotPattern = Dec(r.FormValue("topic"))

		raw := map[string]valResponse{
			"/mushroom/problem/JOB_FOO/state": {
				Topic: "/mushroom/problem/JOB_FOO/state", Message: "0", UpdatedTime: 1700000000,
			},
			"/mushroom/problem/JOB_BAR/state": {
				Topic: "/mushroom/problem/JOB_BAR/state", Message: "1", UpdatedTime: 1700000500,
			},
		}
		body, err := json.Marshal(raw)
		if err != nil {
			t.Fatalf("server: marshal response: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(Enc(string(body))))
	}))
	defer server.Close()

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	c := New(u.Hostname(), u.Port(), "TestClient")

	pattern := `^/mushroom/problem/[A-Z0-9_]+/state$`
	results, err := c.GetValsByRegex(pattern)
	if err != nil {
		t.Fatalf("GetValsByRegex returned error: %v", err)
	}
	if gotPattern != pattern {
		t.Errorf("server received pattern = %q, want %q", gotPattern, pattern)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2: %+v", len(results), results)
	}
	foo, ok := results["/mushroom/problem/JOB_FOO/state"]
	if !ok {
		t.Fatalf("missing JOB_FOO entry, got %+v", results)
	}
	if foo.Message != "0" || foo.UpdatedTime != 1700000000 {
		t.Errorf("JOB_FOO entry = %+v, want message=0 updated_time=1700000000", foo)
	}
}

// TestClient_PickupWait: the wait param reaches the server, a wait longer
// than HTTPClient.Timeout doesn't time out, a server-requested resubscribe
// runs in the background instead of blocking the call, and errors surface.
func TestClient_PickupWait(t *testing.T) {
	subscribeStarted := make(chan struct{}, 10)
	releaseSubscribe := make(chan struct{})
	var gotWait string
	var pickups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch r.URL.Path {
		case "/SUBSCRIBE":
			subscribeStarted <- struct{}{}
			<-releaseSubscribe
		case "/PICKUP":
			gotWait = Dec(r.FormValue("wait"))
			if pickups.Add(1) == 1 {
				time.Sleep(300 * time.Millisecond) // longer than the client's base timeout
			}
			body, _ := json.Marshal(map[string][]message{
				"/t":                         {{Topic: "/t", Message: "hi", From: "x"}},
				"/server/action/resubscribe": {{Topic: "/server/action/resubscribe"}},
			})
			w.Write([]byte(Enc(string(body))))
		}
	}))
	defer server.Close()
	defer close(releaseSubscribe)

	u, _ := url.Parse(server.URL)
	c := New(u.Hostname(), u.Port(), "TestClient")
	c.HTTPClient.Timeout = 200 * time.Millisecond // also bounds the blocked resubscribe
	c.mu.Lock()
	var got []string
	c.callbacks["/t"] = []func(topic, message, from string){func(_, m, _ string) { got = append(got, m) }}
	c.mu.Unlock()

	n, err := c.PickupWait(context.Background(), time.Second)
	if err != nil {
		t.Fatalf("PickupWait: %v", err)
	}
	if n != 1 || len(got) != 1 || got[0] != "hi" {
		t.Errorf("n=%d got=%v, want one message delivered", n, got)
	}
	if gotWait != "1" {
		t.Errorf("server got wait=%q, want 1", gotWait)
	}
	select {
	case <-subscribeStarted: // resubscribe is running, PickupWait already returned
	case <-time.After(time.Second):
		t.Fatal("resubscribe was not started")
	}
	// A second resubscribe request while one is running must not start another.
	c.PickupWait(context.Background(), time.Second)
	select {
	case <-subscribeStarted:
		t.Error("a second resubscribe started while the first was still running")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestClient_PickupWait_Errors(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"status": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		"body":   func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(Enc("not json"))) },
		"empty":  func(w http.ResponseWriter, r *http.Request) {},
	} {
		server := httptest.NewServer(h)
		u, _ := url.Parse(server.URL)
		c := New(u.Hostname(), u.Port(), "TestClient")
		if _, err := c.PickupWait(context.Background(), time.Second); err == nil {
			t.Errorf("%s: expected an error", name)
		}
		server.Close()
	}
}

func TestClient_Stats(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/STATS" {
			t.Errorf("path = %s, want /STATS", r.URL.Path)
		}
		w.Write([]byte(Enc(`{"long_poll":{"write_errors":2}}`)))
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	stats, err := New(u.Hostname(), u.Port(), "TestClient").Stats()
	if err != nil {
		t.Fatal(err)
	}
	if lp, _ := stats["long_poll"].(map[string]interface{}); lp["write_errors"] != 2.0 {
		t.Errorf("stats = %v", stats)
	}
}

func TestClient_PickupWait_CallbackMaySubscribe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/PICKUP" {
			body, _ := json.Marshal(map[string][]message{"/t": {
				{Topic: "/t", Message: "1"}, {Topic: "/t", Message: "2"}, {Topic: "/t", Message: "3"},
			}})
			w.Write([]byte(Enc(string(body))))
		}
	}))
	defer server.Close()

	u, _ := url.Parse(server.URL)
	c := New(u.Hostname(), u.Port(), "TestClient")
	var got []string
	c.mu.Lock()
	c.callbacks["/t"] = []func(topic, message, from string){func(_, m, _ string) {
		got = append(got, m)
		c.Subscribe("/other", func(_, _, _ string) {}) // takes c.mu
	}}
	c.mu.Unlock()

	done := make(chan struct{})
	go func() {
		c.PickupWait(context.Background(), time.Second)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("PickupWait deadlocked when a callback called Subscribe")
	}
	if strings.Join(got, ",") != "1,2,3" {
		t.Errorf("got %v, want 1,2,3 in order", got)
	}
}

func TestClient_RenewSubscriptions(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	release := make(chan struct{})
	var block atomic.Bool
	var subscribes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/SUBSCRIBE" {
			return
		}
		subscribes.Add(1)
		if block.Load() {
			<-release
		}
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()

	u, _ := url.Parse(server.URL)
	c := New(u.Hostname(), u.Port(), "TestClient")
	calls := 0
	if err := c.Subscribe("/t", func(_, _, _ string) { calls++ }); err == nil {
		t.Fatal("Subscribe should fail")
	}
	if ran, err := c.RenewSubscriptions(); !ran || err == nil {
		t.Fatalf("ran=%v err=%v, want a reported failure", ran, err)
	}
	fail.Store(false)
	if ran, err := c.RenewSubscriptions(); !ran || err != nil {
		t.Fatalf("ran=%v err=%v, want success", ran, err)
	}
	c.mu.Lock()
	n := len(c.callbacks["/t"])
	c.mu.Unlock()
	if n != 1 {
		t.Errorf("%d callbacks after renewals, want 1", n)
	}

	// Only one renewal at a time.
	block.Store(true)
	first := make(chan struct{})
	go func() { c.RenewSubscriptions(); close(first) }()
	for subscribes.Load() < 4 {
		time.Sleep(time.Millisecond)
	}
	if ran, _ := c.RenewSubscriptions(); ran {
		t.Error("a second renewal ran while the first was still running")
	}
	close(release)
	<-first
}
