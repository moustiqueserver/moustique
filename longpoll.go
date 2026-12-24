package main

import (
	"context"
	"sync/atomic"
	"time"
)

// Long-poll PICKUP: a client that sends wait=N gets its answer as soon as
// something is queued for it, or an empty one after N seconds. Clients that
// don't send wait are answered immediately, exactly as before.

const (
	// Caps keep blocked PICKUPs well below Server.Start's 1000 connection
	// slots so they can never starve POST/GETVAL/SUBSCRIBE. Over the cap a
	// long-poll PICKUP is answered like a normal one.
	maxLongPollWaitersPerBroker = 100
	maxLongPollWaitersTotal     = 300
)

var longPollWaitersTotal atomic.Int64

type pickupWaiter struct {
	ch chan struct{} // buffered(1): signals never block the publisher
}

type longPollStats struct {
	requests     int64 // calls that actually waited
	woken        int64 // ended because something was queued
	timeouts     int64
	superseded   int64 // ended by a newer PICKUP from the same client
	aborted      int64 // server stop or client closed the connection
	capFallbacks int64 // answered immediately because the caps were reached
	writeErrors  int64 // answer after a wait could not be written
	lostMessages int64 // messages in those unwritable answers
}

// signalWaiterLocked wakes clientName's long-poll PICKUP, if any. Caller holds b.mu.
func (b *Broker) signalWaiterLocked(clientName string) {
	if w := b.waiters[clientName]; w != nil {
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
}

// signalAllWaitersLocked wakes every long-poll PICKUP (system messages go to all clients).
func (b *Broker) signalAllWaitersLocked() {
	for name := range b.waiters {
		b.signalWaiterLocked(name)
	}
}

// supersedeWaiterLocked ends clientName's long-poll PICKUP without letting it
// touch the queue: the newer call is the one that delivers.
func (b *Broker) supersedeWaiterLocked(clientName string) {
	if w := b.waiters[clientName]; w != nil {
		delete(b.waiters, clientName)
		b.lp.superseded++
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
}

// hasPendingLocked reports, without changing any queue or cursor, whether a
// PICKUP by client would return something.
func (b *Broker) hasPendingLocked(clientName string, client *Client) bool {
	for _, msgs := range b.messageQueue[clientName] {
		if len(msgs) > 0 {
			return true
		}
	}
	for _, msgs := range b.systemMessageQueue {
		for _, m := range msgs {
			if m.seq > client.systemCursor {
				return true
			}
		}
	}
	return false
}

func (b *Broker) reserveWaiterLocked() bool {
	if b.lpActive >= b.lpMaxWaiters {
		return false
	}
	if longPollWaitersTotal.Add(1) > maxLongPollWaitersTotal {
		longPollWaitersTotal.Add(-1)
		return false
	}
	b.lpActive++
	return true
}

func (b *Broker) releaseWaiterLocked() {
	b.lpActive--
	longPollWaitersTotal.Add(-1)
}

// PickupWait is Pickup that, when nothing is queued for a known client, waits
// up to wait for a message first. done is closed by the caller when the
// client is known to be gone; ctx is the server's lifetime. The duration
// returned is the time spent waiting, which is not serve time.
func (b *Broker) PickupWait(ctx context.Context, done <-chan struct{}, clientName, ip string, wait time.Duration) (map[string][]*Message, time.Duration) {
	if wait <= 0 {
		r, _ := b.Pickup(clientName, ip)
		return r, 0
	}

	b.mu.Lock()
	b.countPickupLocked()
	b.supersedeWaiterLocked(clientName)
	// A caller already known to be gone must not consume anything.
	if abortedNow(ctx, done) {
		b.lp.aborted++
		b.mu.Unlock()
		return map[string][]*Message{}, 0
	}
	client, known := b.clients[clientName]
	// Unknown clients take the normal path so a kicked one still gets its
	// one-shot resubscribe instead of waiting on a queue that doesn't exist.
	if !known || b.hasPendingLocked(clientName, client) {
		r := b.takeLocked(clientName, ip)
		b.mu.Unlock()
		return r, 0
	}
	if !b.reserveWaiterLocked() {
		b.lp.capFallbacks++
		r := b.takeLocked(clientName, ip)
		b.mu.Unlock()
		return r, 0
	}
	w := &pickupWaiter{ch: make(chan struct{}, 1)}
	b.waiters[clientName] = w
	b.lp.requests++
	now := time.Now().Unix()
	client.LatestPickup = now
	client.LatestPickupNiceDatetime = formatNiceDateTime(now)
	client.IP = ip
	b.mu.Unlock()

	start := time.Now()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	aborted := false
	select {
	case <-w.ch:
	case <-timer.C:
	case <-ctx.Done():
		aborted = true
	case <-done:
		aborted = true
	}
	waited := time.Since(start)

	b.mu.Lock()
	defer b.mu.Unlock()
	b.releaseWaiterLocked()
	if b.waiters[clientName] != w {
		return map[string][]*Message{}, waited // superseded: the successor delivers
	}
	delete(b.waiters, clientName)
	// select picks at random among ready cases, and the client may hang up
	// while this call waited for b.mu: re-check just before taking.
	if aborted || abortedNow(ctx, done) {
		b.lp.aborted++
		return map[string][]*Message{}, waited
	}
	r := b.takeLocked(clientName, ip)
	if len(r) > 0 {
		b.lp.woken++
	} else {
		b.lp.timeouts++
	}
	return r, waited
}

// abortedNow reports, without blocking, whether ctx or done has ended the call.
func abortedNow(ctx context.Context, done <-chan struct{}) bool {
	select {
	case <-ctx.Done():
		return true
	case <-done:
		return true
	default:
		return false
	}
}

// RecordLongPollWriteError counts a long-poll answer with messages that could
// not be written; its messages are gone (there is no redelivery yet).
func (b *Broker) RecordLongPollWriteError(clientName string, lost int) {
	b.mu.Lock()
	b.lp.writeErrors++
	b.lp.lostMessages += int64(lost)
	b.mu.Unlock()
	b.logger.Printf("Long-poll answer to %s could not be written, %d message(s) lost", clientName, lost)
	b.LogUser("Long-poll answer to %s could not be written, %d message(s) lost", clientName, lost)
}

// longPollStatsLocked is the "long_poll" section of STATS. Caller holds b.mu (read).
func (b *Broker) longPollStatsLocked() map[string]interface{} {
	return map[string]interface{}{
		"waiting":        len(b.waiters),
		"requests":       b.lp.requests,
		"woken":          b.lp.woken,
		"timeouts":       b.lp.timeouts,
		"superseded":     b.lp.superseded,
		"aborted":        b.lp.aborted,
		"cap_fallbacks":  b.lp.capFallbacks,
		"write_errors":   b.lp.writeErrors,
		"lost_messages":  b.lp.lostMessages,
		"waiting_server": longPollWaitersTotal.Load(),
	}
}

// countMessages counts the messages in a PICKUP result.
func countMessages(r map[string][]*Message) int {
	n := 0
	for _, msgs := range r {
		n += len(msgs)
	}
	return n
}
