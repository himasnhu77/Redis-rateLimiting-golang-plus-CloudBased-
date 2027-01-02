# Gatekeeper: shared rate limiting for voice agents

A small Go service that keeps all API limits in one place. The JavaScript and Pipecat voice agents ask it for permission before using OpenAI, ElevenLabs, Deepgram or Tavily.

## How it works

```mermaid
flowchart TD
    A[JS agent<br>server.js + gk.js] -->|HTTP| G[Go gatekeeper]
    B[Pipecat agent<br>pipecat_agent.py + gk.py] -->|HTTP| G
    G --> M[Memory store<br>single server]
    G --> R[Redis store<br>shared by many servers]
```

- **Token bucket** limits requests, tokens and characters per minute. Buckets refill continuously.
- **Leases** limit open streams. A lease expires by itself if an app crashes.
- **All or nothing:** capacity is spent only if every check passes.
- **Atomic in Redis:** Lua scripts check and update in one step, using the Redis clock.

## Core concepts

### Token bucket

- The bucket starts full, with capacity equal to the per-minute limit.
- It refills at `limit / 60` units per second, never above the limit.
- A request spends its cost. If there is not enough, the reply says how long to wait.

Example: at 60,000 tokens per minute the refill is 1,000 per second. With 200 left, a request costing 1,200 is told to retry after 1,000 ms.

These "tokens" are quota units, not LLM tokens.

### Lease

- A lease is a random ID with an expiry time, used for open streams.
- `concurrent` caps how many unexpired leases exist.
- Leases last 60 s by default. Long calls renew them every 20 s, so a crashed app frees its seat by itself.

### Acquire flow

```mermaid
flowchart TD
    A[POST /acquire] --> B{Request valid?}
    B -- no --> E[400 or 401]
    B -- yes --> C{Free seat, if lease asked?}
    C -- no --> D[Denied: concurrency]
    C -- yes --> F{Every bucket has enough?}
    F -- no --> G[Denied: retry_after_ms]
    F -- yes --> H[Spend tokens, save lease, allow]
```

## Quick start

Requires Go (see `gatekeeper/go.mod` for the version).

```bash
cd gatekeeper
GATEKEEPER_TOKEN=change-me go run .
```

```bash
curl -X POST http://127.0.0.1:8081/acquire \
  -H "X-Gatekeeper-Token: change-me" \
  -d '{"resource":"openai","cost":{"requests":1,"tokens":800}}'
```

```json
{"allowed":true,"retry_after_ms":0}
```

To share limits between servers, also set `REDIS_URL`:

```bash
REDIS_URL='redis://localhost:6379' GATEKEEPER_TOKEN=change-me go run .
```

## Configuration

Limits live in `gatekeeper/limits.json` and are read at startup. The values are placeholders, so use your own plan's limits.

| Variable | Default | Meaning |
|---|---|---|
| `REDIS_URL` | empty | Use Redis; empty means in-memory |
| `GATEKEEPER_TOKEN` | empty | Shared secret; empty disables auth |
| `GATEKEEPER_URL` | `http://127.0.0.1:8081` | Used by the agents |
| `ADDR` | `127.0.0.1:8081` | Listen address |
| `LIMITS_FILE` | `limits.json` | Path to the limits |

## API

| Route | Body | Job |
|---|---|---|
| `POST /acquire` | `resource`, `cost`, `lease`, `ttl_ms` | Ask for capacity |
| `POST /adjust` | `resource`, `cost` | Correct usage; negative refunds |
| `POST /renew` | `resource`, `lease_id`, `ttl_ms` | Extend a lease |
| `POST /release` | `resource`, `lease_id` | Free a lease |
| `GET /state` | none | Show what is left |

A refusal returns HTTP 200 with `allowed: false`, a `reason` and usually `retry_after_ms`. Errors: 400 bad input, 401 wrong token, 503 store unavailable.

### Examples

Take a lease for a text-to-speech stream:

```bash
curl -X POST http://127.0.0.1:8081/acquire \
  -H "X-Gatekeeper-Token: change-me" \
  -d '{"resource":"elevenlabs","cost":{"characters":120},"lease":true,"ttl_ms":60000}'
```

```json
{"allowed":true,"retry_after_ms":0,"lease_id":"<id>"}
```

Release it when the stream ends:

```bash
curl -X POST http://127.0.0.1:8081/release \
  -H "X-Gatekeeper-Token: change-me" \
  -d '{"resource":"elevenlabs","lease_id":"<id>"}'
```

Check what is left:

```bash
curl -H "X-Gatekeeper-Token: change-me" http://127.0.0.1:8081/state
```

## Storage

Both stores implement the `Store` interface in `store.go`.

**MemoryStore** uses one mutex and two maps (buckets and leases). It suits a single process. A restart resets everything.

**RedisStore** lets several gatekeeper instances share limits.

| Key | Type | Contents | Expiry |
|---|---|---|---|
| `{gk}:bucket:<resource>:<metric>` | hash | `tokens`, `at` (last update, ms) | 180 s |
| `{gk}:lease:<resource>` | sorted set | lease ID, scored by expiry time (ms) | 2 x longest lease TTL |

The acquire script:

1. Reads the time from Redis, so all instances share one clock.
2. Removes expired leases and checks the cap.
3. Refills each bucket for the time elapsed.
4. If any bucket is short, returns the longest wait and spends nothing.
5. Otherwise saves every bucket and adds the lease.

`adjust` keeps a balance between `-limit` and `+limit`, so a negative balance delays later requests. `renew` extends only a lease that has not expired.

## How the agents use it

| API | Flow |
|---|---|
| OpenAI | Estimate tokens, acquire, call the API, adjust by the difference |
| ElevenLabs (JS) | Acquire characters and a lease, synthesize, release |
| Deepgram | Acquire a lease at call start, renew during the call, release at hang-up |
| Tavily | Acquire one request before each search |

In Pipecat, `Gate` sits before the LLM and checks quota. `Meter` sits after TTS and records real usage.

| Client behaviour | Value |
|---|---|
| HTTP timeout to the gatekeeper | 500 ms |
| Longest wait for capacity | 1.5 s (JS TTS: 3 s) |

## Project layout

```
gatekeeper/   Go service, memory and Redis stores, tests
js/           gk.js client and the Twilio agent
pipecat/      gk.py client, limit processors, Pipecat agent, Neo4j memory
```

Copy `js/` files into the JS project and `pipecat/` files into the Pipecat project, then set `GATEKEEPER_URL` and `GATEKEEPER_TOKEN` in each `.env`.

## Tests

```bash
cd gatekeeper
go test -v ./...
REDIS_URL='redis://localhost:6379' go test -v ./...   # also tests Redis
```

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| `gatekeeper unavailable` in agent logs | Service is down, slow, or the token does not match |
| `401 unauthorized` | `X-Gatekeeper-Token` differs from `GATEKEEPER_TOKEN` |
| `400 unknown resource` or `unknown metric` | The name is missing from `limits.json` |
| `503 store unavailable` | Redis is unreachable or too slow |
| `cost_out_of_range:<metric>` | One request costs more than the per-minute limit |

## Known limitations

- **Fails open:** if the gatekeeper is unreachable or returns an error, agents continue without limits. Watch for `gatekeeper unavailable` in logs.
- All Redis keys share one cluster slot, so adding cluster nodes does not spread the load.
- A failed OpenAI request keeps its estimated charge until the bucket refills.
- ElevenLabs usage is recorded but not blocked in the Pipecat agent. Embeddings, Twilio and Zendesk are not limited.
- Not yet run against cloud Redis or real phone calls. The full Pipecat agent has been compiled but not started.