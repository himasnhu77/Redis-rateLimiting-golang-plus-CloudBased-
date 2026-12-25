// Client for the Go gatekeeper. Fails OPEN: if it is down, calls keep working.
const URL_ = process.env.GATEKEEPER_URL || "http://127.0.0.1:8081";
const TOKEN = process.env.GATEKEEPER_TOKEN || "";
const sleep = ms => new Promise(r => setTimeout(r, ms));

async function post(path, body) {
  try {
    const res = await fetch(URL_ + path, {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-Gatekeeper-Token": TOKEN },
      body: JSON.stringify(body),
      signal: AbortSignal.timeout(500),
    });
    if (!res.ok) throw new Error("HTTP " + res.status);
    return await res.json();
  } catch (e) {
    console.warn("gatekeeper unavailable:", e.message);
    return { allowed: true, ok: true };
  }
}

// Waits briefly for capacity; a phone call cannot wait long.
async function acquire(resource, cost = {}, { lease = false, maxWaitMs = 1500, ttlMs = 60000 } = {}) {
  const deadline = Date.now() + maxWaitMs;
  for (;;) {
    const r = await post("/acquire", { resource, cost, lease, ttl_ms: ttlMs });
    if (r.allowed) return r;
    const wait = r.retry_after_ms;
    if (!wait || Date.now() + wait > deadline) {
      const err = new Error(`rate limited: ${resource} (${r.reason})`);
      err.rateLimited = true;
      throw err;
    }
    await sleep(wait + Math.random() * 50);
  }
}

const adjust = (resource, cost) => post("/adjust", { resource, cost });
const renew = (resource, lease_id, ttl_ms = 60000) => post("/renew", { resource, lease_id, ttl_ms });
const release = (resource, lease_id) => (lease_id ? post("/release", { resource, lease_id }) : null);

// Wraps openai.chat.completions.create once, so every existing call is counted.
function wrapOpenAI(client) {
  const create = client.chat.completions.create.bind(client.chat.completions);
  client.chat.completions.create = async (params, opts) => {
    const estimate = Math.ceil(JSON.stringify(params.messages).length / 4) + (params.max_tokens || 500);
    await acquire("openai", { requests: 1, tokens: estimate });
    const res = await create(params, opts);
    if (res.usage) await adjust("openai", { tokens: res.usage.total_tokens - estimate });
    return res;
  };
}

module.exports = { acquire, adjust, renew, release, wrapOpenAI };
