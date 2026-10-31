package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNeverBanList_StaticNetworks(t *testing.T) {
	n := newNeverBanList([]string{
		"127.0.0.1/8",
		"192.168.1.0/24",
		"195.67.22.0/24",
		"10.7.0.0/24",
		"178.174.128.24/32",
	}, "", 0)

	exempt := []string{"127.0.0.1", "192.168.1.158", "192.168.1.163", "195.67.22.5", "10.7.0.4", "178.174.128.24"}
	for _, ip := range exempt {
		if !n.contains(ip) {
			t.Errorf("expected %s to be exempt", ip)
		}
	}

	notExempt := []string{"8.8.8.8", "192.168.2.1", "1.2.3.4", ""}
	for _, ip := range notExempt {
		if n.contains(ip) {
			t.Errorf("expected %s not to be exempt", ip)
		}
	}
}

func TestNeverBanList_BareIPTreatedAsSingleHost(t *testing.T) {
	n := newNeverBanList([]string{"178.174.128.24"}, "", 0)
	if !n.contains("178.174.128.24") {
		t.Error("expected exact match to be exempt")
	}
	if n.contains("178.174.128.25") {
		t.Error("a bare IP entry must not widen to its /24 — only the exact host is exempt")
	}
}

func TestNeverBanList_InvalidEntriesAreSkippedNotFatal(t *testing.T) {
	n := newNeverBanList([]string{"not-an-ip", "", "192.168.1.0/24"}, "", 0)
	if !n.contains("192.168.1.1") {
		t.Error("a malformed entry must not prevent the valid entries from working")
	}
}

func TestNeverBanList_IPsFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "trusted-ips.txt")
	if err := os.WriteFile(path, []byte("94.191.153.16\n203.0.113.9\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	n := newNeverBanList(nil, path, 0)
	if !n.contains("94.191.153.16") {
		t.Error("expected IP from the file to be exempt")
	}
	if n.contains("203.0.113.10") {
		t.Error("expected an IP not in the file to not be exempt")
	}
}

func TestNeverBanList_IPsFileReflectsLiveEdits(t *testing.T) {
	// NODE_IP_TRACKER rewrites this file whenever a node's external IP
	// changes, and the broker keeps running the whole time — so the file
	// must be re-read on every check, not cached at construction.
	dir := t.TempDir()
	path := filepath.Join(dir, "trusted-ips.txt")
	if err := os.WriteFile(path, []byte("94.191.153.16\n"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	n := newNeverBanList(nil, path, 0)
	if n.contains("203.0.113.9") {
		t.Fatal("unexpected exemption before the file changed")
	}

	if err := os.WriteFile(path, []byte("203.0.113.9\n"), 0644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if !n.contains("203.0.113.9") {
		t.Error("expected the updated file content to be picked up without reconstructing neverBanList")
	}
}

func TestNeverBanList_MissingFileIsSafeNoop(t *testing.T) {
	n := newNeverBanList([]string{"192.168.1.0/24"}, "/nonexistent/path/trusted-ips.txt", 0)
	if !n.contains("192.168.1.1") {
		t.Error("a missing ips file must not break the static network checks")
	}
	if n.contains("8.8.8.8") {
		t.Error("a missing ips file must not exempt everything")
	}
}

func TestNeverBanList_NilReceiverIsSafeNoop(t *testing.T) {
	var n *neverBanList
	if n.contains("192.168.1.1") {
		t.Error("a nil neverBanList must exempt nothing, i.e. ban as before this feature existed")
	}
	n.MarkAuthenticated("192.168.1.1") // must not panic
}

func TestNeverBanList_MarkAuthenticatedExemptsIP(t *testing.T) {
	n := newNeverBanList(nil, "", time.Hour)
	if n.contains("203.0.113.50") {
		t.Fatal("unexpected exemption before any authentication")
	}
	n.MarkAuthenticated("203.0.113.50")
	if !n.contains("203.0.113.50") {
		t.Error("expected IP to be exempt immediately after MarkAuthenticated")
	}
	// A different IP must stay unaffected.
	if n.contains("203.0.113.51") {
		t.Error("MarkAuthenticated must not exempt unrelated IPs")
	}
}

func TestNeverBanList_AuthExemptionExpiresAfterTTL(t *testing.T) {
	n := newNeverBanList(nil, "", 10*time.Millisecond)
	n.MarkAuthenticated("203.0.113.60")
	if !n.contains("203.0.113.60") {
		t.Fatal("expected IP to be exempt right after auth")
	}
	time.Sleep(20 * time.Millisecond)
	if n.contains("203.0.113.60") {
		t.Error("expected the auth-based exemption to have expired after the TTL")
	}
}

func TestNeverBanList_ZeroOrNegativeTTLDisablesAuthExemption(t *testing.T) {
	n := newNeverBanList(nil, "", 0)
	n.MarkAuthenticated("203.0.113.70")
	if n.contains("203.0.113.70") {
		t.Error("TTL <= 0 must disable the dynamic auth exemption entirely")
	}

	n2 := newNeverBanList(nil, "", -time.Hour)
	n2.MarkAuthenticated("203.0.113.71")
	if n2.contains("203.0.113.71") {
		t.Error("a negative TTL must disable the dynamic auth exemption entirely")
	}
}

func TestNeverBanList_MarkAuthenticatedIgnoresInvalidIP(t *testing.T) {
	n := newNeverBanList(nil, "", time.Hour)
	n.MarkAuthenticated("not-an-ip")
	n.MarkAuthenticated("")
	if n.contains("not-an-ip") {
		t.Error("an invalid IP string must never be recorded as exempt")
	}
}
