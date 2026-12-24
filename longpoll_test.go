package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestBroker() *Broker {
	return NewBroker(log.New(io.Discard, "", 0), nil, false, "", "", nil)
}

// waitForWaiter blocks until client has a registered long-poll waiter.
func waitForWaiter(t *testing.T, b *Broker, client string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.RLock()
		_, ok := b.waiters[client]
		b.mu.RUnlock()
		if ok {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no waiter registered for %s", client)
}

type pickupResult struct {
	msgs   map[string][]*Message
	waited time.Duration
}

func startPickupWait(b *Broker, ctx context.Context, done <-chan struct{}, client string, wait time.Duration) <-chan pickupResult {
	out := make(chan pickupResult, 1)
	go func() {
		m, w := b.PickupWait(ctx, done, client, "1.2.3.4", wait)
		out <- pickupResult{m, w}
	}()
	return out
}

func TestPickupWait_ZeroWaitAnswersAtOnce(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	start := time.Now()
	m, waited := b.PickupWait(context.Background(), nil, "c", "1.2.3.4", 0)
	if len(m) != 0 || waited != 0 || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("wait=0 must answer immediately, got %v after %v", m, time.Since(start))
	}
}

func TestPickupWait_QueuedMessageAnswersAtOnce(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	b.PublishEvent("/t", "hello")
	m, waited := b.PickupWait(context.Background(), nil, "c", "1.2.3.4", 5*time.Second)
	if len(m["/t"]) != 1 || waited != 0 {
		t.Fatalf("got %v waited %v, want the queued message at once", m, waited)
	}
}

