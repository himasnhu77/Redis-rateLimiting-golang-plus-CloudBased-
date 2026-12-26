# Gatekeeper: shared rate limiting for voice agents

A small Go service that holds every API limit in one place. The JavaScript and Pipecat agents ask it for capacity before using OpenAI, ElevenLabs, Deepgram or Tavily.

## 1. Architecture

```
 JS agent (server.js + gk.js) ──┐
                                ├── HTTP ──> gatekeeper (Go) ──> Store interface
 Pipecat agent (gk.py) ─────────┘                                 ├── MemoryStore (Go maps)
                                                                  └── RedisStore  (Lua on cloud Redis)
```

The apps never talk to Redis directly. Changing limits or storage does not change app code.

## 2. Folder structure

```
gatekeeper/
  main.go          HTTP server, auth, validation, config
  store.go         Limit, Result and the Store interface
  memory.go        in-process store
  redis.go         Redis store and its Lua scripts
  store_test.go    same test run against both stores
  limits.json      quota per API
  go.mod, go.sum
js/
  gk.js            client and OpenAI wrapper
  server.js        your server with limiting added
pipecat/
  gk.py                 client
  limits_processor.py   Gate and Meter pipeline processors
  pipecat_agent.py      your agent with limiting added
  memory.py             memory extraction with limiting added
```

## 3. Two kinds of limit

**Token bucket (per minute).** Used for requests, tokens and characters.

- The bucket starts full, with capacity equal to the per-minute limit.
- It refills continuously at `limit / 60` units per second.
- A request spends its cost. If there is not enough, the reply says how long to wait.

Example: with a limit of 60000 tokens per minute, refill is 1000 per second. With 200 left, a request costing 1200 is told to retry after 1000 ms.

"Token bucket" tokens are quota units. They are not the same thing as LLM tokens.

**Lease (concurrency).** Used for open streams.

- A lease is a random ID with an expiry time.
- `concurrent` caps how many unexpired leases exist.
- Long calls renew every 20 s. Leases last 60 s, so a crashed app frees its slot by itself.

## 4. Configuration: limits.json

```json
{
  "openai":     { "per_minute": { "requests": 500, "tokens": 200000 } },
  "elevenlabs": { "per_minute": { "characters": 10000 }, "concurrent": 3 },
  "deepgram":   { "concurrent": 20 },
  "tavily":     { "per_minute": { "requests": 60 } }
}
```

These values are placeholders. Replace them with your plan's limits. The file is read at startup, so restart after editing.

| Variable | Default | Meaning |
|---|---|---|
| `REDIS_URL` | empty | Set it to use Redis; empty means memory |
| `GATEKEEPER_TOKEN` | empty | Shared secret; empty disables auth |
| `GATEKEEPER_URL` | `http://127.0.0.1:8081` | Used by the apps |
| `ADDR` | `127.0.0.1:8081` | Listen address |
| `LIMITS_FILE` | `limits.json` | Path to the limits |

## 5. Go service

### Store interface

| Method | Job |
|---|---|
| `Acquire` | Spend from all buckets and take a lease, or do nothing |
| `Adjust` | Charge or refund after real usage is known |
| `Renew` | Extend a live lease |
| `Release` | Free a lease |
| `State` | Read remaining quota and leases in use |

### MemoryStore

One mutex guards two maps: buckets (`resource:metric`) and leases (`resource` → ID → expiry). It suits a single process. A restart resets everything, and two copies do not share state.

### HTTP API

Send the header `X-Gatekeeper-Token` on every request.

| Route | Body |
|---|---|
| `POST /acquire` | `resource`, `cost`, `lease`, `ttl_ms` |
| `POST /adjust` | `resource`, `cost` (negative refunds) |
| `POST /renew` | `resource`, `lease_id`, `ttl_ms` |
| `POST /release` | `resource`, `lease_id` |
| `GET /state` | none |

```bash
curl -X POST http://127.0.0.1:8081/acquire \
  -H "X-Gatekeeper-Token: change-me" \
  -d '{"resource":"openai","cost":{"requests":1,"tokens":800}}'
```

```json
{"allowed":true,"retry_after_ms":0}
```

A refusal is still HTTP 200, with `allowed: false` and a `reason` (the metric, `concurrency`, or `cost_out_of_range:<metric>`). Errors: 400 bad input, 401 wrong token, 503 store unavailable.

## 6. Redis layer

### Keys

| Key | Type | Contents | Expiry |
|---|---|---|---|
| `{gk}:bucket:<resource>:<metric>` | hash | `tokens` (remaining), `at` (last update, ms) | 180 s |
| `{gk}:lease:<resource>` | sorted set | member = lease ID, score = expiry (ms) | 2 × lease TTL |

The `{gk}` hash tag puts all keys in one slot, so one script can touch them on clustered Redis.

### Why Lua

Read, check and write must happen as one step. Otherwise two calls could both see 100 tokens and both spend them. Redis runs a script without interleaving other commands.

### The acquire script

1. Read the time from Redis, so all gatekeeper instances share one clock.
2. If a lease is wanted, remove expired ones and check the cap.
3. Refill each bucket for the time elapsed.
4. If any bucket is short, return the longest wait and write nothing.
5. Otherwise save every bucket and add the lease.

`adjust` applies a correction, kept between `-limit` and `+limit`. A negative balance delays later requests. `renew` extends only a lease that has not expired.

## 7. Request flow

**OpenAI:** estimate tokens → acquire → call the API → adjust by (real − estimate).

**ElevenLabs (JS):** acquire characters and a lease → synthesize → release.

**Deepgram:** acquire a lease at call start → renew during the call → release at hang-up.

**Pipecat:** `Gate` sits before the LLM and checks quota. `Meter` sits after TTS and records real usage.

| Client behaviour | Value |
|---|---|
| HTTP timeout to gatekeeper | 500 ms |
| Longest wait for capacity | 1.5 s (JS TTS 3 s, Pipecat memory extraction 30 s) |

## 8. Run it

```bash
cd gatekeeper
GATEKEEPER_TOKEN=change-me go run .                       # memory store

REDIS_URL='rediss://default:PASSWORD@HOST:PORT' \
GATEKEEPER_TOKEN=change-me go run .                       # cloud Redis, no Docker
```

Copy `js/gk.js` and `js/server.js` into the JS repo (Node 18+). Copy the four `pipecat/` files into the Pipecat repo. Put `GATEKEEPER_URL` and `GATEKEEPER_TOKEN` in each app's `.env`.

```bash
go test -v ./...                                   # memory store
REDIS_URL='rediss://...' go test -v ./...          # also tests Redis
```

## 9. Failure behaviour and limits

- **Fail open:** on a timeout or any error status, the apps continue without limits. A wrong token does this too, so watch for `gatekeeper unavailable` in the logs.
- Pick a Redis region near the gatekeeper. A slow round trip can exceed the 500 ms client timeout.
- A failed OpenAI request keeps its estimated charge until the bucket refills.
- Pipecat records ElevenLabs characters but does not block on them. LLM follow-ups after a tool call are counted, not blocked.
- Embeddings, Twilio and Zendesk are not limited.

## 10. Testing status

Both stores passed the Go test, with Redis 7.0.15 running locally. It has not been run against a cloud Redis or on real phone calls. The full Pipecat agent was compiled but not started.