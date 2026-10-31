package main

import (
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

// neverBanList holds the addresses that must never be handed to
// `fail2ban-client set <jail> banip`, checked at the top of every
// invalid-request handler that can lead to a ban (broker.go's
// RecordInvalidRequest, landing_server.go's recordLandingInvalidRequest).
//
// This exists because "set banip" is fail2ban's manual/admin ban API, and
// it does not consult fail2ban's own ignoreip at all — ignoreip is only
// checked by fail2ban's log-filter failure path and by its startup
// ban-database restore (verified against fail2ban 0.11.2's actions.py:
// addBannedIP -> __checkBan never touches ignoreip). So an application that
// calls "set banip" directly, like this one, has to enforce its own
// never-ban list rather than relying on fail2ban's config to catch it.
//
// Three sources, checked in order: a static CIDR/IP list, an optional file
// of dynamic IPs (e.g. SceneryGo's NODE_IP_TRACKER output), and a
// dynamically-learned set of IPs that have successfully authenticated
// recently (see MarkAuthenticated) — proving you know a real
// username/password is itself a strong signal you're not an attacker, so
// server.go's handleRequest marks the peer exempt right after
// userAuth.ValidateUser succeeds, for any endpoint (SUBSCRIBE, POST,
// PUTVAL, ...), not just SUBSCRIBE specifically.
type neverBanList struct {
	nets []*net.IPNet

	// ipsFile is an optional newline-delimited file of additional exact
	// IPs, re-read fresh on every check. Meant to point at SceneryGo's
	// NODE_IP_TRACKER output (services/nodeiptracker), which tracks each of
	// our other nodes' *current* external IP — so those stay exempted as
	// the IPs change, instead of needing a static entry kept in sync by
	// hand. Re-reading is deliberate over caching: the file is a handful of
	// bytes, and a ban decision is rare enough that a fresh read every time
	// is not a meaningful cost.
	ipsFile string

	// authTTL: how long an IP stays exempt after its last successful
	// authentication. <= 0 disables the dynamic auth-based exemption
	// entirely (MarkAuthenticated becomes a no-op) — only the static
	// nets/ipsFile sources apply then.
	authTTL time.Duration

	authMu   sync.Mutex
	authSeen map[string]time.Time // ip -> time of its last successful auth
}

// newNeverBanList parses networks (CIDR, or a bare IP treated as a single
// host) and pairs them with an optional dynamic IP list file and an
// auth-based exemption TTL. Entries that fail to parse are skipped rather
// than erroring the whole list — a typo in one entry should not silently
// disable the exemption for every other one.
func newNeverBanList(networks []string, ipsFile string, authTTL time.Duration) *neverBanList {
	n := &neverBanList{ipsFile: ipsFile, authTTL: authTTL}
	if authTTL > 0 {
		n.authSeen = make(map[string]time.Time)
	}
	for _, entry := range networks {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if !strings.Contains(entry, "/") {
			if strings.Contains(entry, ":") {
				entry += "/128"
			} else {
				entry += "/32"
			}
		}
		if _, ipNet, err := net.ParseCIDR(entry); err == nil {
			n.nets = append(n.nets, ipNet)
		}
	}
	return n
}

// MarkAuthenticated records ip as having just successfully authenticated
// (a real username/password, not merely a request that happened to be
// well-formed), exempting it from banning for authTTL from now. Refreshed
// on every call, so an actively-used IP stays exempt indefinitely; one that
// goes quiet ages out after authTTL — that matters because the address
// could later be reassigned (DHCP, a mobile carrier's CGNAT, ...) to a
// different, untrusted device, and we don't want that device to inherit a
// permanent exemption. Safe to call on a nil receiver or with an invalid ip.
func (n *neverBanList) MarkAuthenticated(ip string) {
	if n == nil || n.authTTL <= 0 || ip == "" {
		return
	}
	if net.ParseIP(ip) == nil {
		return
	}
	n.authMu.Lock()
	n.authSeen[ip] = time.Now()
	n.authMu.Unlock()
}

// contains reports whether ip must never be banned. Safe to call on a nil
// receiver (never-ban list not configured) — returns false, i.e. "ban as
// normal", matching every existing caller's behavior before this existed.
func (n *neverBanList) contains(ip string) bool {
	if n == nil {
		return false
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	for _, ipNet := range n.nets {
		if ipNet.Contains(parsed) {
			return true
		}
	}
	if n.authTTL > 0 {
		n.authMu.Lock()
		seenAt, ok := n.authSeen[ip]
		if ok {
			if time.Since(seenAt) < n.authTTL {
				n.authMu.Unlock()
				return true
			}
			// Expired — self-clean here rather than running a separate
			// sweep goroutine; ban decisions are rare enough that this
			// keeps the map bounded without adding a background loop.
			delete(n.authSeen, ip)
		}
		n.authMu.Unlock()
	}
	if n.ipsFile == "" {
		return false
	}
	data, err := os.ReadFile(n.ipsFile)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == ip {
			return true
		}
	}
	return false
}