func TestPickupWait_PublishDuringWaitWakes(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	res := startPickupWait(b, context.Background(), nil, "c", 5*time.Second)
	waitForWaiter(t, b, "c")
	b.PublishEvent("/t", "hello")
	select {
	case r := <-res:
		if len(r.msgs["/t"]) != 1 {
			t.Fatalf("got %v, want the published message", r.msgs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("publish did not wake the waiter")
	}
	if b.lp.woken != 1 {
		t.Errorf("woken = %d, want 1", b.lp.woken)
	}
}

func TestPickupWait_SystemMessageWakes(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	res := startPickupWait(b, context.Background(), nil, "c", 5*time.Second)
	waitForWaiter(t, b, "c")
	b.PublishSystemMessage(resubscribeTopic, "now")
	select {
	case r := <-res:
		if len(r.msgs[resubscribeTopic]) != 1 {
			t.Fatalf("got %v, want the system message", r.msgs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("system message did not wake the waiter")
	}
}

// The old second-resolution comparison dropped a system message published in
// the same second as the client's previous PICKUP.
func TestPickup_SystemMessageInSameSecondIsDelivered(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	b.Pickup("c", "1.2.3.4")
	b.PublishSystemMessage(resubscribeTopic, "now")
	m, _ := b.Pickup("c", "1.2.3.4")
	if len(m[resubscribeTopic]) != 1 {
		t.Fatalf("got %v, want the system message", m)
	}
	m, _ = b.Pickup("c", "1.2.3.4")
	if len(m) != 0 {
		t.Fatalf("system message delivered twice: %v", m)
	}
}

func TestPickupWait_TimeoutThenLaterPublishStaysQueued(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	m, waited := b.PickupWait(context.Background(), nil, "c", "1.2.3.4", 50*time.Millisecond)
	if len(m) != 0 || waited < 50*time.Millisecond {
		t.Fatalf("got %v after %v, want empty after the full wait", m, waited)
	}
	b.PublishEvent("/t", "late")
	m, _ = b.Pickup("c", "1.2.3.4")
	if len(m["/t"]) != 1 {
		t.Fatalf("message published after the timeout was lost: %v", m)
	}
	if b.lp.timeouts != 1 {
		t.Errorf("timeouts = %d, want 1", b.lp.timeouts)
	}
}

func TestPickupWait_SupersededByNormalPickup(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	res := startPickupWait(b, context.Background(), nil, "c", 5*time.Second)
	waitForWaiter(t, b, "c")

	b.PublishEvent("/t", "x") // wakes the waiter, but the normal PICKUP races it
	m, _ := b.Pickup("c", "1.2.3.4")
	r := <-res
	if got := countMessages(m) + countMessages(r.msgs); got != 1 {
		t.Fatalf("message delivered %d times (pickup %v, waiter %v), want exactly once", got, m, r.msgs)
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(b.waiters) != 0 || b.lpActive != 0 {
		t.Errorf("waiters=%d active=%d, want none left", len(b.waiters), b.lpActive)
	}
}

func TestPickupWait_SupersededWaiterLeavesSuccessorAlone(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	first := startPickupWait(b, context.Background(), nil, "c", 5*time.Second)
	waitForWaiter(t, b, "c")
	b.mu.RLock()
	w1 := b.waiters["c"]
	b.mu.RUnlock()

	second := startPickupWait(b, context.Background(), nil, "c", 5*time.Second)
	r1 := <-first
	if len(r1.msgs) != 0 {
		t.Fatalf("superseded call returned %v, want {}", r1.msgs)
	}
	waitForWaiter(t, b, "c")
	b.mu.RLock()
	w2 := b.waiters["c"]
	b.mu.RUnlock()
	if w2 == w1 {
		t.Fatal("successor's waiter was not registered")
	}

	b.PublishEvent("/t", "x")
	r2 := <-second
	if len(r2.msgs["/t"]) != 1 {
		t.Fatalf("successor got %v, want the message", r2.msgs)
	}
	if b.lp.superseded != 1 {
		t.Errorf("superseded = %d, want 1", b.lp.superseded)
	}
}

func TestPickupWait_UnknownAndKickedClientsAnswerAtOnce(t *testing.T) {
	b := newTestBroker()
	b.clients["phone"] = &Client{LatestPickup: time.Now().Unix() - int64((20 * time.Minute).Seconds())}
	b.kickInactiveClients()

	start := time.Now()
	m, _ := b.PickupWait(context.Background(), nil, "phone", "1.2.3.4", 5*time.Second)
	if _, ok := m[resubscribeTopic]; !ok {
		t.Fatalf("kicked client got %v, want the one-shot resubscribe", m)
	}
	b.PickupWait(context.Background(), nil, "never-seen", "1.2.3.4", 5*time.Second)
	if time.Since(start) > time.Second {
		t.Fatal("unknown clients must not wait")
	}
}

func TestKickInactiveClients_SkipsWaitingClient(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	ctx, cancel := context.WithCancel(context.Background())
	res := startPickupWait(b, ctx, nil, "c", 5*time.Second)
	waitForWaiter(t, b, "c")

	b.mu.Lock()
	b.clients["c"].LatestPickup = time.Now().Unix() - int64((time.Hour).Seconds())
	b.mu.Unlock()
	b.kickInactiveClients()

	b.mu.RLock()
	_, ok := b.clients["c"]
	b.mu.RUnlock()
	if !ok {
		t.Error("client was kicked while waiting in a long-poll PICKUP")
	}
	cancel()
	<-res
}

func TestPickupWait_AbortLeavesQueueAndCleansUp(t *testing.T) {
	for _, tc := range []string{"ctx", "done"} {
		t.Run(tc, func(t *testing.T) {
			b := newTestBroker()
			b.Subscribe("/t", "c", "1.2.3.4")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			res := startPickupWait(b, ctx, done, "c", 5*time.Second)
			waitForWaiter(t, b, "c")
			if tc == "ctx" {
				cancel()
			} else {
				close(done)
			}
			r := <-res
			if len(r.msgs) != 0 {
				t.Fatalf("aborted call returned %v", r.msgs)
			}
			b.mu.RLock()
			if len(b.waiters) != 0 || b.lpActive != 0 || b.lp.aborted != 1 {
				t.Errorf("waiters=%d active=%d aborted=%d", len(b.waiters), b.lpActive, b.lp.aborted)
			}
			b.mu.RUnlock()
		})
	}
}

func TestPickupWait_CapFallsBackToNormalPickup(t *testing.T) {
	b := newTestBroker()
	b.lpMaxWaiters = 1
	b.Subscribe("/t", "a", "1.2.3.4")
	b.Subscribe("/t", "b", "1.2.3.4")
	ctx, cancel := context.WithCancel(context.Background())
	res := startPickupWait(b, ctx, nil, "a", 5*time.Second)
	waitForWaiter(t, b, "a")

	start := time.Now()
	b.PickupWait(context.Background(), nil, "b", "1.2.3.4", 5*time.Second)
	if time.Since(start) > time.Second || b.lp.capFallbacks != 1 {
		t.Fatalf("over the cap must answer at once (fallbacks=%d)", b.lp.capFallbacks)
	}
	cancel()
	<-res
	if n := longPollWaitersTotal.Load(); n != 0 {
		t.Errorf("global waiter count leaked: %d", n)
	}
}

// Concurrent publishers, competing long-poll and normal PICKUPs for one
// client: every message must end up in exactly one answer. Run with -race.
func TestPickupWait_ConcurrentEveryMessageExactlyOnce(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	const n = 2000

	var mu sync.Mutex
	seen := make(map[string]int)
	collect := func(m map[string][]*Message) {
		mu.Lock()
		for _, msg := range m["/t"] {
			seen[msg.Message]++
		}
		mu.Unlock()
	}

	stop := make(chan struct{})
	var consumers sync.WaitGroup
	for i := 0; i < 3; i++ {
		consumers.Add(1)
		go func(i int) {
			defer consumers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if i == 2 {
					m, _ := b.Pickup("c", "1.2.3.4")
					collect(m)
					time.Sleep(time.Millisecond)
				} else {
					m, _ := b.PickupWait(context.Background(), nil, "c", "1.2.3.4", 20*time.Millisecond)
					collect(m)
				}
			}
		}(i)
	}

	var publishers sync.WaitGroup
	for p := 0; p < 4; p++ {
		publishers.Add(1)
		go func(p int) {
			defer publishers.Done()
			for i := p; i < n; i += 4 {
				b.PublishEvent("/t", fmt.Sprint(i))
				if i%50 == 0 {
					b.PublishSystemMessage("/server/action/noop", "x")
				}
			}
		}(p)
	}
	publishers.Wait()
	close(stop)
	consumers.Wait()
	m, _ := b.Pickup("c", "1.2.3.4")
	collect(m)

	for i := 0; i < n; i++ {
		if c := seen[fmt.Sprint(i)]; c != 1 {
			t.Fatalf("message %d delivered %d times", i, c)
		}
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(b.waiters) != 0 || b.lpActive != 0 || longPollWaitersTotal.Load() != 0 {
		t.Errorf("leaked waiters: map=%d active=%d total=%d", len(b.waiters), b.lpActive, longPollWaitersTotal.Load())
	}
}

// Over real TCP: the long-poll must outlive the connection's normal deadline,
// a parallel normal client keeps being served, and a hang-up aborts the wait
// without emptying the queue.
func TestHandlePickup_LongPollOverTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	s := &Server{timeout: 200 * time.Millisecond, logger: log.New(io.Discard, "", 0), longPollMaxWait: 3 * time.Second}
	b := newTestBroker()
	b.Subscribe("/t", "lp", "1.2.3.4")
	b.Subscribe("/t", "normal", "1.2.3.4")

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(s.timeout))
				var params map[string]string
				if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&params); err != nil {
					return
				}
				s.handlePickup(conn, params, "1.2.3.4", b)
			}(conn)
		}
	}()

	pickup := func(params string) (net.Conn, <-chan map[string][]*Message) {
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn.Write([]byte(params))
		out := make(chan map[string][]*Message, 1)
		go func() {
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				out <- nil
				return
			}
			body, _ := io.ReadAll(resp.Body)
			var m map[string][]*Message
			json.Unmarshal([]byte(decodeROT13Base64(string(body))), &m)
			out <- m
		}()
		return conn, out
	}

	conn, res := pickup(`{"client":"lp","wait":"2"}`)
	defer conn.Close()
	waitForWaiter(t, b, "lp")

	// A normal client is answered immediately meanwhile.
	nc, nres := pickup(`{"client":"normal"}`)
	select {
	case m := <-nres:
		if m == nil {
			t.Fatal("normal PICKUP failed during a long-poll")
		}
	case <-time.After(time.Second):
		t.Fatal("normal PICKUP blocked by a long-poll")
	}
	nc.Close()

	time.Sleep(2 * s.timeout) // past the connection's normal deadline
	b.PublishEvent("/t", "hello")
	select {
	case m := <-res:
		if len(m["/t"]) != 1 {
			t.Fatalf("long-poll got %v, want the message", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("long-poll answer never arrived")
	}

	// Hang-up during the wait: abort, queue untouched.
	conn2, _ := pickup(`{"client":"lp","wait":"3"}`)
	waitForWaiter(t, b, "lp")
	conn2.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.RLock()
		aborted := b.lp.aborted
		b.mu.RUnlock()
		if aborted == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("client hang-up did not abort the wait")
		}
		time.Sleep(5 * time.Millisecond)
	}
	b.PublishEvent("/t", "after")
	if m, _ := b.Pickup("lp", "1.2.3.4"); len(m["/t"]) != 1 {
		t.Fatalf("queue after hang-up = %v, want the later message", m)
	}
}

