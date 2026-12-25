package main

import (
	"context"
	"os"
	"sync"
	"testing"
)

func check(t *testing.T, s Store, res string) {
	ctx := context.Background()
	l := Limit{PerMinute: map[string]float64{"requests": 50, "tokens": 100000}, Concurrent: 2}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := s.Acquire(ctx, res, l, map[string]float64{"requests": 1, "tokens": 10}, "", 0)
			if err != nil {
				t.Error(err)
			}
			if r.Allowed {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok < 50 || ok > 52 {
		t.Fatalf("allowed %d, want about 50", ok)
	}
	for i, id := range []string{"a", "b", "c"} {
		r, err := s.Acquire(ctx, res, l, nil, id, 5000)
		if err != nil || r.Allowed != (i < 2) {
			t.Fatal("lease", id, r, err)
		}
	}
	s.Release(ctx, res, "a")
	if r, _ := s.Acquire(ctx, res, l, nil, "c", 5000); !r.Allowed {
		t.Fatal("release did not free a slot")
	}
	if up, _ := s.Renew(ctx, res, "c", 5000); !up {
		t.Fatal("renew failed")
	}
	if err := s.Adjust(ctx, res, l, map[string]float64{"tokens": 500}); err != nil {
		t.Fatal(err)
	}
	st, err := s.State(ctx, res, l)
	if err != nil || st["in_use"] != 2 {
		t.Fatal(st, err)
	}
	t.Log(st)
}

func TestMemory(t *testing.T) { check(t, NewMemoryStore(), "t") }

func TestRedis(t *testing.T) {
	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL not set")
	}
	s, err := NewRedisStore(url)
	if err != nil {
		t.Fatal(err)
	}
	s.rdb.Del(context.Background(), leaseKey("t"), bucketKey("t", "requests"), bucketKey("t", "tokens"))
	check(t, s, "t")
}
