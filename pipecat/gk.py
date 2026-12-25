"""Client for the Go gatekeeper. Fails OPEN: if it is down, calls keep working."""
import asyncio
import logging
import os
import time

import httpx

log = logging.getLogger("gatekeeper")


async def _post(path: str, body: dict) -> dict:
    try:
        async with httpx.AsyncClient(timeout=0.5) as c:
            r = await c.post(
                os.getenv("GATEKEEPER_URL", "http://127.0.0.1:8081") + path,
                json=body,
                headers={"X-Gatekeeper-Token": os.getenv("GATEKEEPER_TOKEN", "")},
            )
            r.raise_for_status()
            return r.json()
    except Exception as e:
        log.warning("gatekeeper unavailable: %s", e)
        return {"allowed": True, "ok": True}


async def acquire(resource, cost=None, lease=False, max_wait=1.5, ttl_ms=60000) -> dict:
    """Returns the result dict; check ["allowed"]."""
    deadline = time.monotonic() + max_wait
    while True:
        r = await _post("/acquire", {"resource": resource, "cost": cost or {}, "lease": lease, "ttl_ms": ttl_ms})
        wait = r.get("retry_after_ms", 0) / 1000
        if r["allowed"] or not wait or time.monotonic() + wait > deadline:
            return r
        await asyncio.sleep(wait)


async def adjust(resource, cost):
    await _post("/adjust", {"resource": resource, "cost": cost})


async def release(resource, lease_id):
    if lease_id:
        await _post("/release", {"resource": resource, "lease_id": lease_id})


async def keep_alive(resource, lease_id):
    """Renew a long-lived lease until the task is cancelled."""
    while lease_id:
        await asyncio.sleep(20)
        await _post("/renew", {"resource": resource, "lease_id": lease_id, "ttl_ms": 60000})