func TestHandlePickup_WaitParameter(t *testing.T) {
	run := func(maxWait time.Duration, wait string) (string, time.Duration) {
		s := &Server{logger: log.New(io.Discard, "", 0), longPollMaxWait: maxWait}
		b := newTestBroker()
		b.Subscribe("/t", "c", "1.2.3.4")
		srv, cli := net.Pipe()
		defer cli.Close()
		out := make(chan string, 1)
		go func() {
			resp, err := http.ReadResponse(bufio.NewReader(cli), nil)
			if err != nil {
				out <- "error"
				return
			}
			io.Copy(io.Discard, cli) // net.Pipe writes block until read
			out <- resp.Status
		}()
		start := time.Now()
		s.handlePickup(srv, map[string]string{"client": "c", "wait": wait}, "1.2.3.4", b)
		srv.Close()
		return <-out, time.Since(start)
	}

	if st, d := run(0, "25"); st != "200 OK" || d > 500*time.Millisecond {
		t.Errorf("long-poll off: %s after %v, want immediate 200", st, d)
	}
	for _, bad := range []string{"-1", "abc", "1.5", "99999999999999999999"} {
		if st, _ := run(time.Second, bad); st != "400 Bad Request" {
			t.Errorf("wait=%q: %s, want 400", bad, st)
		}
	}
	if st, d := run(time.Second, "3600"); st != "200 OK" || d < time.Second || d > 2*time.Second {
		t.Errorf("wait above the cap: %s after %v, want 200 after ~1s", st, d)
	}
}

