package main

import "context"

// Limit for one API. PerMinute holds token buckets; Concurrent caps open leases.
type Limit struct {
	PerMinute  map[string]float64 `json:"per_minute"`
	Concurrent int                `json:"concurrent"`
}

type Result struct {
	Allowed      bool   `json:"allowed"`
	RetryAfterMs int64  `json:"retry_after_ms"`
	Reason       string `json:"reason,omitempty"`
	LeaseID      string `json:"lease_id,omitempty"`
}

type Store interface {
	// Acquire is all-or-nothing: every bucket and the lease succeed, or nothing is spent.
	Acquire(ctx context.Context, res string, l Limit, cost map[string]float64, lease string, ttlMs int64) (Result, error)
	// Adjust debits (positive) or refunds (negative) after real usage is known.
	Adjust(ctx context.Context, res string, l Limit, delta map[string]float64) error
	Renew(ctx context.Context, res, lease string, ttlMs int64) (bool, error)
	Release(ctx context.Context, res, lease string) error
	State(ctx context.Context, res string, l Limit) (map[string]float64, error)
}
