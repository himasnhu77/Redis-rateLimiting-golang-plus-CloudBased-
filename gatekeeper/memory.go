package main

import (
	"context"
	"math"
	"sync"
	"time"
)

type bucket struct {
	tokens float64
	at     time.Time
}

// MemoryStore is for a single process. State is lost on restart.
type MemoryStore struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	leases  map[string]map[string]time.Time
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{buckets: map[string]*bucket{}, leases: map[string]map[string]time.Time{}}
}

// refill must be called with the lock held.
func (s *MemoryStore) refill(key string, limit float64) *bucket {
	now := time.Now()
	b, ok := s.buckets[key]
	if !ok {
		b = &bucket{tokens: limit, at: now}
		s.buckets[key] = b
	}
	b.tokens = math.Min(limit, b.tokens+now.Sub(b.at).Seconds()*limit/60)
	b.at = now
	return b
}

func (s *MemoryStore) live(res string) map[string]time.Time {
	m := s.leases[res]
	if m == nil {
		m = map[string]time.Time{}
		s.leases[res] = m
	}
	for id, exp := range m {
		if time.Now().After(exp) {
			delete(m, id)
		}
	}
	return m
}

func (s *MemoryStore) Acquire(_ context.Context, res string, l Limit, cost map[string]float64, lease string, ttlMs int64) (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if lease != "" && l.Concurrent > 0 && len(s.live(res)) >= l.Concurrent {
		return Result{Reason: "concurrency", RetryAfterMs: 500}, nil
	}
	var wait int64
	var reason string
	for metric, c := range cost {
		limit := l.PerMinute[metric]
		b := s.refill(res+":"+metric, limit)
		if b.tokens < c {
			ms := int64(math.Ceil((c - b.tokens) * 60000 / limit))
			if ms > wait {
				wait, reason = ms, metric
			}
		}
	}
	if wait > 0 {
		return Result{Reason: reason, RetryAfterMs: wait}, nil
	}
	for metric, c := range cost {
		s.buckets[res+":"+metric].tokens -= c
	}
	if lease != "" && l.Concurrent > 0 {
		s.live(res)[lease] = time.Now().Add(time.Duration(ttlMs) * time.Millisecond)
	}
	return Result{Allowed: true, LeaseID: lease}, nil
}

func (s *MemoryStore) Adjust(_ context.Context, res string, l Limit, delta map[string]float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for metric, d := range delta {
		limit := l.PerMinute[metric]
		b := s.refill(res+":"+metric, limit)
		b.tokens = math.Max(-limit, math.Min(limit, b.tokens-d))
	}
	return nil
}

func (s *MemoryStore) Renew(_ context.Context, res, lease string, ttlMs int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.live(res)
	if _, ok := m[lease]; !ok {
		return false, nil
	}
	m[lease] = time.Now().Add(time.Duration(ttlMs) * time.Millisecond)
	return true, nil
}

func (s *MemoryStore) Release(_ context.Context, res, lease string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.leases[res], lease)
	return nil
}

func (s *MemoryStore) State(_ context.Context, res string, l Limit) (map[string]float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]float64{}
	for metric, limit := range l.PerMinute {
		out[metric+"_remaining"] = math.Floor(s.refill(res+":"+metric, limit).tokens)
	}
	if l.Concurrent > 0 {
		out["in_use"] = float64(len(s.live(res)))
	}
	return out, nil
}
