package main

import (
	"context"
	"math"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// Lua runs atomically inside Redis, and uses the Redis clock so that
// several gatekeeper instances agree on time.
// KEYS: lease zset, then one hash per metric.
// ARGV: maxConcurrent, leaseID, ttlMs, then (limit, cost) per metric.
var acquireScript = redis.NewScript(`
local t = redis.call('TIME')
local now = t[1]*1000 + math.floor(t[2]/1000)
local max, lease, ttl = tonumber(ARGV[1]), ARGV[2], tonumber(ARGV[3])
if lease ~= '' and max > 0 then
  redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
  if redis.call('ZCARD', KEYS[1]) >= max then return {0, 500, 0} end
end
local left, wait, which = {}, 0, 0
for i = 2, #KEYS do
  local limit, cost = tonumber(ARGV[2*i]), tonumber(ARGV[2*i+1])
  local h = redis.call('HMGET', KEYS[i], 'tokens', 'at')
  local tokens = tonumber(h[1]) or limit
  local at = tonumber(h[2]) or now
  tokens = math.min(limit, tokens + math.max(0, now - at) * limit / 60000)
  left[i] = tokens - cost
  if tokens < cost then
    local ms = math.ceil((cost - tokens) * 60000 / limit)
    if ms > wait then wait, which = ms, i - 1 end
  end
end
if wait > 0 then return {0, wait, which} end
for i = 2, #KEYS do
  redis.call('HSET', KEYS[i], 'tokens', tostring(left[i]), 'at', now)
  redis.call('PEXPIRE', KEYS[i], 180000)
end
if lease ~= '' and max > 0 then
  redis.call('ZADD', KEYS[1], now + ttl, lease)
  redis.call('PEXPIRE', KEYS[1], ttl * 2)
end
return {1, 0, 0}
`)

var adjustScript = redis.NewScript(`
local t = redis.call('TIME')
local now = t[1]*1000 + math.floor(t[2]/1000)
for i = 1, #KEYS do
  local limit, delta = tonumber(ARGV[2*i-1]), tonumber(ARGV[2*i])
  local h = redis.call('HMGET', KEYS[i], 'tokens', 'at')
  local tokens = tonumber(h[1]) or limit
  local at = tonumber(h[2]) or now
  tokens = math.min(limit, tokens + math.max(0, now - at) * limit / 60000)
  tokens = math.max(-limit, math.min(limit, tokens - delta))
  redis.call('HSET', KEYS[i], 'tokens', tostring(tokens), 'at', now)
  redis.call('PEXPIRE', KEYS[i], 180000)
end
return 1
`)

var renewScript = redis.NewScript(`
local t = redis.call('TIME')
local now = t[1]*1000 + math.floor(t[2]/1000)
local score = redis.call('ZSCORE', KEYS[1], ARGV[1])
if not score or tonumber(score) <= now then return 0 end
redis.call('ZADD', KEYS[1], now + tonumber(ARGV[2]), ARGV[1])
redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[2]) * 2)
return 1
`)

type RedisStore struct{ rdb *redis.Client }

// NewRedisStore takes a cloud URL such as rediss://default:PASSWORD@host:port
func NewRedisStore(url string) (*RedisStore, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, err
	}
	rdb := redis.NewClient(opt)
	return &RedisStore{rdb}, rdb.Ping(context.Background()).Err()
}

// The {gk} hash tag keeps all keys in one slot on clustered Redis.
func leaseKey(res string) string          { return "{gk}:lease:" + res }
func bucketKey(res, metric string) string { return "{gk}:bucket:" + res + ":" + metric }

func num(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func (s *RedisStore) Acquire(ctx context.Context, res string, l Limit, cost map[string]float64, lease string, ttlMs int64) (Result, error) {
	keys := []string{leaseKey(res)}
	args := []any{l.Concurrent, lease, ttlMs}
	metrics := []string{}
	for m, c := range cost {
		metrics = append(metrics, m)
		keys = append(keys, bucketKey(res, m))
		args = append(args, num(l.PerMinute[m]), num(c))
	}
	v, err := acquireScript.Run(ctx, s.rdb, keys, args...).Int64Slice()
	if err != nil {
		return Result{}, err
	}
	if v[0] == 1 {
		return Result{Allowed: true, LeaseID: lease}, nil
	}
	reason := "concurrency"
	if v[2] > 0 {
		reason = metrics[v[2]-1]
	}
	return Result{Reason: reason, RetryAfterMs: v[1]}, nil
}

func (s *RedisStore) Adjust(ctx context.Context, res string, l Limit, delta map[string]float64) error {
	keys, args := []string{}, []any{}
	for m, d := range delta {
		keys = append(keys, bucketKey(res, m))
		args = append(args, num(l.PerMinute[m]), num(d))
	}
	if len(keys) == 0 {
		return nil
	}
	return adjustScript.Run(ctx, s.rdb, keys, args...).Err()
}

func (s *RedisStore) Renew(ctx context.Context, res, lease string, ttlMs int64) (bool, error) {
	n, err := renewScript.Run(ctx, s.rdb, []string{leaseKey(res)}, lease, ttlMs).Int()
	return n == 1, err
}

func (s *RedisStore) Release(ctx context.Context, res, lease string) error {
	return s.rdb.ZRem(ctx, leaseKey(res), lease).Err()
}

func (s *RedisStore) State(ctx context.Context, res string, l Limit) (map[string]float64, error) {
	now, err := s.rdb.Time(ctx).Result()
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for m, limit := range l.PerMinute {
		h, err := s.rdb.HMGet(ctx, bucketKey(res, m), "tokens", "at").Result()
		if err != nil {
			return nil, err
		}
		tokens := limit
		if a, ok := h[0].(string); ok {
			b, _ := h[1].(string)
			t, _ := strconv.ParseFloat(a, 64)
			at, _ := strconv.ParseFloat(b, 64)
			tokens = math.Min(limit, t+math.Max(0, float64(now.UnixMilli())-at)*limit/60000)
		}
		out[m+"_remaining"] = math.Floor(tokens)
	}
	if l.Concurrent > 0 {
		n, err := s.rdb.ZCount(ctx, leaseKey(res), "("+strconv.FormatInt(now.UnixMilli(), 10), "+inf").Result()
		if err != nil {
			return nil, err
		}
		out["in_use"] = float64(n)
	}
	return out, nil
}
