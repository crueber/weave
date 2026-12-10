package mcp

import (
	"strconv"
	"testing"
	"time"
)

func TestLimiterAndSlots(t *testing.T) {
	l := newLimiter(1) // 1/s, burst 20
	now := time.Now()
	l.now = func() time.Time { return now }
	for i := 0; i < 20; i++ {
		if ok, _ := l.take("u"); !ok {
			t.Fatalf("burst call %d refused", i)
		}
	}
	if ok, wait := l.take("u"); ok || wait <= 0 {
		t.Fatalf("21st call must be refused with a wait: %v %v", ok, wait)
	}
	if ok, _ := l.take("other"); !ok {
		t.Errorf("another principal is throttled")
	}
	now = now.Add(3 * time.Second)
	if ok, _ := l.take("u"); !ok {
		t.Errorf("no refill after 3s")
	}
	if ok, _ := newLimiter(0).take("u"); !ok {
		t.Errorf("rate 0 must switch the limit off")
	}
	sl := newSlots(2)
	r1, ok1 := sl.acquire("u")
	_, ok2 := sl.acquire("u")
	_, ok3 := sl.acquire("u")
	if !ok1 || !ok2 || ok3 {
		t.Errorf("slots: %v %v %v", ok1, ok2, ok3)
	}
	r1()
	if _, ok := sl.acquire("u"); !ok {
		t.Errorf("a released slot is not reusable")
	}
}

func TestLimiterMapBounded(t *testing.T) {
	l := newLimiter(10)
	now := time.Now()
	l.now = func() time.Time { return now }
	for i := 0; i < maxLimiterKeys+500; i++ {
		if ok, _ := l.take("u-" + strconv.Itoa(i)); !ok {
			t.Fatalf("unexpected throttle on fresh key %d", i)
		}
	}
	if len(l.m) > maxLimiterKeys {
		t.Fatalf("limiter map grew to %d > max %d", len(l.m), maxLimiterKeys)
	}
}
