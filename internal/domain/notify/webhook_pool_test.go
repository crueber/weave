package notify_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crueber/weave/internal/domain/notify"
	"github.com/crueber/weave/internal/ops"
)

func TestWebhookPoolBoundedQueueDropsOldest(t *testing.T) {
	w := seed(t)
	oldBackoff := notify.RetryBackoff
	notify.RetryBackoff = nil
	notify.ResetWebhookPoolForTest(1, 3)
	t.Cleanup(func() {
		notify.ShutdownWebhooks()
		notify.RetryBackoff = oldBackoff
	})

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once
	var mu sync.Mutex
	var received []string

	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		ev := r.Header.Get("X-Weave-Event")
		deliv := r.Header.Get("X-Weave-Delivery")
		if ev == "cardCreate" {
			firstOnce.Do(func() {
				close(firstStarted)
				<-releaseFirst
			})
			mu.Lock()
			received = append(received, deliv)
			mu.Unlock()
		}
		rw.WriteHeader(204)
	}))
	defer srv.Close()

	wh, err := ops.Typed[notify.WebhookOut](w.admin, "webhook.create", notify.WebhookCreateIn{
		Name: "bounded", URL: srv.URL, Events: &notify.StringList{"cardCreate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	notify.Wait()

	// Emit 1st event and wait until the single worker is blocked delivering it.
	ops.Emit(w.alice, ops.Event{Type: "cardCreate", BoardID: "b1", CardID: "c1", Data: map[string]any{"item": map[string]any{"id": "c1", "name": "card-0"}}})
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not start first delivery")
	}

	// Queue capacity is 3; enqueue 7 more events while the single worker is blocked.
	// The oldest 4 queued deliveries must be dropped and the newest 3 retained.
	for i := 1; i <= 7; i++ {
		ops.Emit(w.alice, ops.Event{Type: "cardCreate", BoardID: "b1", CardID: "c1",
			Data: map[string]any{"item": map[string]any{"id": "c1", "name": fmt.Sprintf("card-%d", i)}}})
	}

	queued, pendingRetries, dropped := notify.WebhookQueueStats()
	if queued != 3 || pendingRetries != 0 || dropped != 4 {
		close(releaseFirst)
		t.Fatalf("stats during saturation = (queued=%d, retries=%d, dropped=%d), want (3, 0, 4)", queued, pendingRetries, dropped)
	}

	close(releaseFirst)
	notify.Wait()

	queued, pendingRetries, dropped = notify.WebhookQueueStats()
	if queued != 0 || pendingRetries != 0 || dropped != 4 {
		t.Fatalf("stats after drain = (queued=%d, retries=%d, dropped=%d), want (0, 0, 4)", queued, pendingRetries, dropped)
	}

	mu.Lock()
	gotCount := len(received)
	mu.Unlock()
	if gotCount != 4 {
		t.Fatalf("delivered %d events, want 4 (1 active + 3 newest queued)", gotCount)
	}

	// Verify the newest 3 delivery rows were delivered and the dropped oldest 4 were not.
	r, err := w.admin.DB.Query(`SELECT delivered_at IS NOT NULL FROM webhook_deliveries WHERE webhook_id=? ORDER BY id ASC`, wh.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var states []bool
	for r.Next() {
		var ok bool
		_ = r.Scan(&ok)
		states = append(states, ok)
	}
	want := []bool{true, false, false, false, false, true, true, true}
	if len(states) != len(want) {
		t.Fatalf("delivery rows = %v, want %v", states, want)
	}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("delivery[%d] delivered=%v, want %v (all=%v)", i, states[i], want[i], states)
		}
	}
}