// A wake-up and a known hang-up can be ready at the same time (select picks
// at random), or the hang-up can arrive while the call waits for b.mu. Either
// way the queue must be left for the next PICKUP.
func TestPickupWait_AbortRacingWakeLeavesQueue(t *testing.T) {
	for _, tc := range []string{"ctx", "done"} {
		t.Run(tc, func(t *testing.T) {
			for i := 0; i < 50; i++ {
				b := newTestBroker()
				b.Subscribe("/t", "c", "1.2.3.4")
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				res := startPickupWait(b, ctx, done, "c", 5*time.Second)
				waitForWaiter(t, b, "c")

				b.mu.Lock()
				b.deliverLocked("c", "/t", &Message{Topic: "/t", Message: "m", Subscribers: map[string]bool{}})
				if tc == "ctx" {
					cancel()
				} else {
					close(done)
				}
				b.mu.Unlock()

				if r := <-res; len(r.msgs) != 0 {
					t.Fatalf("iteration %d: aborted call took %v", i, r.msgs)
				}
				got, _ := b.Pickup("c", "1.2.3.4")
				if len(got["/t"]) != 1 {
					t.Fatalf("iteration %d: next PICKUP got %v, want the message once", i, got)
				}
				b.mu.RLock()
				if len(b.waiters) != 0 || b.lpActive != 0 {
					t.Errorf("iteration %d: waiters=%d active=%d", i, len(b.waiters), b.lpActive)
				}
				b.mu.RUnlock()
				cancel()
			}
		})
	}
}

