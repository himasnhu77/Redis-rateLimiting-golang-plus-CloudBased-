# Gatekeeper: one shared rate limiter for the voice agents

    JS server.js  ─┐                      ┌─ memory  (one process, resets on restart)
                   ├─ HTTP ─> Go service ─┤
    Pipecat agent ─┘                      └─ cloud Redis  (shared, survives restarts)

## Run
1. `cd gatekeeper`
2. Edit `limits.json`. The numbers there are placeholders: use your plan limits from each dashboard.
3. Single container / local: `GATEKEEPER_TOKEN=change-me go run .`
4. Cloud Redis (no Docker): create a database on Redis Cloud or Upstash, copy its TLS URL, then
   `REDIS_URL='rediss://default:PASSWORD@HOST:PORT' GATEKEEPER_TOKEN=change-me go run .`
5. Test: `go test ./...` (set REDIS_URL to include the Redis test; it only touches its own test keys).

In both apps' `.env`: `GATEKEEPER_URL=http://127.0.0.1:8081` and the same `GATEKEEPER_TOKEN`.
Never commit REDIS_URL or tokens.

- JS repo: copy `js/gk.js` and `js/server.js` to the repo root (Node 18+).
- Pipecat repo: copy the four files in `pipecat/` to the repo root.

Check live counters:
`curl -H "X-Gatekeeper-Token: change-me" http://127.0.0.1:8081/state`

## What is limited
| API | Limit | JS | Pipecat |
|---|---|---|---|
| OpenAI | requests and tokens per minute | every chat call | replies gated; memory extraction too |
| ElevenLabs | characters per minute, concurrency | per TTS request | characters recorded, one slot per call |
| Deepgram | concurrent streams | one slot per call | one slot per call |
| Tavily | requests per minute | per search | per search |

## Behaviour and limits
- Token buckets: capacity is one minute of quota, refilled continuously. A full bucket can burst, so set values somewhat below the provider's limit.
- OpenAI tokens are estimated first (about 4 characters per token), then corrected with real usage.
- If the gatekeeper is down, the apps keep working without limits (fail open).
- Pipecat: ElevenLabs characters are counted but do not block a reply. The follow-up LLM request after a tool call is counted but not blocked.
- Embeddings, Twilio and Zendesk are not limited.
