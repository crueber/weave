package realtime

import (
	"sync"
	"testing"
)

func TestHubHasSubscribers(t *testing.T) {
	var nilHub *Hub
	if nilHub.HasAnySubscribers() || nilHub.HasSubscribers("user:1") {
		t.Fatal("nil hub must report no subscribers")
	}

	h := New()
	if h.HasAnySubscribers() || h.HasSubscribers("user:1") {
		t.Fatal("empty hub must report no subscribers")
	}

	_, cancelA := h.Subscribe(func(room string) bool { return room == "user:a" })
	if !h.HasAnySubscribers() {
		t.Fatal("hub should report active subscriber")
	}
	if !h.HasSubscribers("user:a") {
		t.Fatal("hub should match subscribed room user:a")
	}
	if h.HasSubscribers("user:b") {
		t.Fatal("hub must not match unsubscribed room user:b")
	}

	_, cancelB := h.Subscribe(func(room string) bool { return room == "user:b" || room == "global" })
	if !h.HasSubscribers("user:b") || !h.HasSubscribers("global") {
		t.Fatal("hub should match second subscriber rooms")
	}

	cancelA()
	if h.HasSubscribers("user:a") {
		t.Fatal("canceled room user:a must no longer match")
	}
	if !h.HasAnySubscribers() || !h.HasSubscribers("user:b") {
		t.Fatal("remaining subscriber user:b must still match")
	}

	cancelB()
	if h.HasAnySubscribers() || h.HasSubscribers("user:b") {
		t.Fatal("hub should report no subscribers after all canceled")
	}
}

func TestHubHasSubscribersConcurrent(t *testing.T) {
	h := New()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_, cancel := h.Subscribe(func(room string) bool { return room == "user:x" })
				_ = h.HasAnySubscribers()
				_ = h.HasSubscribers("user:x")
				_ = h.HasSubscribers("user:y")
				cancel()
			}
		}()
	}
	wg.Wait()
	if h.HasAnySubscribers() {
		t.Fatal("all subscribers should be cleaned up")
	}
}

func TestHubSubscribeRooms(t *testing.T) {
	h := New()
	chA, cancelA := h.SubscribeRooms("user:a", "board:1", "board:1")
	chB, cancelB := h.SubscribeRooms("user:b", "board:1")
	if !h.HasAnySubscribers() || !h.HasSubscribers("user:a") || !h.HasSubscribers("board:1") || h.HasSubscribers("board:2") {
		t.Fatal("unexpected HasSubscribers state")
	}

	h.Publish(Event{Name: "ev", Room: "board:1", Data: 1})
	if ev := <-chA; ev.Data != 1 {
		t.Fatalf("chA got %+v", ev)
	}
	if ev := <-chB; ev.Data != 1 {
		t.Fatalf("chB got %+v", ev)
	}

	h.Publish(Event{Name: "ev", Room: "user:a", Data: 2})
	if ev := <-chA; ev.Data != 2 {
		t.Fatalf("chA got %+v", ev)
	}
	select {
	case ev := <-chB:
		t.Fatalf("chB should not receive user:a event: %+v", ev)
	default:
	}

	cancelA()
	if h.HasSubscribers("user:a") || !h.HasSubscribers("board:1") {
		t.Fatal("room cleanup failed after cancelA")
	}
	cancelB()
	if h.HasAnySubscribers() || h.HasSubscribers("board:1") {
		t.Fatal("hub should be empty after cancelB")
	}
}

func TestHubBoardTicks(t *testing.T) {
	h := New()
	wild := h.SubscribeBoardTicks()
	defer wild.Close()
	b1 := h.SubscribeBoardTicks("b1")
	defer b1.Close()
	b2 := h.SubscribeBoardTicks("b2")
	defer b2.Close()

	// Board-scoped tick wakes b1 and wild, not b2.
	h.TickBoard("b1")
	select {
	case <-b1.C():
	default:
		t.Fatal("b1 should wake on TickBoard(b1)")
	}
	select {
	case <-wild.C():
	default:
		t.Fatal("wildcard should wake on TickBoard(b1)")
	}
	select {
	case <-b2.C():
		t.Fatal("b2 must not wake on TickBoard(b1)")
	default:
	}

	// Dynamic SetBoards switches subscription to b2, and empty SetBoards promotes to wildcard.
	b1.SetBoards([]string{"b2"})
	h.TickBoard("b1")
	select {
	case <-b1.C():
		t.Fatal("b1 must not wake for old board after SetBoards")
	default:
	}
	<-wild.C()
	h.TickBoard("b2")
	<-b1.C()
	<-b2.C()
	<-wild.C()

	// Global Tick wakes all subscriptions.
	h.Tick()
	<-b1.C()
	<-b2.C()
	<-wild.C()
}

func TestHubRoomsAndBoardTicksConcurrent(t *testing.T) {
	h := New()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				ch, cancel := h.SubscribeRooms("user:x", "board:1")
				ts := h.SubscribeBoardTicks("board:1")
				h.Publish(Event{Name: "x", Room: "board:1"})
				h.TickBoard("board:1")
				ts.SetBoards([]string{"board:2"})
				ts.SetBoards(nil)
				_ = h.HasSubscribers("user:x")
				select {
				case <-ch:
				default:
				}
				ts.Close()
				cancel()
			}
		}(i)
	}
	wg.Wait()
	if h.HasAnySubscribers() {
		t.Fatal("expected zero subscribers after concurrent test")
	}
}