func TestPickupWait_AlreadyAbortedTakesNothing(t *testing.T) {
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	b.PublishEvent("/t", "queued")
	b.PublishSystemMessage("/server/action/resubscribe", "resubscribe")
	done := make(chan struct{})
	close(done)

	r, _ := b.PickupWait(context.Background(), done, "c", "1.2.3.4", time.Second)
	if len(r) != 0 {
		t.Fatalf("aborted call took %v", r)
	}
	got, _ := b.Pickup("c", "1.2.3.4")
	if len(got["/t"]) != 1 || len(got["/server/action/resubscribe"]) != 1 {
		t.Fatalf("next PICKUP got %v, want queued and system message", got)
	}
}

func TestPickupWait_AbortedKickedClientKeepsOneShotResubscribe(t *testing.T) {
	b := newTestBroker()
	b.kicked["gone"] = time.Now().Unix()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r, _ := b.PickupWait(ctx, nil, "gone", "1.2.3.4", time.Second); len(r) != 0 {
		t.Fatalf("aborted call took %v", r)
	}
	got, _ := b.Pickup("gone", "1.2.3.4")
	if len(got[resubscribeTopic]) != 1 {
		t.Fatalf("one-shot resubscribe consumed by aborted call: %v", got)
	}
}

// failWriteConn reads like a quiet client (blocks until the deadline) but
// every write fails.
type failWriteConn struct{ net.Conn }

func (failWriteConn) Write([]byte) (int, error) { return 0, fmt.Errorf("broken pipe") }

func TestHandlePickup_LongPollWriteErrorCounted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queued bool
		lost   int64
	}{
		{"direct delivery", true, 1},
		{"after wait", false, 1},
		{"empty answer", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{logger: log.New(io.Discard, "", 0), longPollMaxWait: 2 * time.Second}
			b := newTestBroker()
			b.Subscribe("/t", "c", "1.2.3.4")
			if tc.queued {
				b.PublishEvent("/t", "m")
			}
			srv, cli := net.Pipe()
			defer cli.Close()
			defer srv.Close()

			finished := make(chan struct{})
			go func() {
				s.handlePickup(failWriteConn{srv}, map[string]string{"client": "c", "wait": "1"}, "1.2.3.4", b)
				close(finished)
			}()
			if !tc.queued && tc.lost > 0 {
				waitForWaiter(t, b, "c")
				b.PublishEvent("/t", "m")
			}
			<-finished

			b.mu.RLock()
			defer b.mu.RUnlock()
			wantErrs := int64(0)
			if tc.lost > 0 {
				wantErrs = 1
			}
			if b.lp.writeErrors != wantErrs || b.lp.lostMessages != tc.lost {
				t.Errorf("write_errors=%d lost_messages=%d, want %d and %d", b.lp.writeErrors, b.lp.lostMessages, wantErrs, tc.lost)
			}
		})
	}
}

// serveTime is updated at the end of handleRequest and read by STATS; both
// must hold b.mu (run with -race).
func TestHandleRequest_ServeTimeConcurrentWithStats(t *testing.T) {
	logger := log.New(io.Discard, "", 0)
	b := newTestBroker()
	b.Subscribe("/t", "c", "1.2.3.4")
	s := &Server{
		logger:         logger,
		allowPublic:    true,
		maxRequestSize: 1 << 20,
		ipStats:        NewIPStats(logger, nil),
		brokerManager:  &BrokerManager{defaultBroker: b, brokers: map[string]*Broker{}},
	}

	do := func(path string) {
		srv, cli := net.Pipe()
		defer cli.Close()
		go io.Copy(io.Discard, cli)
		body := "client=" + encodeROT13Base64("c")
		req, _ := http.NewRequest("POST", "http://x/"+path, strings.NewReader(body))
		s.handleRequest(srv, req, "1.2.3.4")
		srv.Close()
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				do("PICKUP")
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				do("STATS")
			}
		}()
	}
	wg.Wait()

	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.requestCount != 320 || b.serveTime <= 0 {
		t.Fatalf("requestCount=%d serveTime=%v", b.requestCount, b.serveTime)
	}
}
