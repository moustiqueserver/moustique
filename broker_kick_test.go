package main

import (
	"io"
	"log"
	"testing"
	"time"
)

func TestKickInactiveClients_HonoursConfiguredTimeout(t *testing.T) {
	b := NewBroker(log.New(io.Discard, "", 0), nil, false, "", "", nil)
	b.SetClientInactiveTimeout(15 * time.Minute)

	now := time.Now().Unix()
	b.clients["sleepy-phone"] = &Client{LatestPickup: now - int64((6 * time.Minute).Seconds())}
	b.clients["gone"] = &Client{LatestPickup: now - int64((16 * time.Minute).Seconds())}
	b.subscriptions["/alarm"] = []string{"sleepy-phone", "gone"}

	b.kickInactiveClients()

	if _, ok := b.clients["sleepy-phone"]; !ok {
		t.Error("client idle 6m was kicked despite a 15m timeout")
	}
	if _, ok := b.clients["gone"]; ok {
		t.Error("client idle 16m was not kicked")
	}
	if subs := b.subscriptions["/alarm"]; len(subs) != 1 || subs[0] != "sleepy-phone" {
		t.Errorf("subscriptions = %v, want [sleepy-phone]", subs)
	}
}

func TestPickup_KickedClientGetsOneShotResubscribe(t *testing.T) {
	b := NewBroker(log.New(io.Discard, "", 0), nil, false, "", "", nil)
	b.clients["phone"] = &Client{LatestPickup: time.Now().Unix() - int64((20 * time.Minute).Seconds())}
	b.kickInactiveClients()

	first, _ := b.Pickup("phone", "1.2.3.4")
	if _, ok := first[resubscribeTopic]; !ok {
		t.Fatal("first PICKUP after kick should carry resubscribe")
	}
	second, _ := b.Pickup("phone", "1.2.3.4")
	if _, ok := second[resubscribeTopic]; ok {
		t.Error("resubscribe must be one-shot, got it again on the next PICKUP")
	}
	other, _ := b.Pickup("never-registered", "1.2.3.4")
	if _, ok := other[resubscribeTopic]; ok {
		t.Error("unknown clients that were never kicked must not get resubscribe")
	}
}
