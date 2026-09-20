package moustique

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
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
