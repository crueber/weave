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