func TestWebhookPoolRetriesBoundedGoroutines(t *testing.T) {
	w := seed(t)
	oldBackoff := notify.RetryBackoff
	notify.RetryBackoff = []time.Duration{40 * time.Millisecond}
	notify.ResetWebhookPoolForTest(4, 128)
	t.Cleanup(func() {
		notify.ShutdownWebhooks()
		notify.RetryBackoff = oldBackoff
	})

	var mu sync.Mutex
	seen := map[string]int{}
	var succeeded atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Weave-Delivery")
		mu.Lock()
		seen[id]++
		n := seen[id]
		mu.Unlock()
		if n == 1 {
			rw.WriteHeader(500)
			return
		}
		succeeded.Add(1)
		rw.WriteHeader(204)
	}))
	defer srv.Close()

	wh, err := ops.Typed[notify.WebhookOut](w.admin, "webhook.create", notify.WebhookCreateIn{
		Name: "retry-pool", URL: srv.URL, Events: &notify.StringList{"cardCreate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	notify.Wait()

	const total = 60
	beforeG := runtime.NumGoroutine()
	for i := 0; i < total; i++ {
		ops.Emit(w.alice, ops.Event{Type: "cardCreate", BoardID: "b1", CardID: "c1", Data: map[string]any{"item": map[string]any{"id": "c1"}}})
	}
	// Sample goroutine count while deliveries are failing and waiting in the retry heap.
	peakDelta := 0
	for i := 0; i < 10; i++ {
		if d := runtime.NumGoroutine() - beforeG; d > peakDelta {
			peakDelta = d
		}
		time.Sleep(5 * time.Millisecond)
	}
	notify.Wait()

	if got := succeeded.Load(); got != total {
		t.Fatalf("succeeded = %d, want %d", got, total)
	}
	if peakDelta >= total {
		t.Fatalf("goroutine delta during %d concurrent retries = %d (want bounded worker pool, not 1 goroutine per retry)", total, peakDelta)
	}
	var delivered int
	if err := w.admin.DB.QueryRow(`SELECT COUNT(*) FROM webhook_deliveries WHERE webhook_id=? AND delivered_at IS NOT NULL AND attempts=2`, wh.ID).Scan(&delivered); err != nil {
		t.Fatal(err)
	}
	if delivered != total {
		t.Fatalf("DB delivered with attempts=2: %d, want %d", delivered, total)
	}
	q, r, d := notify.WebhookQueueStats()
	if q != 0 || r != 0 || d != 0 {
		t.Fatalf("post-drain stats = (%d, %d, %d), want (0, 0, 0)", q, r, d)
	}
}

func TestWebhookPoolCleanShutdownAndRestart(t *testing.T) {
	w := seed(t)
	oldBackoff := notify.RetryBackoff
	notify.RetryBackoff = nil
	notify.ResetWebhookPoolForTest(2, 16)
	t.Cleanup(func() {
		notify.ShutdownWebhooks()
		notify.RetryBackoff = oldBackoff
	})

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		rw.WriteHeader(204)
	}))
	defer srv.Close()

	if _, err := ops.Typed[notify.WebhookOut](w.admin, "webhook.create", notify.WebhookCreateIn{
		Name: "shut", URL: srv.URL, Events: &notify.StringList{"cardCreate"},
	}); err != nil {
		t.Fatal(err)
	}
	ops.Emit(w.alice, ops.Event{Type: "cardCreate", BoardID: "b1", CardID: "c1", Data: map[string]any{"item": map[string]any{"id": "c1"}}})
	notify.Wait()
	if hits.Load() != 1 {
		t.Fatalf("hits before shutdown = %d, want 1", hits.Load())
	}

	notify.ShutdownWebhooks()
	q, r, d := notify.WebhookQueueStats()
	if q != 0 || r != 0 || d != 0 {
		t.Fatalf("stats after shutdown = (%d, %d, %d), want (0, 0, 0)", q, r, d)
	}

	// Next event lazily starts a fresh pool and delivers normally.
	ops.Emit(w.alice, ops.Event{Type: "cardCreate", BoardID: "b1", CardID: "c1", Data: map[string]any{"item": map[string]any{"id": "c1"}}})
	notify.Wait()
	if hits.Load() != 2 {
		t.Fatalf("hits after lazy restart = %d, want 2", hits.Load())
	}
}

func TestWebhookPoolRetryHeapIsCapped(t *testing.T) {
	w := seed(t)
	oldBackoff := notify.RetryBackoff
	notify.RetryBackoff = []time.Duration{5 * time.Second, 30 * time.Second}
	const retryCap = 8
	notify.ResetWebhookPoolForTest(4, 64, retryCap)
	t.Cleanup(func() {
		notify.ShutdownWebhooks()
		notify.RetryBackoff = oldBackoff
	})

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		rw.WriteHeader(500)
	}))
	defer srv.Close()

	if _, err := ops.Typed[notify.WebhookOut](w.admin, "webhook.create", notify.WebhookCreateIn{
		Name: "always-500", URL: srv.URL, Events: &notify.StringList{"cardCreate"},
	}); err != nil {
		t.Fatal(err)
	}
	notify.Wait()

	beforeG := runtime.NumGoroutine()

	const total = 200
	for i := 0; i < total; i++ {
		ops.Emit(w.alice, ops.Event{Type: "cardCreate", BoardID: "b1", CardID: "c1",
			Data: map[string]any{"item": map[string]any{"id": "c1", "name": fmt.Sprintf("card-%d", i)}}})
		_, pendingRetries, _ := notify.WebhookQueueStats()
		if pendingRetries > retryCap {
			t.Fatalf("pendingRetries = %d exceeded retryCap %d at event %d", pendingRetries, retryCap, i)
		}
	}

	// Poll while workers drain the ready queue into the capped retry heap.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		q, pendingRetries, dropped := notify.WebhookQueueStats()
		if pendingRetries > retryCap {
			t.Fatalf("pendingRetries = %d exceeded retryCap %d during drain", pendingRetries, retryCap)
		}
		if q == 0 && hits.Load() >= int64(retryCap+1) && dropped > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	_, pendingRetries, dropped := notify.WebhookQueueStats()
	if pendingRetries > retryCap {
		t.Fatalf("pendingRetries = %d, want <= %d", pendingRetries, retryCap)
	}
	if dropped == 0 {
		t.Fatalf("dropped = 0, want > 0 when %d failing events hit retryCap %d", total, retryCap)
	}

	// Shutdown must cancel pending retries cleanly with zero goroutine leaks.
	notify.ShutdownWebhooks()
	notify.Wait()
	srv.Close()

	q, r, d := notify.WebhookQueueStats()
	if q != 0 || r != 0 || d != 0 {
		t.Fatalf("stats after shutdown = (%d, %d, %d), want (0, 0, 0)", q, r, d)
	}

	// Allow HTTP server/pool goroutines to finish unwinding.
	leaked := true
	for i := 0; i < 40; i++ {
		runtime.Gosched()
		if runtime.NumGoroutine() <= beforeG+2 {
			leaked = false
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if leaked {
		t.Fatalf("goroutine leak after shutdown: before=%d after=%d", beforeG, runtime.NumGoroutine())
	}
}
