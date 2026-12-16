package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolvePoolSize(t *testing.T) {
	t.Setenv("ENV_TDX_POOL_SIZE", "")
	if got := resolvePoolSize(); got != defaultTDXPoolSize {
		t.Fatalf("empty env got %d want %d", got, defaultTDXPoolSize)
	}

	t.Setenv("ENV_TDX_POOL_SIZE", "invalid")
	if got := resolvePoolSize(); got != defaultTDXPoolSize {
		t.Fatalf("invalid env got %d want %d", got, defaultTDXPoolSize)
	}

	t.Setenv("ENV_TDX_POOL_SIZE", "1")
	if got := resolvePoolSize(); got != minTDXPoolSize {
		t.Fatalf("below min got %d want %d", got, minTDXPoolSize)
	}

	t.Setenv("ENV_TDX_POOL_SIZE", "99")
	if got := resolvePoolSize(); got != maxTDXPoolSize {
		t.Fatalf("above max got %d want %d", got, maxTDXPoolSize)
	}

	t.Setenv("ENV_TDX_POOL_SIZE", "10")
	if got := resolvePoolSize(); got != 10 {
		t.Fatalf("valid env got %d want 10", got)
	}
}

func TestShortTTLCache(t *testing.T) {
	c := newShortTTLCache(4)
	c.Set("k1", "v1", 60*time.Millisecond)

	if v, ok := c.Get("k1"); !ok || v != "v1" {
		t.Fatalf("expected cache hit v1, got %v %v", v, ok)
	}

	time.Sleep(80 * time.Millisecond)
	if v, ok := c.Get("k1"); ok {
		t.Fatalf("expected expired cache miss, got %v", v)
	}

	for i := 0; i < 6; i++ {
		c.Set(string(rune('a'+i)), i, time.Second)
	}
	if len(c.items) > 4 {
		t.Fatalf("expected cache bounded <=4, got %d", len(c.items))
	}
}

func TestInFlightGroupCoalescing(t *testing.T) {
	var group inFlightGroup
	var calls int32
	gate := make(chan struct{})

	const workers = 8
	var wg sync.WaitGroup
	results := make([]interface{}, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			v, err := group.Do("same-key", func() (interface{}, error) {
				atomic.AddInt32(&calls, 1)
				<-gate
				return "shared-result", nil
			})
			if err != nil {
				t.Errorf("unexpected err: %v", err)
			}
			results[idx] = v
		}(i)
	}

	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 coalesced execution, got %d", got)
	}
	for i, v := range results {
		if v != "shared-result" {
			t.Fatalf("worker %d got unexpected result %v", i, v)
		}
	}
}
